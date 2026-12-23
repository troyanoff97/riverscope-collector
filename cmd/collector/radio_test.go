package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const radioRoute = "/v1/radio/youtube"

func air(id, name string) string {
	return fmt.Sprintf(`{"id":%q,"snippet":{"title":%q,"channelTitle":"Bemidji WX","liveBroadcastContent":"live"},"status":{"privacyStatus":"public"},"liveStreamingDetails":{"actualStartTime":"2024-05-01T08:00:00-05:00"}}`, id, "Live radio "+name)
}

func TestRadioLive(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/youtube/v3/videos" || r.URL.Query().Get("id") != "nHUvw9ZzZx0,QCfmGBiFB90,hxPec97ob9U" || r.Header.Get("X-Goog-Api-Key") != "private" || strings.Contains(r.URL.String(), "private") {
			t.Error("unexpected API request")
		}
		if calls.Add(1) > 1 {
			return response(503, `{"comment":"private"}`), nil
		}
		return response(200, `{"items":[`+air("hxPec97ob9U", "WXM99")+","+air("QCfmGBiFB90", "WWF83")+","+air("nHUvw9ZzZx0", "WWG98")+`]}`), nil
	})}
	p := newProvider("youtube", "", "private", client)
	h := handler(map[string]*provider{"youtube": p}, "")
	const origin = "https://troyanoff97.github.io"
	if request(h, radioRoute+"?url=https://invalid.test", origin).Code != 400 || request(h, radioRoute, "https://invalid.test").Code != 403 || calls.Load() != 0 {
		t.Fatal("rejected traffic reached upstream")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(h, radioRoute, origin)
			var data radioFeed
			if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != origin || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Items) != 3 || data.CheckedAt.IsZero() || data.Items[0].Station != "WWG98" || data.Items[0].URL != youtubeWatch+"nHUvw9ZzZx0" || data.Items[0].StartedAt != "2024-05-01T13:00:00Z" || data.Items[2].Station != "WXM99" {
				t.Error("bad radio snapshot")
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 || p.used != 0 || time.Until(p.radio.until) < 2*time.Minute {
		t.Fatal("unexpected calls or TTL")
	}
	p.radio.until = time.Time{}
	for range 2 {
		w := request(h, radioRoute, "")
		if w.Code != 502 || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "WWG98") {
			t.Fatal("served stale or private data")
		}
	}
	if calls.Load() != 2 || time.Until(p.radio.until) > time.Minute || time.Until(p.radio.until) < 50*time.Second {
		t.Fatal("missing error backoff")
	}
}

func TestRadioRejectUnverified(t *testing.T) {
	if request(handler(nil, ""), radioRoute, "").Code != 503 {
		t.Fatal("missing credentials")
	}
	base := air("nHUvw9ZzZx0", "WWG98")
	for _, row := range []string{
		strings.Replace(base, "WWG98", "WWF83", 1),
		strings.Replace(base, "WWG98", "WWG980", 1),
		strings.Replace(base, "Bemidji WX", "Other", 1),
		strings.Replace(base, "public", "unlisted", 1),
		strings.Replace(base, `"live"`, `"none"`, 1),
		strings.Replace(base, "2024", "2100", 1),
		strings.Replace(base, `"actualStartTime"`, `"actualEndTime":"2024-06-01T13:00:00Z","actualStartTime"`, 1),
		air("unknown", "WWG98"),
	} {
		p := newProvider("youtube", "", "private", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return response(200, `{"items":[`+row+`]}`), nil
		})})
		data, err := p.radioLive(t.Context())
		if err != nil || data.Items == nil || len(data.Items) != 0 {
			t.Fatal("unverified radio", err)
		}
	}
}
