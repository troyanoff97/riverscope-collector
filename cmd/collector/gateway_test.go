package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func ragRequest(method, path, data string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(data))
	r.Header.Set("Origin", "https://troyanoff97.github.io")
	r.Header.Set("Content-Type", "application/json; charset=UTF-8")
	return r
}

func TestRAGOptInAndPreflight(t *testing.T) {
	for _, opt := range []string{"", "true", "1"} {
		t.Setenv("RIVERSCOPE_RAG", opt)
		h := handler(nil, "")
		r := ragRequest("OPTIONS", "/v1/ask", "")
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "content-type")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != r.Header.Get("Origin") {
			t.Fatal(w.Code, w.Header())
		}
		if opt != "1" {
			if w.Header().Get("Access-Control-Allow-Methods") != "GET, OPTIONS" || request(h, "/v1/index", "").Code != 404 || request(h, "/v1/radio", "").Code != 404 {
				t.Fatal("unexpected RAG routes", opt)
			}
			w = httptest.NewRecorder()
			h.ServeHTTP(w, ragRequest("POST", "/v1/ask", "{}"))
			if w.Code != 405 {
				t.Fatal(w.Code)
			}
			continue
		}
		if w.Header().Get("Access-Control-Allow-Methods") != "POST, OPTIONS" || w.Header().Get("Access-Control-Allow-Headers") != "Content-Type" {
			t.Fatal(w.Header())
		}
		r.Header.Set("Origin", "https://not-allowed.invalid")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal(w.Code, w.Header())
		}
	}
}

func TestRAGRejectsInvalidInput(t *testing.T) {
	t.Setenv("RIVERSCOPE_RAG", "1")
	h := handler(nil, "")
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/v1/ask", "", 405},
		{"POST", "/v1/index", "{}", 405},
		{"GET", "/v1/index", "{}", 400},
		{"GET", "/v1/index?url=x", "", 400},
		{"POST", "/v1/radio", "{}", 405},
		{"GET", "/v1/radio", "{}", 400},
		{"GET", "/v1/radio?station=WWG98", "", 400},
		{"POST", "/v1/watch", "{}", 405},
		{"GET", "/v1/watch?url=x", "", 400},
		{"GET", "/v1/watch", "{}", 400},
		{"GET", "/v1/watch/speech", "", 405},
		{"POST", "/v1/watch/speech?url=x", `{"mature":true}`, 400},
		{"POST", "/v1/watch/speech", "{}", 400},
		{"POST", "/v1/watch/speech", `{"mature":"true"}`, 400},
		{"POST", "/v1/watch/speech", `{"mature":null}`, 400},
		{"POST", "/v1/watch/speech", `{"mature":1}`, 400},
		{"POST", "/v1/watch/speech", `{"mature":false,"mature":true}`, 400},
		{"POST", "/v1/watch/speech", `{"mature":true,"url":"https://invalid.test"}`, 400},
		{"POST", "/v1/ask?", "{}", 400},
		{"POST", "/v1/refresh?force=1", "{}", 400},
		{"POST", "/v1/refresh", `{"url":"https://invalid.test"}`, 400},
		{"POST", "/v1/refresh", "null", 400},
		{"POST", "/v1/refresh", "", 400},
		{"POST", "/v1/ask", "[]", 400},
		{"POST", "/v1/ask", "{}{}", 400},
		{"POST", "/v1/ask", strings.Repeat(" ", 4095) + "{}", 413},
		{"POST", "/v1/ask/", "{}", 405},
		{"POST", "/api/ask", "{}", 405},
		{"POST", "/v1/live/kick", "{}", 405},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, ragRequest(tc.method, tc.path, tc.body))
		if w.Code != tc.status {
			t.Errorf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
	bad := ragRequest("POST", "/v1/ask", "{}")
	bad.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, bad)
	if w.Code != 415 {
		t.Fatal(w.Code)
	}
}

func TestRAGLoopbackOnly(t *testing.T) {
	t.Setenv("RIVERSCOPE_RAG", "1")
	routes := ragRoutes()
	if routes["/v1/watch"].perMinute != 240 || routes["/v1/watch/speech"].perMinute != 120 {
		t.Fatal("wrong watch quotas")
	}
	for path, route := range routes {
		data := map[string]string{
			"/v1/refresh":      "{ }",
			"/v1/ask":          `{"question":"Кто сейчас в эфире?"}`,
			"/v1/watch/speech": `{ "mature": false }`,
		}[path]
		r := ragRequest(route.method, path, data)
		r.Header.Set("Authorization", "private")
		r.Header.Set("Cookie", "private")
		route.client.Transport = roundTrip(func(next *http.Request) (*http.Response, error) {
			if next.URL.String() != "http://127.0.0.1:18082"+path || next.Method != route.method {
				t.Fatal(next.URL, next.Method)
			}
			if next.Header.Get("Authorization")+next.Header.Get("Cookie")+next.Header.Get("Origin") != "" {
				t.Fatal("forwarded visitor headers")
			}
			body, err := io.ReadAll(next.Body)
			if err != nil || string(body) != data || (data != "" && next.Header.Get("Content-Type") != "application/json") {
				t.Fatal("incorrect upstream request")
			}
			res := response(200, `{"mode":"ok"}`)
			res.Header.Set("Set-Cookie", "private")
			return res, nil
		})
		w := httptest.NewRecorder()
		route.forward(w, r)
		if w.Code != 200 || w.Body.String() != `{"mode":"ok"}` || w.Header().Get("Set-Cookie") != "" {
			t.Fatal(path, w.Code, w.Body)
		}
		if path == "/v1/watch/speech" {
			data = `{"mature":true}`
			w = httptest.NewRecorder()
			route.forward(w, ragRequest("POST", path, data))
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
	}
}

func TestRAGNoRedirectsOrInternalErrorDetails(t *testing.T) {
	t.Setenv("RIVERSCOPE_RAG", "1")
	route := ragRoutes()["/v1/ask"]
	for _, tc := range []struct {
		code int
		body string
		want int
	}{
		{0, "", 504},
		{200, "private", 502},
		{200, `{"private":"` + strings.Repeat("x", 100<<10) + `"}`, 502},
		{302, "private", 502},
		{422, "private", 400},
		{429, "private", 429},
		{500, "private", 502},
		{503, "private", 503},
	} {
		calls := 0
		route.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			if tc.code == 0 {
				return nil, context.DeadlineExceeded
			}
			res := response(tc.code, tc.body)
			res.Header.Set("Location", "https://example.invalid/private")
			return res, nil
		})
		w := httptest.NewRecorder()
		route.forward(w, ragRequest("POST", "/v1/ask", "{}"))
		if calls != 1 || w.Code != tc.want || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("upstream %d, calls %d, status %d", tc.code, calls, w.Code)
		}
	}
}

func TestRAGAdmission(t *testing.T) {
	t.Setenv("RIVERSCOPE_RAG", "1")
	routes := ragRoutes()
	refresh := routes["/v1/refresh"]
	refresh.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { return response(200, "{}"), nil })
	for _, code := range []int{200, 429} {
		w := httptest.NewRecorder()
		refresh.forward(w, ragRequest("POST", "/v1/refresh", "{}"))
		if w.Code != code {
			t.Fatal(w.Code)
		}
	}
	if time.Until(refresh.reset) < 59*time.Second {
		t.Fatal("refresh window too short")
	}
	ask := routes["/v1/ask"]
	for i := 0; i < cap(ask.slots); i++ {
		if !ask.admit() {
			t.Fatal("unrelated refresh blocked inference")
		}
	}
	w := httptest.NewRecorder()
	ask.forward(w, ragRequest("POST", "/v1/ask", "{}"))
	if w.Code != 429 {
		t.Fatal(w.Code)
	}
	<-ask.slots
	if !ask.admit() {
		t.Fatal("freed slot unavailable")
	}
}
