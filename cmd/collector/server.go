package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"time"
	_ "time/tzdata"
)

type provider struct {
	retryTopic           map[string]time.Time
	name, id, secret     string
	client               *http.Client
	gate                 chan struct{}
	status               atomic.Pointer[sourceStatus]
	cache                map[string]feed
	expiry, blockedUntil time.Time
	token                string
	failures             int
	pacific              *time.Location
	used                 int
	day                  string
	discoveries          map[string]discovery
	radio                radioCache
}

func newProvider(name, id, secret string, c *http.Client) *provider {
	loc, _ := time.LoadLocation("America/Los_Angeles")
	p := &provider{name: name, id: id, secret: secret, client: c, gate: make(chan struct{}, 1), cache: make(map[string]feed), retryTopic: make(map[string]time.Time), discoveries: make(map[string]discovery), pacific: loc}
	p.publish(initialStatus(name, id, secret))
	return p
}

var errMissingKeys = errors.New("not_configured")

// One in-flight refresh per provider. Waiting callers reuse its result.
// Only fixed topic/mode combinations can reach this cache.
func (p *provider) snapshot(ctx context.Context, key string, clips bool) (feed, error) {
	return p.collect(ctx, key, clips, true)
}

func (p *provider) collect(ctx context.Context, key string, clips, allowDiscovery bool) (feed, error) {
	select {
	case p.gate <- struct{}{}:
	case <-ctx.Done():
		return feed{}, ctx.Err()
	}
	defer func() { <-p.gate }()
	t := topics[key]
	ttl := 90 * time.Second
	mode := "streams"
	atom := p.name == "youtube" && p.secret == ""
	switch {
	case atom:
		if channels[key] == "" {
			return feed{}, errMissingKeys
		}
		ttl = 15 * time.Minute
		mode = "atom"
	case p.name == "youtube":
		ttl = 5 * time.Minute
		mode = "search"
	case p.id == "" || p.secret == "":
		return feed{}, errMissingKeys
	case clips:
		ttl = 10 * time.Minute
		mode = "clips"
	}
	slot := mode + "/" + key
	// An hourly search must not be hidden by a more recent verification of old IDs.
	discover := p.name == "youtube" && !atom && time.Since(p.discoveries[key].at) >= time.Hour
	if existing, ok := p.cache[slot]; ok && time.Since(existing.FetchedAt) < ttl && !(allowDiscovery && (discover || existing.DiscoveryPending) && existing.Mode == "search") {
		return existing, nil
	}
	delete(p.cache, slot)
	if time.Now().Before(p.blockedUntil) || time.Now().Before(p.retryTopic[key]) {
		return feed{}, errThrottled
	}
	previous := p.status.Load()
	progress := sourceStatus{State: "fetching", Mode: previous.Mode, Topic: key, LastSuccess: previous.LastSuccess, LastError: previous.LastError}
	p.publish(progress)
	var items []item
	var err error
	var fallback string
	if p.name == "youtube" {
		items, mode, fallback, err = p.youtubeFeed(ctx, key, allowDiscovery)
	} else {
		items, err = p.query(ctx, t, clips)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			p.status.Store(previous)
			return feed{}, ctx.Err()
		}
		p.failures = min(p.failures+1, 7)
		delay := 5 * time.Second << (p.failures - 1)
		var failure httpFailure
		if errors.As(err, &failure) {
			delay = max(delay, failure.retryAfter)
			if failure.status == 401 {
				p.token = ""
			}
			if failure.status == 429 {
				err = errThrottled
			}
		}
		until := time.Now().Add(delay)
		// A single missing or malformed channel must not pause unrelated topics.
		if p.name == "youtube" && !errors.Is(err, errThrottled) && failureLabel(err) != "auth" {
			p.retryTopic[key] = until
		} else {
			p.blockedUntil = until
		}
		progress.State = "backoff"
		progress.LastError = failureLabel(err)
		progress.RetryAt = until.UTC()
		p.publish(progress)
		slog.Warn("refresh failed", "source", p.name, "mode", mode, "topic", key, "error", err, "retry_in", delay.String())
		return feed{}, err
	}
	p.failures = 0
	delete(p.retryTopic, key)
	stamp := time.Now().UTC()
	success := sourceStatus{State: "ok", Mode: previous.Mode, Topic: key, LastSuccess: stamp}
	if fallback != "" {
		success.Mode = "atom"
		success.LastError = fallback
		if fallback == "quota" {
			success.LastError = "rate_limited"
		}
	} else if p.name == "youtube" && p.secret != "" {
		success.Mode = "api"
	}
	p.publish(success)
	if key == "casino" {
		for i := range items {
			items[i].Mature = true
		}
	}
	current := feed{Mode: mode, Source: p.name, Items: items, FetchedAt: stamp, Fallback: fallback, DiscoveryPending: discover && !allowDiscovery}
	p.cacheFeed(slot, current, ttl)
	slog.Info("refresh complete", "source", p.name, "mode", mode, "topic", key, "items", len(items))
	return current, nil
}

func (p *provider) cacheFeed(slot string, current feed, ttl time.Duration) {
	p.cache[slot] = current
	stamp := current.FetchedAt
	// Expire even when a visitor never returns.
	time.AfterFunc(ttl, func() {
		p.gate <- struct{}{}
		if p.cache[slot].FetchedAt == stamp {
			delete(p.cache, slot)
		}
		<-p.gate
	})
}

func allowedOrigin(origin, extra string) bool {
	if origin == "" || origin == "https://troyanoff97.github.io" || origin == extra {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func message(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func handler(providers map[string]*provider, extra string) http.Handler {
	routes := ragRoutes()
	slots := make(chan struct{}, 128)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, sourceStatuses(providers, time.Now()))
	})
	refresh := func(w http.ResponseWriter, r *http.Request, fetch func(context.Context) (any, error)) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			message(w, 503, "busy")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		result, err := fetch(ctx)
		switch {
		case err == nil:
			writeJSON(w, 200, result)
		case errors.Is(err, errMissingKeys):
			message(w, 503, "not_configured")
		case errors.Is(err, errThrottled):
			message(w, 503, "rate_limited")
		case ctx.Err() != nil:
			message(w, 504, "timeout")
		default:
			message(w, 502, "upstream_unavailable")
		}
	}
	mux.HandleFunc("GET /v1/radio/youtube", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			message(w, 400, "invalid_query")
			return
		}
		refresh(w, r, func(ctx context.Context) (any, error) {
			return providers["youtube"].radioLive(ctx)
		})
	})
	mux.HandleFunc("GET /v1/radio/candidates", func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		key := q.Get("topic")
		if err != nil || len(q) != 1 || len(q["topic"]) != 1 || (key != "poker" && key != "casino") {
			message(w, 400, "invalid_query")
			return
		}
		refresh(w, r, func(ctx context.Context) (any, error) {
			return providers["youtube"].candidates(ctx, key, r.Header.Get("X-RiverScope-Sync") != "1")
		})
	})
	mux.HandleFunc("GET /v1/live/{source}", func(w http.ResponseWriter, r *http.Request) {
		p := providers[r.PathValue("source")]
		if p == nil {
			message(w, 404, "unknown_source")
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		key, mode := q.Get("topic"), q.Get("mode")
		_, ok := topics[key]
		if err != nil || !ok || len(q["topic"]) != 1 || len(q["mode"]) > 1 || (mode != "" && (mode != "clips" || p.name != "twitch")) {
			message(w, 400, "invalid_query")
			return
		}
		for k := range q {
			if k != "topic" && k != "mode" {
				message(w, 400, "invalid_query")
				return
			}
		}
		// A background sync verifies channel videos and cached live IDs. Only
		// interactive requests can spend a separate search.list quota entry.
		refresh(w, r, func(ctx context.Context) (any, error) {
			return p.collect(ctx, key, mode == "clips", r.Header.Get("X-RiverScope-Sync") != "1")
		})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Vary", "Origin")
		route := routes[r.URL.EscapedPath()]
		method := http.MethodGet
		if route != nil {
			method = route.method
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			if !allowedOrigin(origin, extra) {
				message(w, 403, "origin_denied")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", method+", OPTIONS")
			if method == http.MethodPost {
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			}
		}
		if route != nil && (r.URL.RawQuery != "" || r.URL.ForceQuery) {
			message(w, 400, "invalid_query")
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(204)
			return
		}
		if r.Method != method {
			w.Header().Set("Allow", method+", OPTIONS")
			message(w, 405, "method_not_allowed")
			return
		}
		if route != nil {
			route.forward(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func upstreamClient() *http.Client {
	return &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func serverProviders(c *http.Client, loopback bool) map[string]*provider {
	providers := map[string]*provider{
		"youtube": newProvider("youtube", "", os.Getenv("YOUTUBE_API_KEY"), c),
		"kick":    newProvider("kick", os.Getenv("KICK_CLIENT_ID"), os.Getenv("KICK_CLIENT_SECRET"), c),
	}
	if loopback && os.Getenv("RIVERSCOPE_ENABLE_TWITCH") == "1" {
		providers["twitch"] = newProvider("twitch", os.Getenv("TWITCH_CLIENT_ID"), os.Getenv("TWITCH_CLIENT_SECRET"), c)
	}
	return providers
}

func serve(ctx context.Context) error {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("invalid PORT")
	}
	addr := ":" + port
	loopback := os.Getenv("RIVERSCOPE_LOOPBACK") == "1"
	if loopback {
		addr = "127.0.0.1:" + port
	}
	providers := serverProviders(upstreamClient(), loopback)
	if p := providers["youtube"]; os.Getenv("RIVERSCOPE_RAG") == "1" && p.secret != "" {
		go p.discoverGames(ctx)
	}
	server := &http.Server{Addr: addr, Handler: handler(providers, os.Getenv("ALLOWED_ORIGIN")), ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	slog.Info("listening", "port", port)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		return server.Shutdown(stop)
	}
}
