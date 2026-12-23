package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"
)

type ragRoute struct {
	method    string
	client    *http.Client
	slots     chan struct{}
	perMinute int
	mu        sync.Mutex
	reset     time.Time
	used      int
}

func ragRoutes() map[string]*ragRoute {
	if os.Getenv("RIVERSCOPE_RAG") != "1" {
		return nil
	}
	post := upstreamClient()
	post.Timeout = time.Minute
	return map[string]*ragRoute{
		"/v1/ask":          {method: "POST", client: post, slots: make(chan struct{}, 3), perMinute: 30},
		"/v1/refresh":      {method: "POST", client: post, slots: make(chan struct{}, 1), perMinute: 1},
		"/v1/index":        {method: "GET", client: upstreamClient(), slots: make(chan struct{}, 12), perMinute: 240},
		"/v1/radio":        {method: "GET", client: upstreamClient(), slots: make(chan struct{}, 12), perMinute: 240},
		"/v1/watch":        {method: "GET", client: upstreamClient(), slots: make(chan struct{}, 12), perMinute: 240},
		"/v1/watch/speech": {method: "POST", client: upstreamClient(), slots: make(chan struct{}, 3), perMinute: 120},
	}
}

// Bound expensive calls per process without retaining visitor identifiers.
func (route *ragRoute) admit() bool {
	route.mu.Lock()
	defer route.mu.Unlock()
	now := time.Now()
	if !now.Before(route.reset) {
		route.reset = now.Add(time.Minute)
		route.used = 0
	}
	if route.used >= route.perMinute {
		return false
	}
	select {
	case route.slots <- struct{}{}:
		route.used++
		return true
	default:
		return false
	}
}

func jsonObject(data []byte) bool {
	return len(data) >= 2 && data[0] == '{' && utf8.Valid(data) && json.Valid(data)
}

// The caller can confirm age, never select an audio endpoint or override a source.
var watchSpeechBody = regexp.MustCompile(`^\{\s*"mature"\s*:\s*(true|false)\s*\}$`)

func (route *ragRoute) forward(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath() // Matched exactly against the route table.
	var body []byte
	if route.method == http.MethodPost {
		typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || typ != "application/json" {
			message(w, 415, "json_required")
			return
		}
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			message(w, 413, "body_too_large")
			return
		}
		body = bytes.TrimSpace(body)
		if err != nil || !jsonObject(body) ||
			(path == "/v1/refresh" && len(bytes.TrimSpace(body[1:len(body)-1])) != 0) ||
			(path == "/v1/watch/speech" && !watchSpeechBody.Match(body)) {
			message(w, 400, "invalid_body")
			return
		}
	} else if r.ContentLength != 0 {
		message(w, 400, "invalid_body")
		return
	}
	if !route.admit() {
		message(w, 429, "rate_limited")
		return
	}
	defer func() { <-route.slots }()
	// Only the loopback inference and refresh calls need more than the normal 15s.
	if route.method == http.MethodPost {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(route.client.Timeout + 5*time.Second))
	}
	req, err := http.NewRequestWithContext(r.Context(), route.method, "http://127.0.0.1:18082"+path, bytes.NewReader(body))
	if err != nil {
		message(w, 500, "invalid_route")
		return
	}
	if route.method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := route.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			message(w, 504, "timeout")
		} else {
			message(w, 502, "rag_unavailable")
		}
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 400, 422:
		message(w, 400, "invalid_request")
	case 429:
		message(w, 429, "rate_limited")
	case 503:
		message(w, 503, "rag_unavailable")
	case 504:
		message(w, 504, "timeout")
	case 200:
		const limit = 100 << 10
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || len(data) > limit || !jsonObject(bytes.TrimSpace(data)) {
			message(w, 502, "invalid_response")
			return
		}
		_, _ = w.Write(data)
	default:
		message(w, 502, "rag_unavailable")
	}
}
