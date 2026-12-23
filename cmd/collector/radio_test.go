package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestRadioCandidates(t *testing.T) {
	const route = "/v1/radio/candidates?topic="
	const slot = "creativeCommon/poker"
	const start = `"actualStartTime":"2024-01-01T00:00:00Z"`
	licensed := func(id string) string {
		return strings.Replace(youtubeVideoFixture(id, "live", start), `"public"`, `"public","license":"creativeCommon"`, 1)
	}
	searches, checks := 0, 0
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.Header.Get("X-Goog-Api-Key") != "secret" || strings.Contains(r.URL.String(), "secret") {
			t.Fatal("unsafe API key handling")
		}
		switch r.URL.Path {
		case "/youtube/v3/search":
			searches++
			if q.Get("type") != "video" || q.Get("eventType") != "live" || q.Get("videoLicense") != "creativeCommon" || q.Get("q") != "poker" {
				t.Fatal("wrong search filter")
			}
			return response(200, `{"items":[{"id":{"videoId":"approved"}},{"id":{"videoId":"standard"}},{"id":{"videoId":"missing"}},{"id":{"videoId":"replay"}},{"id":{"videoId":"ended"}}]}`), nil
		case "/youtube/v3/videos":
			checks++
			if q.Get("id") != "approved,standard,missing,replay,ended" {
				t.Fatal("mixed discovery caches")
			}
			if checks > 1 {
				return response(503, "secret"), nil
			}
			rows := []string{
				strings.Replace(licensed("approved"), `"snippet":`, `"contentDetails":{"contentRating":{"ytRating":"ytAgeRestricted"}},"snippet":`, 1),
				strings.Replace(licensed("standard"), "creativeCommon", "youtube", 1),
				youtubeVideoFixture("missing", "live", start),
				strings.Replace(licensed("replay"), "Casino Video", "Poker rerun", 1),
				strings.Replace(licensed("ended"), start, start+`,"actualEndTime":"2024-01-02T00:00:00Z"`, 1),
			}
			return response(200, `{"items":[`+strings.Join(rows, ",")+`]}`), nil
		default:
			t.Fatal("unexpected channel fallback")
			return nil, nil
		}
	})}
	p := newProvider("youtube", "", "secret", client)
	p.discoveries["poker"] = discovery{time.Now(), []string{"ordinary"}}
	h := handler(map[string]*provider{"youtube": p}, "")
	for _, invalid := range []string{"", "cs2", "poker&topic=casino", "casino&url=test", "casino%ZZ"} {
		if request(h, route+invalid, "").Code != 400 {
			t.Fatal("accepted invalid topic", invalid)
		}
	}
	for range 2 {
		w := request(h, route+"poker", "")
		var data feed
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Mode != creativeCommon || len(data.Items) != 1 || data.Items[0].URL != youtubeWatch+"approved" || !data.Items[0].Mature || !data.Items[0].Live {
			t.Fatal(w.Code, w.Body)
		}
	}
	if searches != 1 || checks != 1 || p.used != 1 || p.discoveries["poker"].ids[0] != "ordinary" {
		t.Fatal("unexpected discovery or status cache")
	}
	p.discoveries[slot] = discovery{time.Now().Add(-5 * time.Hour), p.discoveries[slot].ids}
	delete(p.cache, slot)
	for _, code := range []int{502, 503} {
		w := request(h, route+"poker", "")
		if w.Code != code || strings.Contains(w.Body.String(), "approved") || strings.Contains(w.Body.String(), "secret") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if searches != 1 || checks != 2 || time.Until(p.retryTopic[slot]) < 4*time.Minute {
		t.Fatal("missing backoff or early discovery")
	}
	p.used = 90
	if request(h, route+"casino", "").Code != 503 || searches != 1 {
		t.Fatal("bypassed shared search quota")
	}
	if time.Until(p.retryTopic["creativeCommon/casino"]) < 5*time.Hour {
		t.Fatal("search quota backoff missing")
	}
	if request(handler(nil, ""), route+"poker", "").Code != 503 {
		t.Fatal("expected missing credentials")
	}
}

func TestCandidateSyncDoesNotDiscover(t *testing.T) {
	const path = "/v1/radio/candidates?topic=poker"
	const slot = "creativeCommon/poker"
	var searches, checks int
	p := newProvider("youtube", "", "secret", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtube/v3/search":
			searches++
			return response(200, `{"items":[{"id":{"videoId":"live"}}]}`), nil
		case "/youtube/v3/videos":
			checks++
			return response(200, `{"items":[{"id":"live","status":{"license":"creativeCommon","privacyStatus":"public"},
				"snippet":{"channelId":"UCxyz","channelTitle":"Poker","title":"Final","liveBroadcastContent":"live"},
				"liveStreamingDetails":{"actualStartTime":"2024-01-01T03:00:00+03:00"}}]}`), nil
		}
		t.Fatal("unexpected source")
		return nil, nil
	})})
	h := handler(map[string]*provider{"youtube": p}, "")
	background := func() feed {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-RiverScope-Sync", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var f feed
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &f) != nil || f.Mode != creativeCommon || f.Items == nil {
			t.Fatal(w.Code, w.Body)
		}
		return f
	}
	for _, d := range []discovery{{}, {time.Now().Add(-7 * time.Hour), []string{"old"}}} {
		p.discoveries[slot] = d
		if f := background(); !f.DiscoveryPending || len(f.Items) != 0 || len(p.cache) != 0 || p.used+searches+checks != 0 {
			t.Fatal("sync without discovery", f)
		}
	}
	if request(h, path, "").Code != 200 || searches != 1 || checks != 1 {
		t.Fatal("interactive search suppressed")
	}
	delete(p.cache, slot)
	f := background()
	if f.DiscoveryPending || len(f.Items) != 1 || p.used != 1 || searches != 1 || checks != 2 {
		t.Fatal("sync should verify only", f)
	}
	row := f.Items[0]
	if row.ChannelID != "UCxyz" || row.BroadcastID != "live" || row.License != creativeCommon || row.StartedAt != "2024-01-01T00:00:00Z" {
		t.Fatal("missing broadcast metadata", row)
	}
	delete(p.cache, slot)
	p.discoveries[slot] = discovery{time.Now(), []string{}}
	if f := background(); f.DiscoveryPending || len(f.Items) != 0 || searches != 1 || checks != 2 {
		t.Fatal("an empty search result is not pending", f)
	}
}
