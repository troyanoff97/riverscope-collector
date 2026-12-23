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

// IDs from https://bemidjiwx.org/youtube-livestreams.php in receiver preference
// order. Check them together via videos.list, never discovery or a user URL.
func (p *provider) radioLive(ctx context.Context) (radioFeed, error) {
	if p == nil || p.secret == "" {
		return radioFeed{}, errMissingKeys
	}
	select {
	case p.gate <- struct{}{}:
	case <-ctx.Done():
		return radioFeed{}, ctx.Err()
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
	rows, err := p.youtubeVideos(ctx, nil, ids, "radio")
	now := time.Now().UTC()
	if err != nil {
		delay := time.Minute
		var failure httpFailure
		if errors.As(err, &failure) {
			delay = max(delay, failure.retryAfter)
			if failure.status == 429 {
				err = errThrottled
			}
		}
		p.radio = radioCache{err: err, until: now.Add(delay)}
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
