package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{}, {"serve", "extra"}, {"snapshot"}, {"fetch", "-url", "file:///etc/passwd", "-out", "x"},
		{"fetch", "-url", "https://example.com", "-out", "x", "-sha256", "bad"},
		{"fetch", "-url", "https://user:private@example.com", "-out", "x"},
		{"fetch", "-url", "https://example.com/?token=private", "-out", "x"},
	} {
		if err := run(t.Context(), args); err == nil || strings.Contains(err.Error(), "private") {
			t.Error("expected safe validation error")
		}
	}
}

func TestBadDigestPreservesPreviousFile(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("wrong file")) }))
	defer s.Close()
	dst := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(dst, []byte("last good"), 0644); err != nil {
		t.Fatal(err)
	}
	err := fetch(t.Context(), []string{"-url", s.URL, "-out", dst, "-sha256", strings.Repeat("0", 64)})
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("missing checksum error: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "last good" {
		t.Fatal("previous version was lost")
	}
	if _, err := os.Stat(dst + ".json"); !os.IsNotExist(err) {
		t.Fatal("invalid manifest published")
	}
}

func TestResumeGuards(t *testing.T) {
	for _, tc := range []struct {
		status       int
		contentRange string
		retriable    bool
	}{
		{206, "bytes 0-3/4", true}, {206, "bytes 3-5/6", true}, {416, "", true}, {404, "", false}, {200, "", false},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-Range") != `"old"` {
				t.Error("missing validator")
			}
			w.Header().Set("Content-Range", tc.contentRange)
			w.Header().Set("ETag", `"new"`)
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte("new"))
		}))
		dst := filepath.Join(t.TempDir(), "example")
		if err := os.WriteFile(dst+".part", []byte("old"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst+".part.json", []byte(`{"URL":"`+s.URL+`","Validator":"\"old\""}`), 0600); err != nil {
			t.Fatal(err)
		}
		delay, err := download(t.Context(), s.Client(), s.URL, dst)
		s.Close()
		if tc.status == 200 && err == nil {
			if got, err := os.ReadFile(dst + ".part"); err != nil || string(got) != "new" {
				t.Fatal("ignored Range must restart")
			}
			continue
		}
		if err == nil || (delay >= 0) != tc.retriable {
			t.Error(tc.status, err, delay)
		}
	}
}

func TestCancellationAndRetry(t *testing.T) {
	if d := retryDelay(http.Header{"Retry-After": {"20"}}); d != 20*time.Second {
		t.Error(d)
	}
	if d := retryDelay(http.Header{"Retry-After": {time.Now().UTC().Add(time.Minute).Format(http.TimeFormat)}}); d < 56*time.Second || d > time.Minute {
		t.Error(d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := fetch(ctx, []string{"-url", "http://127.0.0.1:1", "-out", filepath.Join(t.TempDir(), "dest")}); err != context.Canceled {
		t.Error(err)
	}
}
