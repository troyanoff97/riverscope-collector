package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recoveryStats struct {
	Attempts       int32   `json:"attempts"`
	Offset         int     `json:"resumed_bytes"`
	Bytes          int     `json:"bytes"`
	SHA256Verified bool    `json:"sha256_verified"`
	Duration       float64 `json:"duration_s"`
}

func interruptedTransfer(t *testing.T) recoveryStats {
	t.Helper()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 65536)
	cut := len(payload) / 4
	var attempts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attempts.Add(1)
		w.Header().Set("ETag", `"v1"`)
		switch attempt {
		case 1:
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload[:cut]) // HTTP/1.1 connection closes before Content-Length.
		case 2:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
		case 3:
			if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", cut) || r.Header.Get("If-Range") != `"v1"` {
				t.Error("did not resume with the original validator")
				w.WriteHeader(400)
				return
			}
			http.ServeContent(w, r, "source.bin", time.Time{}, bytes.NewReader(payload))
		default:
			t.Errorf("unexpected attempt %d", attempt)
			w.WriteHeader(400)
		}
	}))
	defer s.Close()
	dst := filepath.Join(t.TempDir(), "raw.bin")
	expected := fmt.Sprintf("%x", sha256.Sum256(payload))
	start := time.Now()
	if err := run(t.Context(), []string{"fetch", "-url", s.URL, "-out", dst, "-sha256", expected, "-source", "fixture"}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	content, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(content, payload) {
		t.Fatalf("unexpected file after recovery, %v", err)
	}
	var m manifest
	b, err := os.ReadFile(dst + ".json")
	if err != nil || json.Unmarshal(b, &m) != nil || m.Path != "raw.bin" || m.URL != s.URL || m.Source != "fixture" || m.SHA256 != expected || m.Bytes != int64(len(payload)) || m.FetchedAt.IsZero() {
		t.Fatalf("invalid manifest: %s (%v)", b, err)
	}
	if attempts.Load() != 3 {
		t.Fatal("unexpected request count")
	}
	if elapsed < 3*time.Second {
		t.Fatal("backoff not observed")
	}
	return recoveryStats{attempts.Load(), cut, len(payload), true, elapsed.Seconds()}
}

func TestRecovery(t *testing.T) { interruptedTransfer(t) }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type loopbackFixture struct {
	*provider
	served  *atomic.Int64
	records int
	bytes   int
}

// All requests are forcibly routed to the local server before network I/O.
func newLoopback(t testing.TB, workers int) loopbackFixture {
	t.Helper()
	records := make([]map[string]any, 12)
	for n := range records {
		records[n] = map[string]any{"channel": map[string]string{"slug": fmt.Sprintf("fixture-%d", n)}, "title": "Synthetic tournament", "broadcaster_user": map[string]string{"username": fmt.Sprint("Example", n)}, "thumbnail": "https://images.kick.com/example.jpg", "has_mature_content": false}
	}
	body, err := json.Marshal(map[string]any{"data": records, "pagination": map[string]string{"next_cursor": ""}})
	if err != nil {
		t.Fatal(err)
	}
	var served atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	local, _ := url.Parse(server.URL)
	tr := &http.Transport{MaxIdleConnsPerHost: workers, MaxConnsPerHost: workers}
	t.Cleanup(tr.CloseIdleConnections)
	c := &http.Client{Timeout: 3 * time.Second, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Scheme = local.Scheme
		copy.URL.Host = local.Host
		copy.Host = local.Host
		return tr.RoundTrip(copy)
	})}
	return loopbackFixture{newProvider("kick", "", "", c), &served, len(records), len(body)}
}

// BenchmarkLoopbackCapacity keeps a fixed number of clients busy without pacing.
func BenchmarkLoopbackCapacity(b *testing.B) {
	for _, workers := range []int{1, 4, 8, 16, 32, 64} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			p := newLoopback(b, workers)
			ctx := b.Context()
			var next atomic.Int64
			var group sync.WaitGroup
			b.ResetTimer()
			for range workers {
				group.Add(1)
				go func() {
					defer group.Done()
					for next.Add(1) <= int64(b.N) {
						rows, _, err := p.kickPage(ctx, nil, "1", "")
						if err != nil || len(rows) != p.records {
							b.Errorf("got %d records, err=%v", len(rows), err)
							return
						}
					}
				}()
			}
			group.Wait()
			b.StopTimer()
			if p.served.Load() != int64(b.N) {
				b.Fatalf("unexpected fixture hits %d", p.served.Load())
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "requests/s")
		})
	}
}

// TestLoopback exercises the HTTP transport and the KICK v2 page decoder.
func TestLoopback(t *testing.T) {
	if os.Getenv("RIVERSCOPE_PROBE") != "1" {
		t.Skip("opt-in only")
	}
	const rate, seconds, workers = 5000, 20, 32
	const count = rate * seconds
	p := newLoopback(t, workers)
	durations := make([]time.Duration, count)
	jobs := make(chan int, workers)
	var failures atomic.Int64
	var group sync.WaitGroup
	start := time.Now()
	scheduled := func(i int) time.Time { return start.Add(time.Duration(i) * (time.Second / rate)) }
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for i := range jobs {
				rows, _, err := p.kickPage(ctx, nil, "1", "")
				if err != nil || len(rows) != p.records {
					failures.Add(1)
				}
				durations[i] = time.Since(scheduled(i))
			}
		}()
	}
	for i := range count {
		if ctx.Err() != nil {
			break
		}
		time.Sleep(time.Until(scheduled(i)))
		jobs <- i
	}
	close(jobs)
	group.Wait()
	elapsed := time.Since(start)
	if p.served.Load() != count {
		t.Fatalf("unexpected fixture hits %d", p.served.Load())
	}
	slices.Sort(durations)
	report := map[string]any{
		"scenario":   "Loopback HTTP/1.1, synthetic KICK v2 page, no cache or external calls",
		"started_at": start.UTC(), "workers": workers, "target_rps": rate, "requests": count,
		"achieved_rps": float64(count) / elapsed.Seconds(), "duration_s": elapsed.Seconds(),
		"p95_ms": float64(durations[count*95/100-1]) / 1e6, "errors": failures.Load(),
		"records_per_response": p.records, "response_bytes": p.bytes,
		"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "logical_cpus": runtime.NumCPU(),
		"recovery": interruptedTransfer(t),
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("../../reports/loopback.json", append(data, '\n'), 0644); err != nil {
		t.Fatal(err)
	}
	t.Log(string(data))
	if failures.Load() > 0 {
		t.Fatal("failed requests")
	}
}
