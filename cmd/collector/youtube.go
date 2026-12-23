package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const youtubeWatch = "https://www.youtube.com/watch?v="

// Only candidates survive for an hour. A video's live status must be rechecked.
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

func (p *provider) youtubeIDs(ctx context.Context, key string, allowDiscovery bool) ([]string, error) {
	if cached, ok := p.discoveries[key]; ok && time.Since(cached.at) < time.Hour {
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
	p.discoveries[key] = discovery{time.Now(), ids}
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

	ids, err := p.youtubeIDs(ctx, key, allowDiscovery)
	if err == nil {
		items, err = p.youtubeVideos(ctx, ids, channel, key == "casino")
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

// One videos.list call covers at most 24 search IDs and 15 channel uploads.
// Keep channel order even when YouTube returns the details out of order.
func (p *provider) youtubeVideos(ctx context.Context, found, channel []string, mature bool) ([]item, error) {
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
			Status         struct{ PrivacyStatus string }
			ContentDetails struct{ ContentRating struct{ YTRating string } }
			Snippet        struct {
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
		v := item{
			URL: youtubeWatch + row.ID, Title: s.Title, Channel: s.ChannelTitle,
			Mature:      mature || row.ContentDetails.ContentRating.YTRating == "ytAgeRestricted",
			Description: descriptionExcerpt(s.Description), Thumbnail: imageURL(s.Thumbnails.Medium.URL),
			PublishedAt: utcTimestamp(s.PublishedAt),
		}
		if len(s.DefaultAudioLanguage) <= 63 && languageTag.MatchString(s.DefaultAudioLanguage) {
			v.Language = s.DefaultAudioLanguage
		}
		switch s.LiveBroadcastContent {
		case "live":
			reportedLive++
			start, err := time.Parse(time.RFC3339, d.ActualStartTime)
			if err != nil || start.IsZero() || start.After(time.Now()) || d.ActualEndTime != "" {
				continue
			}
			v.Live, v.StartedAt = true, start.UTC().Format(time.RFC3339Nano)
		case "none":
			if !slices.Contains(channel, row.ID) || (d.ScheduledStartTime != "" && d.ActualStartTime == "") {
				continue
			}
		default:
			continue
		}
		verified[row.ID] = v
	}
	live, uploads := make([]item, 0, 24), make([]item, 0, 15)
	for _, id := range ids {
		if v, ok := verified[id]; ok {
			if !v.Live {
				uploads = append(uploads, v)
			} else if len(live) < 9 {
				live = append(live, v)
			}
		}
	}
	slog.Info("YouTube verification", "candidates", len(found), "requested", len(ids), "returned", len(res.Items), "reported_live", reportedLive, "verified_live", len(live), "uploads", len(uploads))
	return append(live, uploads...), nil
}
