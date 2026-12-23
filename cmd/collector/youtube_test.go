package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func youtubeAtomFixture(channel string, ids ...string) *http.Response {
	var xml strings.Builder
	xml.WriteString(`<feed xmlns:yt="urn:youtube">`)
	for _, id := range ids {
		fmt.Fprintf(&xml, `<entry><yt:channelId>%s</yt:channelId><yt:videoId>%s</yt:videoId><title>Upload</title><author><name>Channel</name></author></entry>`, channel, id)
	}
	xml.WriteString("</feed>")
	return response(200, xml.String())
}

func youtubeVideoFixture(id, state, details string) string {
	return fmt.Sprintf(`{"id":%q,"snippet":{"channelTitle":"Poker Channel","title":"Casino Video","liveBroadcastContent":%q,"defaultAudioLanguage":"en-US"},"status":{"privacyStatus":"public"},"liveStreamingDetails":{%s}}`, id, state, details)
}

func TestYouTubeLiveRelevance(t *testing.T) {
	for _, c := range []struct {
		key           string
		video         item
		curated, want bool
	}{
		{"poker", item{Title: "Radio show"}, false, false},
		{"poker", item{Channel: "Poker League"}, false, true},
		{"poker", item{Title: "Main Event"}, true, true},
		{"poker", item{Title: "Poker final", Description: "Tournament rerun"}, false, false},
		{"cs2", item{Title: "RERUN: CS2 highlights"}, true, false},
		{"cs2", item{Description: "Counter-Strike 2"}, false, true},
		{"casino", item{Title: "Казино в прямом эфире"}, false, true},
		{"casino", item{Title: "CS2 finals"}, false, false},
	} {
		if relevantLive(c.key, c.video, c.curated) != c.want {
			t.Errorf("unexpected relevance for %s: %+v", c.key, c.video)
		}
	}
}

func TestYouTubeRechecksLiveStatus(t *testing.T) {
	const started = `"actualStartTime":"2024-01-01T03:00:00+03:00"`
	var searches, checks int
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.URL.Host == "www.youtube.com" {
			if r.Header.Get("X-Goog-Api-Key") != "" || q.Get("channel_id") != channels["casino"] {
				t.Fatal("invalid channel request")
			}
			return youtubeAtomFixture(channels["casino"], "upload", "upcoming", "upload", "live", "hidden", "missing"), nil
		}
		if r.Header.Get("X-Goog-Api-Key") != "fixture" || strings.Contains(r.URL.String(), "fixture") {
			t.Fatal("expected header-only API key")
		}
		switch r.URL.Path {
		case "/youtube/v3/search":
			searches++
			if q.Get("type") != "video" || q.Get("eventType") != "live" || q.Get("q") != topics["casino"].youtube || q.Get("safeSearch") != "moderate" || q.Get("order") != "viewCount" {
				t.Fatal("invalid discovery query")
			}
			return response(200, `{"items":[{"id":{"videoId":"live"}},{"id":{"videoId":"second"}},{"id":{"videoId":"second"}},{"id":{"videoId":"bad"}},{"id":{"videoId":"ended"}},{"id":{"videoId":"future"}},{"id":{"videoId":"archive"}}]}`), nil
		case "/youtube/v3/videos":
			checks++
			if q.Get("id") != "upload,upcoming,live,hidden,missing,second,bad,ended,future,archive" {
				t.Fatal("unexpected candidate IDs")
			}
			actual := started
			if checks > 1 {
				actual += `,"actualEndTime":"2024-01-01T05:00:00Z"`
			}
			rows := []string{
				youtubeVideoFixture("second", "live", actual),
				youtubeVideoFixture("live", "live", actual),
				youtubeVideoFixture("upload", "none", ""),
				youtubeVideoFixture("upcoming", "upcoming", ""),
				youtubeVideoFixture("bad", "live", `"actualStartTime":"invalid"`),
				youtubeVideoFixture("ended", "live", started+`,"actualEndTime":"2024-01-01T05:00:00Z"`),
				youtubeVideoFixture("future", "live", `"actualStartTime":"2100-01-01T00:00:00Z"`),
				youtubeVideoFixture("archive", "none", ""),
				strings.Replace(youtubeVideoFixture("hidden", "live", started), "public", "private", 1),
				youtubeVideoFixture("other", "live", started),
			}
			return response(200, `{"items":[`+strings.Join(rows, ",")+`]}`), nil
		}
		t.Fatal("unexpected path")
		return nil, nil
	})}
	p := newProvider("youtube", "", "fixture", client)
	for i, allow := range []bool{true, false, true} {
		rows, mode, fallback, err := p.youtubeFeed(t.Context(), "casino", allow)
		if err != nil || mode != "search" || fallback != "" || searches != 1 || checks != i+1 || p.used != 1 {
			t.Fatalf("%v %s %s searches=%d checks=%d", err, mode, fallback, searches, checks)
		}
		if i == 0 {
			if len(rows) != 3 || rows[0].URL != youtubeWatch+"live" || rows[1].URL != youtubeWatch+"second" {
				t.Fatal(rows)
			}
			for _, row := range rows[:2] {
				if !row.Live || !row.Mature || row.StartedAt != "2024-01-01T00:00:00Z" || row.Language != "en-US" {
					t.Fatal(row)
				}
			}
			rows = rows[2:]
		}
		if len(rows) != 1 || rows[0].Live || !rows[0].Mature || rows[0].URL != youtubeWatch+"upload" {
			t.Fatal(rows)
		}
	}
}

func TestYouTubeDiscoveryBudget(t *testing.T) {
	searches := 0
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/feeds/videos.xml":
			return youtubeAtomFixture(channels["cs2"]), nil
		case "/youtube/v3/search":
			searches++
			if r.URL.Query().Get("safeSearch") != "moderate" || r.URL.Query().Get("q") != "CS2" {
				t.Fatal("expected a topic-specific search")
			}
			return response(200, `{"items":[]}`), nil
		default:
			t.Fatal("empty candidate list should skip verification")
			return nil, nil
		}
	})})
	for i, allow := range []bool{false, true, true} {
		rows, _, _, err := p.youtubeFeed(t.Context(), "cs2", allow)
		if err != nil || rows == nil || len(rows) != 0 || searches != min(1, i) {
			t.Fatalf("attempt %d: %v %v searches=%d", i, rows, err, searches)
		}
	}
	p.discoveries["cs2"] = discovery{at: time.Now().Add(-time.Hour), ids: []string{"old"}}
	p.used = 90
	_, mode, fallback, err := p.youtubeFeed(t.Context(), "cs2", true)
	if err != nil || mode != "atom" || fallback != "quota" || searches != 1 {
		t.Fatal(mode, fallback, err, searches)
	}
	p.day = "2000-01-01"
	if _, _, _, err := p.youtubeFeed(t.Context(), "cs2", true); err != nil || searches != 2 || p.used != 1 {
		t.Fatal(err, searches, p.used)
	}
}

func TestYouTubeAtomFallback(t *testing.T) {
	for _, tc := range []struct {
		name, key    string
		code         int
		body, reason string
	}{
		{"no key", "", 0, "", ""},
		{"forbidden", "fixture", 403, `{"error":{"message":"secret"}}`, "auth"},
		{"invalid key", "fixture", 400, `{"error":{"details":[{"reason":"API_KEY_INVALID"}]}}`, "auth"},
		{"exhausted", "fixture", 403, `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`, "quota"},
		{"rate limited", "fixture", 429, "secret", "quota"},
		{"outage", "fixture", 503, "secret", "upstream"},
		{"invalid response", "fixture", 200, `{}`, "upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProvider("youtube", "", tc.key, &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "www.youtube.com" {
					return youtubeAtomFixture(channels["casino"], "one", "one"), nil
				}
				if tc.key == "" || r.URL.Path != "/youtube/v3/videos" {
					t.Fatal("unexpected API request")
				}
				return response(tc.code, tc.body), nil
			})})
			rows, mode, reason, err := p.youtubeFeed(t.Context(), "casino", false)
			if err != nil || mode != "atom" || reason != tc.reason || len(rows) != 1 || rows[0].Live || !rows[0].Mature {
				t.Fatal(rows, mode, reason, err)
			}
		})
	}
}

func TestYouTubeLimitsAndFailedAtom(t *testing.T) {
	var uploads, liveIDs, videos []string
	for i := range 16 {
		upload, live := fmt.Sprintf("video%d", i), fmt.Sprintf("live%d", i)
		uploads = append(uploads, upload)
		liveIDs = append(liveIDs, live)
		videos = append(videos, youtubeVideoFixture(upload, "none", ""), youtubeVideoFixture(live, "live", `"actualStartTime":"2024-01-01T00:00:00Z"`))
	}
	// The second live stream carries an age restriction outside the casino category.
	videos[3] = strings.Replace(videos[3], `{`, `{"contentDetails":{"contentRating":{"ytRating":"ytAgeRestricted"}},`, 1)
	// Only explicit publisher markers move ahead of ordinary search hits.
	videos[27] = strings.Replace(videos[27], `"public"`, `"public","license":"creativeCommon"`, 1)
	videos[29] = strings.Replace(videos[29], "Casino Video", "[RiverScope:one.example] Poker", 1)
	videos[31] = strings.Replace(videos[31], `"title":`, `"description":"https://two.example/.well-known/riverscope.json","title":`, 1)
	failed := false
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/feeds/videos.xml":
			if failed {
				return response(429, "secret"), nil
			}
			return youtubeAtomFixture(channels["poker"], uploads...), nil
		case "/youtube/v3/videos":
			if !strings.Contains(r.URL.Query().Get("part"), "contentDetails") {
				t.Fatal("missing age rating request")
			}
			return response(200, `{"items":[`+strings.Join(videos, ",")+`]}`), nil
		default:
			t.Fatal("unexpected search request")
			return nil, nil
		}
	})})
	p.discoveries["poker"] = discovery{at: time.Now(), ids: liveIDs}
	rows, mode, _, err := p.youtubeFeed(t.Context(), "poker", false)
	if err != nil || mode != "search" || len(rows) != 24 || !rows[8].Live || rows[9].Live {
		t.Fatal(mode, len(rows), err)
	}
	if rows[0].BroadcastID != "live14" || rows[1].BroadcastID != "live15" || rows[2].BroadcastID != "live0" || rows[2].Mature || !rows[3].Mature {
		t.Fatal("lost publisher priority, discovery order or age labels")
	}
	uploads = uploads[:10]
	rows, _, _, err = p.youtubeFeed(t.Context(), "poker", false)
	if err != nil || len(rows) != 24 || !rows[13].Live || rows[14].URL != youtubeWatch+"video0" {
		t.Fatal("did not fill free slots with live videos", len(rows), err)
	}
	failed = true
	rows, mode, _, err = p.youtubeFeed(t.Context(), "poker", false)
	if err != nil || mode != "search" || len(rows) != len(liveIDs) || !rows[15].Live {
		t.Fatal(mode, len(rows), err)
	}
	delete(p.discoveries, "poker")
	_, _, _, err = p.youtubeFeed(t.Context(), "poker", false)
	var failure httpFailure
	if !errors.As(err, &failure) || failure.status != 429 {
		t.Fatal(err)
	}
}

func TestAllVerifiedCCBroadcastsFit(t *testing.T) {
	var ids, videos []string
	for i := range 24 {
		id := fmt.Sprintf("livestream%d", i)
		ids = append(ids, id)
		video := youtubeVideoFixture(id, "live", `"actualStartTime":"2024-01-01T00:00:00Z"`)
		videos = append(videos, strings.Replace(video, `"public"`, `"public","license":"creativeCommon"`, 1))
	}
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/youtube/v3/videos" || r.URL.Query().Get("id") != strings.Join(ids, ",") {
			t.Fatal("unexpected discovery request")
		}
		return response(200, `{"items":[`+strings.Join(videos, ",")+`]}`), nil
	})})
	p.discoveries["creativeCommon/poker"] = discovery{at: time.Now(), ids: ids}
	result, err := p.candidates(t.Context(), "poker", false)
	if err != nil || len(result.Items) != 24 || result.Items[23].BroadcastID != ids[23] {
		t.Fatal("lost CC candidates", len(result.Items), err)
	}
}

func TestYouTubeScheduledThenInteractive(t *testing.T) {
	var searches, checks int
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/feeds/videos.xml":
			return youtubeAtomFixture(channels["cs2"], "upload"), nil
		case "/youtube/v3/search":
			searches++
			return response(403, `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`), nil
		case "/youtube/v3/videos":
			checks++
			return response(200, `{"items":[`+youtubeVideoFixture("upload", "none", "")+`]}`), nil
		default:
			t.Fatal("unexpected endpoint")
			return nil, nil
		}
	})})
	scheduled, err := p.collect(t.Context(), "cs2", false, false)
	if err != nil || len(scheduled.Items) != 1 || scheduled.Mode != "search" || checks != 1 || searches != 0 {
		t.Fatal(scheduled, err)
	}
	for range 2 {
		interactive, err := p.collect(t.Context(), "cs2", false, true)
		if err != nil || interactive.Mode != "atom" || interactive.Fallback != "quota" || len(interactive.Items) != 1 || interactive.Items[0].Live {
			t.Fatal(interactive, err)
		}
	}
	if searches != 1 || checks != 1 || p.used != 1 {
		t.Fatal("did not reuse the fallback snapshot")
	}
}

func TestColdChannelSyncKeepsDiscoveryPending(t *testing.T) {
	calls := 0
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/feeds/videos.xml" {
			return youtubeAtomFixture(channels["poker"]), nil
		}
		if r.URL.Path != "/youtube/v3/search" {
			t.Fatal("unexpected URL")
		}
		calls++
		return response(200, `{"items":[]}`), nil
	})})
	for _, discover := range []bool{false, true, true} {
		f, err := p.collect(t.Context(), "poker", false, discover)
		if err != nil || f.DiscoveryPending == discover || calls != min(1, p.used) {
			t.Fatal(f, calls, err)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
	// A five-minute status cache may overlap the hourly discovery boundary.
	p.discoveries["poker"] = discovery{time.Now().Add(-time.Hour), []string{}}
	if f, err := p.collect(t.Context(), "poker", false, true); err != nil || f.DiscoveryPending || calls != 2 {
		t.Fatal(f, calls, err)
	}
}

func TestHostedDiscoverySharesQuotaAndHonorsCancellation(t *testing.T) {
	searches := 0
	p := newProvider("youtube", "", "fixture", &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/feeds/videos.xml":
			return youtubeAtomFixture(r.URL.Query().Get("channel_id")), nil
		case "/youtube/v3/search":
			searches++
			return response(200, `{"items":[]}`), nil
		default:
			t.Fatal("unexpected upstream")
			return nil, nil
		}
	})})
	p.refreshGames(t.Context())
	p.refreshGames(t.Context())
	if p.used != 4 || searches != 4 || len(p.discoveries) != 4 {
		t.Fatal(p.used, searches, p.discoveries)
	}
	stale := discovery{time.Now().Add(-time.Hour * 2), []string{}}
	p.discoveries["poker"] = stale
	p.discoveries[creativeCommon+"/poker"] = stale
	p.refreshGames(t.Context())
	if p.used != 5 || searches != 5 {
		t.Fatal(p.used, searches)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	delete(p.discoveries, "poker")
	p.discoverGames(ctx)
	if searches != 5 {
		t.Fatal(searches)
	}
}
