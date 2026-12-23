package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPublicSourcesAndLocalOptIn(t *testing.T) {
	t.Setenv("YOUTUBE_API_KEY", "")
	t.Setenv("KICK_CLIENT_ID", "")
	t.Setenv("KICK_CLIENT_SECRET", "")
	t.Setenv("TWITCH_CLIENT_ID", "fixture-id")
	t.Setenv("TWITCH_CLIENT_SECRET", "fixture-secret")
	for _, tc := range []struct {
		loopback bool
		optIn    string
	}{{false, ""}, {false, "1"}, {true, ""}} {
		t.Setenv("RIVERSCOPE_ENABLE_TWITCH", tc.optIn)
		h := handler(serverProviders(nil, tc.loopback), "")
		status := request(h, "/v1/status", "")
		const want = `{"kick":{"state":"not_configured","mode":"api"},"youtube":{"state":"idle","mode":"atom"}}`
		if status.Code != 200 || strings.TrimSpace(status.Body.String()) != want {
			t.Fatalf("%+v: %s", tc, status.Body)
		}
		for _, path := range []string{"/v1/live/twitch?topic=poker", "/v1/live/twitch?topic=cs2&mode=clips"} {
			w := request(h, path, "")
			if w.Code != 404 || strings.TrimSpace(w.Body.String()) != `{"error":"unknown_source"}` {
				t.Fatalf("%+v %s: %d %s", tc, path, w.Code, w.Body)
			}
		}
	}
	t.Setenv("RIVERSCOPE_ENABLE_TWITCH", "1")
	t.Setenv("TWITCH_CLIENT_SECRET", "")
	h := handler(serverProviders(nil, true), "")
	if w := request(h, "/v1/live/twitch?topic=poker", ""); w.Code != 503 || !strings.Contains(w.Body.String(), "not_configured") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestStatusNoUpstreamOrSecrets(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("status must never fetch")
		return nil, nil
	})}
	providers := map[string]*provider{
		"twitch":  newProvider("twitch", "fixture-id", "", client),
		"youtube": newProvider("youtube", "", "", client),
		"kick":    newProvider("kick", "fixture-id", "fixture-secret", client),
	}
	h := handler(providers, "")
	const origin = "https://troyanoff97.github.io"
	w := request(h, "/v1/status", origin)
	const want = `{"kick":{"state":"idle","mode":"api"},"twitch":{"state":"not_configured","mode":"api"},"youtube":{"state":"idle","mode":"atom"}}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != origin {
		t.Fatal(w.Code, w.Body.String(), w.Header())
	}
}

func TestStatusRecovery(t *testing.T) {
	var calls int
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/feeds/videos.xml" {
			if calls == 1 {
				return response(429, "private"), nil
			}
			return youtubeAtomFixture(r.URL.Query().Get("channel_id")), nil
		}
		calls++
		if calls == 2 {
			return response(429, "private response body"), nil
		}
		return response(200, `{"items":[]}`), nil
	})}
	p := newProvider("youtube", "", "fixture-secret", client)
	providers := map[string]*provider{"youtube": p}
	h := handler(providers, "")
	read := func() sourceStatus {
		t.Helper()
		w := request(h, "/v1/status", "")
		var result map[string]sourceStatus
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Code, w.Body.String())
		}
		return result["youtube"]
	}
	first, err := p.snapshot(t.Context(), "poker", false)
	if err != nil || first.FetchedAt.IsZero() {
		t.Fatal(first, err)
	}
	if _, err = p.snapshot(t.Context(), "cs2", false); !errors.Is(err, errThrottled) {
		t.Fatal(err)
	}
	failed := read()
	if failed.State != "backoff" || failed.Mode != "api" || failed.LastError != "rate_limited" || failed.Topic != "cs2" ||
		failed.LastSuccess != first.FetchedAt || failed.RetryAt != p.blockedUntil.UTC() {
		t.Fatal(failed)
	}
	if _, err = p.snapshot(t.Context(), "poker", false); err != nil || read() != failed || calls != 2 {
		t.Fatal("cache hit erased failure or polled upstream")
	}
	expired := sourceStatuses(providers, failed.RetryAt)["youtube"]
	if expired.State != "error" || !expired.RetryAt.IsZero() || expired.LastError != "rate_limited" {
		t.Fatal(expired)
	}
	p.blockedUntil = time.Time{} // Advance past the retry gate without sleeping.
	last, err := p.snapshot(t.Context(), "cs2", false)
	if err != nil || read() != (sourceStatus{State: "ok", Mode: "api", Topic: "cs2", LastSuccess: last.FetchedAt}) {
		t.Fatal(err, read())
	}
}

func TestStatusDuringFetch(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/feeds/videos.xml" {
			return youtubeAtomFixture(r.URL.Query().Get("channel_id")), nil
		}
		close(started)
		<-resume
		return response(200, `{"items":[]}`), nil
	})}
	p := newProvider("youtube", "", "fixture-secret", client)
	h := handler(map[string]*provider{"youtube": p}, "")
	done := make(chan int, 1)
	go func() { done <- request(h, "/v1/live/youtube?topic=poker", "").Code }()
	<-started
	status := make(chan string, 1)
	go func() { status <- request(h, "/v1/status", "").Body.String() }()
	select {
	case body := <-status:
		if !strings.Contains(body, `"youtube":{"state":"fetching","mode":"api","topic":"poker"}`) {
			t.Error(body)
		}
	case <-time.After(time.Second):
		t.Error("status waited on upstream")
	}
	close(resume)
	if code := <-done; code != 200 {
		t.Fatal(code)
	}
}

func TestStatusErrors(t *testing.T) {
	for err, label := range map[error]string{
		httpFailure{status: 401}:                "auth",
		httpFailure{status: 403}:                "auth",
		httpFailure{status: 503}:                "upstream",
		errSchema:                               "schema",
		errThrottled:                            "rate_limited",
		errors.New("private transport details"): "upstream",
	} {
		if got := failureLabel(err); got != label {
			t.Errorf("got %q, want %q", got, label)
		}
	}
}
