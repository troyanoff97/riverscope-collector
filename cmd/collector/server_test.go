package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func request(h http.Handler, path, origin string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	h.ServeHTTP(w, r)
	return w
}

func TestHTTPContract(t *testing.T) {
	providers := map[string]*provider{}
	for _, s := range []string{"twitch", "youtube", "kick"} {
		providers[s] = newProvider(s, "", "", nil)
	}
	h := handler(providers, "")
	for _, tc := range []struct {
		path   string
		status int
		code   string
	}{
		{"/healthz", 200, "ok"},
		{"/v1/live/x?topic=poker", 404, "unknown_source"},
		{"/v1/live/twitch", 400, "invalid_query"},
		{"/v1/live/twitch?topic=cards", 400, "invalid_query"},
		{"/v1/live/twitch?topic=poker&topic=casino", 400, "invalid_query"},
		{"/v1/live/kick?topic=cs2&mode=clips", 400, "invalid_query"},
		{"/v1/live/youtube?topic=cs2&url=https://invalid.test", 400, "invalid_query"},
		{"/v1/live/twitter?topic=poker", 404, "unknown_source"},
		{"/v1/live/twitch?topic=poker", 503, "not_configured"},
		{"/v1/live/kick?topic=cs2", 503, "not_configured"},
		{"/v1/live/youtube?topic=unknown", 400, "invalid_query"},
	} {
		w := request(h, tc.path, "https://troyanoff97.github.io")
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || w.Header().Get("Access-Control-Allow-Origin") != "https://troyanoff97.github.io" || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	for _, origin := range []string{"https://localhost:8080", "http://127.0.0.1:3000", "http://[::1]:3000"} {
		if w := request(h, "/healthz", origin); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Error(origin)
		}
	}
	for _, origin := range []string{"null", "http://localhost.invalid", "https://troyanoff97.github.io.attacker.com", "http://localhost@invalid.test", "file://localhost"} {
		if w := request(h, "/healthz", origin); w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Error(origin)
		}
	}
	for method, status := range map[string]int{"OPTIONS": 204, "POST": 405} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/healthz", nil))
		if w.Code != status {
			t.Error(method, w.Code)
		}
	}
}

func TestProviders(t *testing.T) {
	var tokens, pages atomic.Int32
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.URL.String() == "https://id.twitch.tv/oauth2/token" || r.URL.String() == "https://id.kick.com/oauth/token" {
			tokens.Add(1)
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				r.FormValue("client_id") != "client" || r.FormValue("client_secret") != "private" || r.FormValue("grant_type") != "client_credentials" {
				t.Error("bad app authentication")
			}
			return response(200, `{"access_token":"test","expires_in":3600}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer test" || (r.URL.Host == "api.twitch.tv" && r.Header.Get("Client-Id") != "client") {
			t.Error("missing authorization")
		}
		switch r.URL.Path {
		case "/helix/games":
			if q.Get("name") != "Poker" {
				t.Error("wrong game name")
			}
			return response(200, `{"data":[{"id":"22","name":"Poker"}]}`), nil
		case "/public/v2/categories":
			if q.Get("name") != "Counter-Strike 2" {
				t.Error("category")
			}
			return response(200, `{"data":[{"id":300,"name":"Counter-Strike 2"}]}`), nil
		case "/helix/streams":
			pages.Add(1)
			if q.Get("game_id") != "22" {
				t.Error("wrong game")
			}
			if q.Get("after") == "cursor" {
				return response(200, `{"data":[{"user_login":"one","user_name":"One"},{"user_login":"two","user_name":"Two"}]}`), nil
			}
			return response(200, `{"data":[{"user_login":"one","user_name":"One","title":"Live","thumbnail_url":"https://static-cdn.jtvnw.net/{width}x{height}"}],"pagination":{"cursor":"cursor"}}`), nil
		case "/helix/clips":
			start, startErr := time.Parse(time.RFC3339, q.Get("started_at"))
			end, endErr := time.Parse(time.RFC3339, q.Get("ended_at"))
			if q.Get("game_id") != "22" || startErr != nil || endErr != nil || end.Sub(start) != 24*time.Hour {
				t.Error("expected the same game and a 24-hour clip window")
			}
			return response(200, `{"data":[{"id":"sample","broadcaster_name":"One","title":"Great hand","thumbnail_url":"https://clips-media-assets.twitch.tv/123-preview-480x272.jpg"}]}`), nil
		case "/public/v2/livestreams":
			if q.Get("category_id") != "300" {
				t.Error("wrong category")
			}
			return response(200, `{"data":[{"channel":{"slug":"some-channel"},"broadcaster_user":{"username":"Player"},"title":"Playing","thumbnail":"http://evil.invalid/tracker","has_mature_content":true}]}`), nil
		}
		return nil, errors.New("unexpected request")
	})}
	p := newProvider("twitch", "client", "private", c)
	k := newProvider("kick", "client", "private", c)
	h := handler(map[string]*provider{"twitch": p, "kick": k}, "")
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(h, "/v1/live/twitch?topic=poker", "")
			var result feed
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != 2 || result.Items[0].Thumbnail != "https://static-cdn.jtvnw.net/640x360" || !result.Items[1].Live || result.FetchedAt.IsZero() {
				t.Error(w.Code, w.Body.String())
			}
		}()
	}
	wg.Wait()
	clips, err := p.snapshot(t.Context(), "poker", true)
	if err != nil || len(clips.Items) != 1 || clips.Items[0].Live || clips.Items[0].URL != "https://clips.twitch.tv/sample" ||
		clips.Items[0].Thumbnail != "https://clips-media-assets.twitch.tv/123-preview-480x272.jpg" {
		t.Error(clips, err)
	}
	rows, err := k.snapshot(t.Context(), "cs2", false)
	if err != nil || len(rows.Items) != 1 || rows.Items[0].URL != "https://kick.com/some-channel" || !rows.Items[0].Mature || rows.Items[0].Thumbnail != "" {
		t.Error(rows, err)
	}
	if tokens.Load() != 2 || pages.Load() != 2 {
		t.Fatal("duplicate page or token fetch", tokens.Load(), pages.Load())
	}
}

func TestClipThumbnailHosts(t *testing.T) {
	const preview = "https://clips-media-assets2.twitch.tv/AT-cm%7C123-preview-480x272.jpg"
	if imageURL(preview) != preview {
		t.Error("missing clip preview")
	}
	for _, u := range []string{
		"https://clips-media-assets.twitch.tv.invalid/preview.jpg",
		"https://example.twitch.tv/preview.jpg",
		"http://clips-media-assets.twitch.tv/preview.jpg",
	} {
		if imageURL(u) != "" {
			t.Errorf("accepted %s", u)
		}
	}
}

func TestKickCasinoPagination(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://id.kick.com/oauth/token":
			return response(200, `{"access_token":"test","expires_in":3600}`), nil
		case "https://api.kick.com/public/v2/categories?name=Slots+%26+Casino":
			return response(200, `{"data":[{"id":1,"name":"Slots"},{"id":2,"name":"Slots & Casino"}]}`), nil
		case "https://api.kick.com/public/v2/livestreams?category_id=2&limit=12":
			return response(200, `{"data":[],"pagination":{"next_cursor":"abc+="}}`), nil
		case "https://api.kick.com/public/v2/livestreams?category_id=2&cursor=abc%2B%3D&limit=12":
			return response(200, `{"data":[{"channel":{"slug":"cards-2"},"broadcaster_user":{"username":"Cards"},"title":"Live","has_mature_content":true,"thumbnail":"https://images.kick.com/example.jpg"}],"pagination":{"next_cursor":""}}`), nil
		}
		return nil, errors.New("unexpected request")
	})}
	p := newProvider("kick", "client", "private", client)
	f, err := p.snapshot(t.Context(), "casino", false)
	want := item{
		Title: "Live", URL: "https://kick.com/cards-2", Channel: "Cards",
		Thumbnail: "https://images.kick.com/example.jpg", Live: true, Mature: true,
	}
	if err != nil || len(f.Items) != 1 || f.Items[0] != want {
		t.Fatal(f, err)
	}
}

func TestKickStreamMetadata(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return response(200, `{"data":[
			{"id":"123e4567-e89b-12d3-a456-426614174000","channel":{"slug":"one"},"broadcaster_user":{"id":9007199254740993,"username":"One"},"language_code":"pt-BR","started_at":"2026-01-03T09:15:00-03:00"},
			{"id":"https://invalid.test","channel":{"slug":"two"},"broadcaster_user":{"id":-3,"username":"Two"},"language_code":"<bad>","started_at":"unknown"}
		]}`), nil
	})}
	p := newProvider("kick", "", "", client)
	rows, _, err := p.kickPage(t.Context(), nil, "1", "")
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if rows[0].Language != "pt-BR" || rows[0].StartedAt != "2026-01-03T12:15:00Z" {
		t.Error(rows[0])
	}
	if rows[0].ChannelID != "9007199254740993" || rows[0].BroadcastID != "123e4567-e89b-12d3-a456-426614174000" || rows[0].License != "" {
		t.Error(rows[0])
	}
	raw, err := json.Marshal(rows[1])
	if err != nil || string(raw) != `{"title":"","url":"https://kick.com/two","channel":"Two","thumbnail":"","live":true}` {
		t.Error(string(raw), err)
	}
}

func TestYouTubeSearchMetadata(t *testing.T) {
	want := strings.Repeat("я", 1999) + "🎲"
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/feeds/videos.xml":
			return youtubeAtomFixture(r.URL.Query().Get("channel_id"), "abcdefghijk"), nil
		case "/youtube/v3/search":
			return response(200, `{"items":[]}`), nil
		}
		return response(200, `{"items":[{"id":"abcdefghijk","status":{"privacyStatus":"public","license":"youtube"},"snippet":{"title":"Final","liveBroadcastContent":"none",
			"channelId":"UCabc","channelTitle":"Player","publishedAt":"2026-01-02T03:04:05.250Z","description":"\u0000`+want+`more"
		}}]}`), nil
	})}
	p := newProvider("youtube", "", "fixture", client)
	w := request(handler(map[string]*provider{"youtube": p}, ""), "/v1/live/youtube?topic=cs2", "")
	var result struct {
		Items []map[string]any `json:"items"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != 1 {
		t.Fatal(w.Code)
	}
	got := result.Items[0]
	if got["channel_id"] != "UCabc" || got["license"] != "youtube" || got["broadcast_id"] != nil {
		t.Fatal("unexpected upload identity", got)
	}
	if got["published_at"] != "2026-01-02T03:04:05.25Z" || got["description"] != want {
		t.Error("incorrect publication timestamp or Unicode excerpt")
	}
}

func TestBackoffAndSecrets(t *testing.T) {
	old := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	var calls int
	bad := newProvider("twitch", "client", "private", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		res := response(429, "private")
		res.Header.Set("Retry-After", "60")
		return res, nil
	})})
	ok := newProvider("youtube", "", "private", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/feeds/videos.xml" {
			if r.Header.Get("X-Goog-Api-Key") != "" {
				t.Error("key on Atom request")
			}
			return youtubeAtomFixture(r.URL.Query().Get("channel_id"), "abcdefghijk"), nil
		}
		if r.Header.Get("X-Goog-Api-Key") != "private" || strings.Contains(r.URL.String(), "private") {
			t.Error("API key must use the header")
		}
		if r.URL.Path == "/youtube/v3/search" {
			return response(200, `{"items":[{"id":{"videoId":"abcdefghijk"}}]}`), nil
		}
		return response(200, `{"items":[{"id":"abcdefghijk","status":{"privacyStatus":"public"},"liveStreamingDetails":{"actualStartTime":"2026-01-01T00:00:00Z"},"snippet":{"title":"Live","channelTitle":"Player","liveBroadcastContent":"live","thumbnails":{"medium":{"url":"https://i.ytimg.com/foo.jpg"}}}}]}`), nil
	})})
	h := handler(map[string]*provider{"twitch": bad, "youtube": ok}, "")
	for range 2 {
		w := request(h, "/v1/live/twitch?topic=poker", "")
		if w.Code != 503 || !strings.Contains(w.Body.String(), "rate_limited") {
			t.Error(w.Code, w.Body.String())
		}
	}
	if calls != 1 || time.Until(bad.blockedUntil) < 55*time.Second {
		t.Error("backoff ignored")
	}
	if w := request(h, "/v1/live/youtube?topic=poker", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"live":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	ok.used = 90
	if f, err := ok.snapshot(t.Context(), "cs2", false); err != nil || f.Fallback != "quota" || f.Mode != "atom" || f.Items[0].Live {
		t.Fatal("quota fallback missing")
	}
	bad.blockedUntil = time.Time{}
	bad.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { return nil, errors.New("network failure: private") })
	w := request(h, "/v1/live/twitch?topic=poker", "")
	if w.Code != 502 || strings.Contains(w.Body.String(), "private") || strings.Contains(logs.String(), "private") {
		t.Fatal("unsafe failure handling")
	}
}

func TestAtomSnapshot(t *testing.T) {
	dir := t.TempDir()
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		id := r.URL.Query().Get("channel_id")
		body := fmt.Sprintf(`<feed xmlns:yt="urn:youtube" xmlns:media="urn:media"><entry>
			<yt:channelId>%s</yt:channelId><yt:videoId>abcdefghijk</yt:videoId>
			<title>A &amp; B</title><author><name>Channel</name></author>
			<published>2026-01-02T03:04:05+05:00</published>
			<media:group>
				<media:thumbnail url="https://i.ytimg.com/a.jpg"/>
				<media:description>CS2 &amp; poker&#10;Раунд 1</media:description>
			</media:group>
		</entry></feed>`, id)
		return response(200, body), nil
	})}
	if err := exportFeeds(t.Context(), dir, c); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"poker", "cs2"} {
		var f feed
		b, err := os.ReadFile(filepath.Join(dir, "youtube-"+key+".json"))
		if err != nil || json.Unmarshal(b, &f) != nil || f.Source != "youtube" || len(f.Items) != 1 || f.Items[0].Title != "A & B" || f.Items[0].Live || f.Items[0].Thumbnail != "https://i.ytimg.com/a.jpg" {
			t.Error(string(b), err)
		}
	}
	p := newProvider("youtube", "", "", c)
	result, err := p.snapshot(t.Context(), "poker", false)
	if err != nil || result.Mode != "atom" {
		t.Error(result, err)
	}
	if len(result.Items) != 1 || result.Items[0].Description != "CS2 & poker\nРаунд 1" || result.Items[0].PublishedAt != "2026-01-01T22:04:05Z" {
		t.Error(result)
	}
}

func TestSchemaChange(t *testing.T) {
	for _, s := range []string{`{"items":[]}`, `{"data":[{"channel":{"slug":"javascript:alert(1)"}}]}`, "<html>"} {
		p := newProvider("kick", "", "", &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return response(200, s), nil })})
		if _, _, err := p.kickPage(context.Background(), nil, "1", ""); !errors.Is(err, errSchema) {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestFailedChannelDoesNotBlockAnotherTopic(t *testing.T) {
	attempts := 0
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		id := r.URL.Query().Get("channel_id")
		if id == channels["cs2"] {
			attempts++
			return response(502, "down"), nil
		}
		return youtubeAtomFixture(id, "abcdefghijk"), nil
	})}
	p := newProvider("youtube", "", "", client)
	if _, err := p.snapshot(t.Context(), "cs2", false); err == nil {
		t.Fatal("expected an upstream error")
	}
	f, err := p.snapshot(t.Context(), "casino", false)
	if err != nil || f.Mode != "atom" || len(f.Items) != 1 || !f.Items[0].Mature || f.Items[0].Live {
		t.Fatal(f, err)
	}
	if _, err = p.snapshot(t.Context(), "cs2", false); !errors.Is(err, errThrottled) || attempts != 1 {
		t.Fatal("missing per-channel backoff")
	}
}
