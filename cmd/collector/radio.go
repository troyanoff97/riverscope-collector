package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

type radioItem struct {
	Station   string `json:"station"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	StartedAt string `json:"started_at"`
}

type radioFeed struct {
	CheckedAt time.Time   `json:"checked_at"`
	Items     []radioItem `json:"items"`
}

type radioCache struct {
	feed  radioFeed
	until time.Time
	err   error
}

var stationID = regexp.MustCompile(`\b(WWG98|WWF83|WXM99)\b`)

func (p *provider) acquireYouTube(ctx context.Context) error {
	if p == nil || p.secret == "" {
		return errMissingKeys
	}
	select {
	case p.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func youtubeBackoff(err error, delay time.Duration) (time.Time, error) {
	var failure httpFailure
	if errors.As(err, &failure) {
		delay = max(delay, failure.retryAfter)
		if failure.status == 429 {
			err = errThrottled
		}
	}
	return time.Now().Add(delay), err
}

// IDs from https://bemidjiwx.org/youtube-livestreams.php in receiver preference
// order. Check them together via videos.list, never discovery or a user URL.
func (p *provider) radioLive(ctx context.Context) (radioFeed, error) {
	if err := p.acquireYouTube(ctx); err != nil {
		return radioFeed{}, err
	}
	defer func() { <-p.gate }()
	if time.Now().Before(p.radio.until) {
		return p.radio.feed, p.radio.err
	}
	if time.Now().Before(p.blockedUntil) {
		return radioFeed{}, errThrottled
	}
	ids := []string{"nHUvw9ZzZx0", "QCfmGBiFB90", "hxPec97ob9U"}
	stations := map[string]string{ids[0]: "WWG98", ids[1]: "WWF83", ids[2]: "WXM99"}
	rows, err := p.youtubeVideos(ctx, nil, ids, "radio", "")
	now := time.Now().UTC()
	if err != nil {
		until, err := youtubeBackoff(err, time.Minute)
		p.radio = radioCache{err: err, until: until}
		return radioFeed{}, err
	}
	result := radioFeed{CheckedAt: now, Items: []radioItem{}}
	for _, v := range rows {
		station := stations[strings.TrimPrefix(v.URL, youtubeWatch)]
		if !v.Live || v.Mature || v.Channel != "Bemidji WX" || station == "" || stationID.FindString(v.Title) != station {
			continue
		}
		result.Items = append(result.Items, radioItem{station, v.URL, v.Title, v.StartedAt})
	}
	p.radio = radioCache{feed: result, until: now.Add(3 * time.Minute)}
	return result, nil
}

// CC discovery supplies candidates for permission checks, never a grant to use audio.
func (p *provider) candidates(ctx context.Context, key string, allowDiscovery bool) (feed, error) {
	if err := p.acquireYouTube(ctx); err != nil {
		return feed{}, err
	}
	defer func() { <-p.gate }()
	const ttl = 5 * time.Minute
	slot := creativeCommon + "/" + key
	if cached, ok := p.cache[slot]; ok && time.Since(cached.FetchedAt) < ttl && time.Since(p.discoveries[slot].at) < candidateDiscoveryTTL {
		return cached, nil
	}
	delete(p.cache, slot)
	if time.Now().Before(p.blockedUntil) || time.Now().Before(p.retryTopic[slot]) {
		return feed{}, errThrottled
	}
	var items []item
	delay := candidateDiscoveryTTL
	ids, err := p.youtubeIDs(ctx, key, creativeCommon, allowDiscovery)
	if !allowDiscovery && ids == nil {
		// A sync must not suppress the next interactive search, even for five minutes.
		return feed{Mode: creativeCommon, Source: p.name, FetchedAt: time.Now().UTC(), Items: []item{}, DiscoveryPending: true}, nil
	}
	if err == nil {
		delay = ttl
		items, err = p.youtubeVideos(ctx, ids, nil, key, creativeCommon)
	}
	if err != nil {
		p.retryTopic[slot], err = youtubeBackoff(err, delay)
		return feed{}, err
	}
	result := feed{Mode: creativeCommon, Source: p.name, FetchedAt: time.Now().UTC(), Items: items}
	p.cacheFeed(slot, result, ttl)
	return result, nil
}
