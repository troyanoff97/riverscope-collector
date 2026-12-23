package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const youtubeWatch = "https://www.youtube.com/watch?v="
const creativeCommon = "creativeCommon"
const candidateDiscoveryTTL = 6 * time.Hour

// Only IDs survive discovery. A video's live status and license must be rechecked.
type discovery struct {
	at  time.Time
	ids []string
}

// Google uses 403 for both quota and authorization failures. Only expose known
// categories, never upstream error details that might contain credentials.
func youtubeFailure(resp *http.Response) error {
	type reason struct{ Reason string }
	var body struct {
		Error struct{ Errors, Details []reason }
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&body) == nil {
		for _, e := range append(body.Error.Errors, body.Error.Details...) {
			switch e.Reason {
			case "quotaExceeded", "dailyLimitExceeded", "rateLimitExceeded", "userRateLimitExceeded", "RATE_LIMIT_EXCEEDED":
				return errThrottled
			case "keyInvalid", "API_KEY_INVALID", "accessNotConfigured", "SERVICE_DISABLED":
				return httpFailure{status: http.StatusUnauthorized}
			}
		}
	}
	return httpFailure{resp.StatusCode, retryDelay(resp.Header)}
}

func (p *provider) youtubeIDs(ctx context.Context, key, license string, allowDiscovery bool) ([]string, error) {
	slot, ttl := key, time.Hour
	if license != "" {
		slot, ttl = license+"/"+key, candidateDiscoveryTTL
	}
	if cached, ok := p.discoveries[slot]; ok && time.Since(cached.at) < ttl {
		return cached.ids, nil
	}
	if !allowDiscovery {
		return nil, nil
	}
	if day := time.Now().In(p.pacific).Format(time.DateOnly); day != p.day {
		p.day, p.used = day, 0
	}
	if p.used >= 90 {
		return nil, errThrottled
	}
	p.used++
	q := url.Values{
		"part": {"snippet"}, "type": {"video"}, "eventType": {"live"}, "q": {topics[key].youtube},
		"maxResults": {"24"}, "safeSearch": {"moderate"}, "order": {"viewCount"}, "fields": {"items(id/videoId)"},
	}
	if license != "" {
		q.Set("videoLicense", license)
	}
	var res struct {
		Items []struct{ ID struct{ VideoID string } }
	}
	headers := http.Header{"X-Goog-Api-Key": {p.secret}}
	if err := getJSON(ctx, p.client, "https://www.googleapis.com/youtube/v3/search?"+q.Encode(), nil, headers, &res); err != nil {
		return nil, err
	}
	if res.Items == nil || len(res.Items) > 24 {
		return nil, errSchema
	}
	ids := make([]string, 0, len(res.Items))
	for _, row := range res.Items {
		if !validID.MatchString(row.ID.VideoID) {
			return nil, errSchema
		}
		ids = append(ids, row.ID.VideoID)
	}
	slog.Info("YouTube discovery", "topic", key, "candidates", len(ids), "searches_today", p.used)
	p.discoveries[slot] = discovery{time.Now(), ids}
	return ids, nil
}

func (p *provider) youtubeFeed(ctx context.Context, key string, allowDiscovery bool) (items []item, mode string, fallback string, err error) {
	rows, atomErr := p.channelFeed(ctx, channels[key])
	atom := make([]item, 0, 15)
	channel := make([]string, 0, 15)
	for _, row := range rows {
		id := strings.TrimPrefix(row.URL, youtubeWatch)
		if !slices.Contains(channel, id) {
			row.Mature = key == "casino"
			atom = append(atom, row)
			channel = append(channel, id)
		}
		if len(atom) == 15 {
			break
		}
	}
	if p.secret == "" {
		return atom, "atom", "", atomErr
	}

	ids, err := p.youtubeIDs(ctx, key, "", allowDiscovery)
	if err == nil {
		items, err = p.youtubeVideos(ctx, ids, channel, key, "")
	}
	if err == nil {
		if len(items) == 0 && atomErr != nil {
			return nil, "atom", "", atomErr
		}
		return items, "search", "", nil
	}
	if atomErr != nil {
		return nil, "atom", "", err
	}
	fallback = "upstream"
	var failure httpFailure
	if errors.Is(err, errThrottled) || (errors.As(err, &failure) && failure.status == 429) {
		fallback = "quota"
	} else if failureLabel(err) == "auth" {
		fallback = "auth"
	}
	return atom, "atom", fallback, nil
}

// Live search can return unrelated popular shows and explicitly labeled replays.
// Trust the curated channel's topic, but require evidence for wider search hits.
var youtubeTopics = map[string]*regexp.Regexp{
	"casino": regexp.MustCompile(`(?i)casino|казино|слот|рулетк|блэкджек|\bslots?\b|roulette|blackjack|baccarat`),
	"poker":  regexp.MustCompile(`(?i)poker|покер|hold[ ’']?em|холдем|홀덤|포커|ポーカー|德州撲克`),
	"cs2":    regexp.MustCompile(`(?i)\bcs[ -]?2\b|кс[ -]?2|counter[ -]?strike`),
}

var youtubeReplay = regexp.MustCompile(`(?i)re-?run|rebroadcast|повторная трансляция|запись эфира`)
var youtubePermissionHint = regexp.MustCompile(`(?i)\[RiverScope:|/\.well-known/riverscope\.json|https://[^\s]+(\.rss|\.xml|/feed|/rss)/?(\s|$)`)

func relevantLive(key string, v item, curated bool) bool {
	if youtubeReplay.MatchString(v.Title) || youtubeReplay.MatchString(v.Description) {
		return false
	}
	match := youtubeTopics[key]
	return curated || match.MatchString(v.Channel) || match.MatchString(v.Title) || match.MatchString(v.Description)
}

// One videos.list call covers at most 24 search IDs and 15 channel uploads.
// Keep channel order even when YouTube returns the details out of order.
func (p *provider) youtubeVideos(ctx context.Context, found, channel []string, key, license string) ([]item, error) {
	ids := channel
	for _, id := range found {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []item{}, nil
	}
	q := url.Values{"part": {"snippet,status,contentDetails,liveStreamingDetails"}, "id": {strings.Join(ids, ",")}}
	var res struct {
		Items []struct {
			ID             string
			Status         struct{ PrivacyStatus, License string }
			ContentDetails struct{ ContentRating struct{ YTRating string } }
			Snippet        struct {
				ChannelID                                                                                 string
				Title, ChannelTitle, Description, PublishedAt, LiveBroadcastContent, DefaultAudioLanguage string
				Thumbnails                                                                                struct{ Medium struct{ URL string } }
			}
			LiveStreamingDetails struct{ ActualStartTime, ActualEndTime, ScheduledStartTime string }
		}
	}
	headers := http.Header{"X-Goog-Api-Key": {p.secret}}
	if err := getJSON(ctx, p.client, "https://www.googleapis.com/youtube/v3/videos?"+q.Encode(), nil, headers, &res); err != nil {
		return nil, err
	}
	if res.Items == nil {
		return nil, errSchema
	}
	verified := make(map[string]item)
	reportedLive := 0
	for _, row := range res.Items {
		s, d := row.Snippet, row.LiveStreamingDetails
		if !slices.Contains(ids, row.ID) || row.Status.PrivacyStatus != "public" || s.Title == "" || s.ChannelTitle == "" {
			continue
		}
		if license != "" && row.Status.License != license {
			continue
		}
		v := item{
			URL: youtubeWatch + row.ID, Title: s.Title, Channel: s.ChannelTitle,
			Mature:      key == "casino" || row.ContentDetails.ContentRating.YTRating == "ytAgeRestricted",
			Description: descriptionExcerpt(s.Description), Thumbnail: imageURL(s.Thumbnails.Medium.URL),
			PublishedAt: utcTimestamp(s.PublishedAt),
		}
		if len(s.DefaultAudioLanguage) <= 63 && languageTag.MatchString(s.DefaultAudioLanguage) {
			v.Language = s.DefaultAudioLanguage
		}
		if validID.MatchString(s.ChannelID) {
			v.ChannelID = s.ChannelID
		}
		if row.Status.License == "youtube" || row.Status.License == creativeCommon {
			v.License = row.Status.License
		}
		switch s.LiveBroadcastContent {
		case "live":
			reportedLive++
			start, err := time.Parse(time.RFC3339, d.ActualStartTime)
			if err != nil || start.IsZero() || start.After(time.Now()) || d.ActualEndTime != "" {
				continue
			}
			if !relevantLive(key, v, slices.Contains(channel, row.ID)) {
				continue
			}
			v.Live, v.StartedAt, v.BroadcastID = true, start.UTC().Format(time.RFC3339Nano), row.ID
		case "none":
			if !slices.Contains(channel, row.ID) || (d.ScheduledStartTime != "" && d.ActualStartTime == "") {
				continue
			}
		default:
			continue
		}
		verified[row.ID] = v
	}
	live := make([]item, 0, 24)
	var remaining, uploads []item
	for _, id := range ids {
		if v, ok := verified[id]; ok {
			if !v.Live {
				uploads = append(uploads, v)
			} else if key != "radio" && (youtubePermissionHint.MatchString(v.Title) || youtubePermissionHint.MatchString(v.Description)) {
				// A marker prioritizes permission checks. Only the engine verifies a grant.
				live = append(live, v)
			} else {
				remaining = append(remaining, v)
			}
		}
	}
	live = append(live, remaining...)
	live = live[:min(len(live), 24-len(uploads))]
	slog.Info("YouTube verification", "candidates", len(found), "requested", len(ids), "returned", len(res.Items), "reported_live", reportedLive, "verified_live", len(live), "uploads", len(uploads))
	return append(live, uploads...), nil
}

// An awake hosted instance can discover games even if the external scheduler
// is late. Use the same gate, caches, retry windows and daily limit as the API.
func (p *provider) discoverGames(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		p.refreshGames(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *provider) refreshGames(ctx context.Context) {
	for _, topic := range []string{"poker", "casino"} {
		for _, cc := range []bool{false, true} {
			if ctx.Err() != nil {
				return
			}
			slot, ttl := topic, time.Hour
			if cc {
				slot, ttl = creativeCommon+"/"+topic, candidateDiscoveryTTL
			}
			if err := p.acquireYouTube(ctx); err != nil {
				return
			}
			due := time.Since(p.discoveries[slot].at) >= ttl
			<-p.gate
			if !due {
				continue
			}
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			var err error
			if cc {
				_, err = p.candidates(attempt, topic, true)
			} else {
				_, err = p.collect(attempt, topic, false, true)
			}
			cancel()
			if err != nil {
				slog.Warn("game discovery unavailable", "slot", slot, "error", failureLabel(err))
			}
		}
	}
}
