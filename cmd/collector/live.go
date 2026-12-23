package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type item struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Channel     string `json:"channel"`
	Thumbnail   string `json:"thumbnail"`
	Live        bool   `json:"live"`
	Mature      bool   `json:"mature,omitempty"`
	Language    string `json:"language,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	Description string `json:"description,omitempty"`
}

type feed struct {
	Mode      string    `json:"mode"`
	Source    string    `json:"source"`
	Items     []item    `json:"items"`
	FetchedAt time.Time `json:"fetched_at"`
}

type topic struct{ twitch, kick, youtube string }

var topics = map[string]topic{
	"poker":  {"Poker", "Poker", "poker tournament highlights"},
	"cs2":    {"Counter-Strike", "Counter-Strike 2", "Counter Strike 2 esports"},
	"casino": {"Slots", "Slots & Casino", "casino history documentary"},
}

var (
	errSchema    = errors.New("unexpected upstream payload")
	errThrottled = errors.New("rate limited")
	validID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,180}$`)
	languageTag  = regexp.MustCompile(`^[a-zA-Z]{2,8}(-[a-zA-Z0-9]{1,8})*$`)
)

type httpFailure struct {
	status     int
	retryAfter time.Duration
}

func (e httpFailure) Error() string { return fmt.Sprintf("upstream HTTP %d", e.status) }

// Never log an upstream URL, body or transport error. They can echo credentials.
func getJSON(ctx context.Context, c *http.Client, endpoint string, form url.Values, headers http.Header, dst any) error {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("invalid endpoint")
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.Do(req)
	if err != nil {
		return errors.New("upstream unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return httpFailure{resp.StatusCode, retryDelay(resp.Header)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil || len(data) == 2<<20 || json.Unmarshal(data, dst) != nil {
		return errSchema
	}
	return nil
}

func (p *provider) auth(ctx context.Context) (http.Header, error) {
	endpoint := "https://id.kick.com/oauth/token"
	if p.name == "twitch" {
		endpoint = "https://id.twitch.tv/oauth2/token"
	}
	if p.token == "" || time.Until(p.expiry) < time.Minute {
		var t struct {
			Token    string `json:"access_token"`
			Lifetime int    `json:"expires_in"`
		}
		err := getJSON(ctx, p.client, endpoint, url.Values{"client_id": {p.id}, "client_secret": {p.secret}, "grant_type": {"client_credentials"}}, nil, &t)
		if err != nil {
			return nil, err
		}
		if t.Token == "" || t.Lifetime <= 0 {
			return nil, errSchema
		}
		p.token = t.Token
		p.expiry = time.Now().Add(time.Duration(t.Lifetime) * time.Second)
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+p.token)
	if p.name == "twitch" {
		h.Set("Client-Id", p.id)
	}
	return h, nil
}

func imageURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	switch u.Hostname() {
	case "clips-media-assets.twitch.tv", "clips-media-assets2.twitch.tv":
		return raw
	}
	for _, domain := range []string{"ytimg.com", "jtvnw.net", "kick.com", "kickcdn.com"} {
		if u.Hostname() == domain || strings.HasSuffix(u.Hostname(), "."+domain) {
			return raw
		}
	}
	return ""
}

func utcTimestamp(raw string) string {
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func descriptionExcerpt(raw string) string {
	var text strings.Builder
	n := 0
	for _, r := range raw {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			continue
		}
		text.WriteRune(r)
		n++
		if n == 2000 {
			break
		}
	}
	return text.String()
}

func (p *provider) query(ctx context.Context, t topic, clips bool) ([]item, error) {
	if p.name == "youtube" {
		return p.youtube(ctx, t.youtube)
	}
	h, err := p.auth(ctx)
	if err != nil {
		return nil, err
	}
	category, base := t.twitch, "https://api.twitch.tv/helix/games"
	if p.name == "kick" {
		category, base = t.kick, "https://api.kick.com/public/v2/categories"
	}
	var categories struct {
		Data []struct {
			ID   json.Number
			Name string
		}
	}
	if err := getJSON(ctx, p.client, base+"?name="+url.QueryEscape(category), nil, h, &categories); err != nil {
		return nil, err
	}
	var id string
	for _, row := range categories.Data {
		if value, err := row.ID.Int64(); err == nil && value > 0 && strings.EqualFold(row.Name, category) {
			id = row.ID.String()
			break
		}
	}
	if id == "" {
		return nil, errSchema
	}
	// A bounded view. Dynamic pages may overlap as viewer counts change.
	items := make([]item, 0, 24)
	seen := make(map[string]bool)
	var cursor string
	var clipEnd time.Time
	if clips {
		// Keep the same time window for every cursor in this refresh.
		clipEnd = time.Now().UTC()
	}
	for page := 0; page < 2; page++ {
		var batch []item
		var next string
		if p.name == "kick" {
			batch, next, err = p.kickPage(ctx, h, id, cursor)
		} else {
			batch, next, err = p.twitchPage(ctx, h, id, cursor, clipEnd)
		}
		if err != nil {
			return nil, err
		}
		for _, v := range batch {
			if !seen[v.URL] {
				items = append(items, v)
				seen[v.URL] = true
			}
			if len(items) >= 24 {
				return items, nil
			}
		}
		if next == "" || next == cursor {
			break
		}
		cursor = next
	}
	return items, nil
}

func (p *provider) twitchPage(ctx context.Context, h http.Header, id, cursor string, clipEnd time.Time) ([]item, string, error) {
	q := url.Values{"game_id": {id}, "first": {"12"}}
	path := "streams"
	clips := !clipEnd.IsZero()
	if clips {
		path = "clips"
		q.Set("started_at", clipEnd.Add(-24*time.Hour).Format(time.RFC3339))
		q.Set("ended_at", clipEnd.Format(time.RFC3339))
	}
	if cursor != "" {
		q.Set("after", cursor)
	}
	var res struct {
		Data []struct {
			ID          string
			Login       string `json:"user_login"`
			Name        string `json:"user_name"`
			Broadcaster string `json:"broadcaster_name"`
			Title       string
			Image       string `json:"thumbnail_url"`
			Mature      bool   `json:"is_mature"`
		}
		Pagination struct{ Cursor string }
	}
	if err := getJSON(ctx, p.client, "https://api.twitch.tv/helix/"+path+"?"+q.Encode(), nil, h, &res); err != nil {
		return nil, "", err
	}
	if res.Data == nil {
		return nil, "", errSchema
	}
	out := make([]item, 0, len(res.Data))
	for _, r := range res.Data {
		base, slug, channel := "https://www.twitch.tv/", r.Login, r.Name
		if clips {
			base, slug, channel = "https://clips.twitch.tv/", r.ID, r.Broadcaster
		}
		if !validID.MatchString(slug) || channel == "" {
			return nil, "", errSchema
		}
		img := strings.ReplaceAll(strings.ReplaceAll(r.Image, "{width}", "640"), "{height}", "360")
		out = append(out, item{
			Title: r.Title, URL: base + slug, Channel: channel,
			Thumbnail: imageURL(img), Live: !clips, Mature: r.Mature,
		})
	}
	return out, res.Pagination.Cursor, nil
}

func (p *provider) kickPage(ctx context.Context, h http.Header, id, cursor string) ([]item, string, error) {
	q := url.Values{"category_id": {id}, "limit": {"12"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	var res struct {
		Data []struct {
			Title, Thumbnail string
			Channel          struct{ Slug string }
			User             struct{ Username string } `json:"broadcaster_user"`
			Mature           bool                      `json:"has_mature_content"`
			Language         string                    `json:"language_code"`
			StartedAt        string                    `json:"started_at"`
		}
		Pagination struct {
			Next string `json:"next_cursor"`
		}
	}
	if err := getJSON(ctx, p.client, "https://api.kick.com/public/v2/livestreams?"+q.Encode(), nil, h, &res); err != nil {
		return nil, "", err
	}
	if res.Data == nil {
		return nil, "", errSchema
	}
	out := make([]item, 0, len(res.Data))
	for _, r := range res.Data {
		if !validID.MatchString(r.Channel.Slug) || r.User.Username == "" {
			return nil, "", errSchema
		}
		if len(r.Language) > 63 || !languageTag.MatchString(r.Language) {
			r.Language = ""
		}
		out = append(out, item{
			Title: r.Title, URL: "https://kick.com/" + r.Channel.Slug, Channel: r.User.Username,
			Thumbnail: imageURL(r.Thumbnail), Live: true, Mature: r.Mature,
			Language: r.Language, StartedAt: utcTimestamp(r.StartedAt),
		})
	}
	return out, res.Pagination.Next, nil
}

func (p *provider) youtube(ctx context.Context, term string) ([]item, error) {
	now := time.Now().In(p.pacific)
	date := now.Format(time.DateOnly)
	if date != p.day {
		p.day = date
		p.used = 0
	}
	if p.used >= 90 {
		return nil, errThrottled
	}
	p.used++
	q := url.Values{"part": {"snippet"}, "type": {"video"}, "q": {term}, "maxResults": {"24"}, "safeSearch": {"strict"}}
	h := http.Header{}
	h.Set("X-Goog-Api-Key", p.secret)
	var res struct {
		Items []struct {
			ID      struct{ VideoID string }
			Snippet struct {
				Title, ChannelTitle, LiveBroadcastContent string
				Description, PublishedAt                  string
				Thumbnails                                struct{ Medium struct{ URL string } }
			}
		}
	}
	if err := getJSON(ctx, p.client, "https://www.googleapis.com/youtube/v3/search?"+q.Encode(), nil, h, &res); err != nil {
		return nil, err
	}
	if res.Items == nil {
		return nil, errSchema
	}
	out := make([]item, 0, len(res.Items))
	for _, r := range res.Items {
		if !validID.MatchString(r.ID.VideoID) || r.Snippet.ChannelTitle == "" {
			return nil, errSchema
		}
		s := r.Snippet
		out = append(out, item{
			Title: s.Title, URL: "https://www.youtube.com/watch?v=" + r.ID.VideoID, Channel: s.ChannelTitle,
			Thumbnail: imageURL(s.Thumbnails.Medium.URL), Live: s.LiveBroadcastContent == "live",
			Description: descriptionExcerpt(s.Description), PublishedAt: utcTimestamp(s.PublishedAt),
		})
	}
	return out, nil
}

// RSS fallback uses only fixed, independently verified channel IDs.
var channels = map[string]string{
	"poker": "UCGWkDcYbDKP9r--ym28YwAQ",
	"cs2":   "UCPq2ETz4aAGo2Z-8JisDPIA",
}

func (p *provider) channelFeed(ctx context.Context, id string) ([]item, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.youtube.com/feeds/videos.xml?channel_id="+id, nil)
	if err != nil {
		return nil, errSchema
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, errors.New("feed unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, httpFailure{resp.StatusCode, retryDelay(resp.Header)}
	}
	var doc struct {
		XMLName xml.Name `xml:"feed"`
		Entries []struct {
			ID          string `xml:"videoId"`
			Channel     string `xml:"channelId"`
			Name        string `xml:"author>name"`
			Title       string `xml:"title"`
			Published   string `xml:"published"`
			Description string `xml:"group>description"`
			Thumbnail   struct {
				URL string `xml:"url,attr"`
			} `xml:"group>thumbnail"`
		} `xml:"entry"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil || len(data) == 2<<20 || xml.Unmarshal(data, &doc) != nil {
		return nil, errSchema
	}
	out := make([]item, 0, len(doc.Entries))
	for _, r := range doc.Entries {
		if r.Channel != id || !validID.MatchString(r.ID) || r.Name == "" || r.Title == "" {
			return nil, errSchema
		}
		out = append(out, item{
			Title: r.Title, URL: "https://www.youtube.com/watch?v=" + r.ID, Channel: r.Name,
			Thumbnail:   imageURL(r.Thumbnail.URL),
			Description: descriptionExcerpt(r.Description), PublishedAt: utcTimestamp(r.Published),
		})
	}
	return out, nil
}
