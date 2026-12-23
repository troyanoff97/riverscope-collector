package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type manifest struct {
	Source    string    `json:"source"`
	URL       string    `json:"url"`
	Path      string    `json:"path"`
	SHA256    string    `json:"sha256"`
	Bytes     int64     `json:"bytes"`
	FetchedAt time.Time `json:"fetched_at"`
}

type checkpoint struct {
	URL, Validator string
}

func fetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	raw := fs.String("url", "", "Public HTTP(S) URL, recorded in the manifest")
	out := fs.String("out", "", "Output file")
	source := fs.String("source", "", "Source label, defaults to the hostname")
	digest := fs.String("sha256", "", "Expected SHA-256, hex")
	if err := fs.Parse(args); err != nil {
		return err
	}
	u, err := url.Parse(*raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || *out == "" || fs.NArg() != 0 {
		return errors.New("supply -url with a public HTTP(S) address and -out FILE")
	}
	// Manifest URLs are public. Reject common credential-bearing links before I/O.
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || u.Fragment != "" {
		return errors.New("invalid public URL")
	}
	for name := range query {
		switch strings.ToLower(name) {
		case "key", "api_key", "apikey", "token", "access_token", "authorization", "password", "client_secret", "signature", "sig", "x-amz-signature", "x-goog-signature":
			return errors.New("credential-bearing URLs cannot be stored in a public manifest")
		}
	}
	if *digest != "" {
		if b, err := hex.DecodeString(*digest); err != nil || len(b) != sha256.Size {
			return errors.New("invalid -sha256")
		}
	}
	if *source == "" {
		*source = u.Hostname()
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Hour}
	for attempt := 1; ; attempt++ {
		slog.Info("fetch", "host", u.Hostname(), "file", filepath.Base(*out), "attempt", attempt)
		retryAfter, err := download(ctx, client, *raw, *out)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= 5 || retryAfter < 0 || retryAfter > 5*time.Minute {
			return err
		}
		delay := max(time.Second<<(attempt-1), retryAfter)
		slog.Warn("fetch retry", "error", err, "delay", delay.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	part := *out + ".part"
	f, err := os.Open(part)
	if err != nil {
		return err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	f.Close()
	if err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if *digest != "" && !strings.EqualFold(actual, *digest) {
		os.Remove(part + ".json")
		return fmt.Errorf("SHA-256 mismatch, got %s", actual)
	}
	if size == 0 {
		return errors.New("empty response")
	}
	m := manifest{*source, *raw, filepath.Base(*out), actual, size, time.Now().UTC()}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := *out + ".json.tmp"
	if err = os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return err
	}
	if err = os.Rename(part, *out); err != nil {
		return err
	}
	if err = os.Rename(tmp, *out+".json"); err != nil {
		return err
	}
	os.Remove(part + ".json")
	return json.NewEncoder(os.Stdout).Encode(m)
}

// download returns a negative delay for local errors and permanent HTTP failures.
func download(ctx context.Context, client *http.Client, raw, out string) (time.Duration, error) {
	part := out + ".part"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return -1, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "RiverScope/1.0 (+https://github.com/troyanoff97/riverscope-collector)")
	var offset int64
	var cp checkpoint
	if b, err := os.ReadFile(part + ".json"); err == nil && json.Unmarshal(b, &cp) == nil && cp.URL == raw && cp.Validator != "" {
		if info, err := os.Stat(part); err == nil && info.Size() > 0 {
			offset = info.Size()
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			req.Header.Set("If-Range", cp.Validator)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("source connection failed")
	}
	defer resp.Body.Close()
	mode := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	expected := resp.ContentLength
	more := false
	switch resp.StatusCode {
	case http.StatusPartialContent:
		var start, end, total int64
		n, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
		if err != nil || n != 3 || offset == 0 || start != offset || end < start || total <= end || (resp.ContentLength >= 0 && resp.ContentLength != end-start+1) || (validator(resp) != "" && validator(resp) != cp.Validator) {
			os.Remove(part + ".json")
			return 0, errors.New("invalid Content-Range or changed object")
		}
		mode = os.O_WRONLY | os.O_APPEND
		expected = end - start + 1
		more = end != total-1
		slog.Info("resume", "offset", offset, "total", total)
	case http.StatusOK:
		if err := os.Remove(part + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return -1, err
		}
	case http.StatusRequestedRangeNotSatisfiable:
		os.Remove(part + ".json")
		return 0, errors.New("range rejected, restarting")
	default:
		delay := time.Duration(-1)
		if resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408 {
			delay = retryDelay(resp.Header)
		}
		return delay, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(part, mode, 0644)
	if err != nil {
		return -1, err
	}
	if resp.StatusCode == 200 {
		b, _ := json.Marshal(checkpoint{raw, validator(resp)})
		if err := os.WriteFile(part+".json", b, 0600); err != nil {
			f.Close()
			return -1, err
		}
	}
	written, err := io.Copy(f, resp.Body)
	if closeErr := f.Close(); closeErr != nil {
		return -1, closeErr
	}
	if err != nil {
		return 0, err
	}
	if expected >= 0 && (written != expected || more) {
		return 0, io.ErrUnexpectedEOF
	}
	return 0, nil
}

func validator(r *http.Response) string {
	if v := r.Header.Get("ETag"); v != "" && !strings.HasPrefix(v, "W/") {
		return v
	}
	return r.Header.Get("Last-Modified")
}

func retryDelay(h http.Header) time.Duration {
	value := h.Get("Retry-After")
	if sec, err := strconv.ParseUint(value, 10, 31); err == nil {
		return time.Duration(sec) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(when))
	}
	if ts, err := strconv.ParseInt(h.Get("Ratelimit-Reset"), 10, 64); err == nil {
		return max(0, time.Until(time.Unix(ts, 0)))
	}
	return 0
}
