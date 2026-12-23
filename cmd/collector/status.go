package main

import (
	"errors"
	"time"
)

var sourceNames = [...]string{"twitch", "youtube", "kick"}

type sourceStatus struct {
	State       string    `json:"state"`
	Mode        string    `json:"mode"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	RetryAt     time.Time `json:"retry_at,omitzero"`
	Topic       string    `json:"topic,omitempty"`
}

func initialStatus(name, id, secret string) sourceStatus {
	s := sourceStatus{State: "idle", Mode: "api"}
	if name == "youtube" {
		if secret == "" {
			s.Mode = "atom"
		}
	} else if id == "" || secret == "" {
		s.State = "not_configured"
	}
	return s
}

// The refresh gate serializes writers. Publish a copy so readers never wait on network I/O.
func (p *provider) publish(s sourceStatus) {
	p.status.Store(&s)
}

func sourceStatuses(providers map[string]*provider, now time.Time) map[string]sourceStatus {
	result := make(map[string]sourceStatus, len(sourceNames))
	for _, name := range sourceNames {
		p := providers[name]
		if p == nil {
			result[name] = sourceStatus{State: "not_configured", Mode: "api"}
			continue
		}
		s := *p.status.Load()
		if s.State == "backoff" && !now.Before(s.RetryAt) {
			s.State = "error"
			s.RetryAt = time.Time{}
		}
		result[name] = s
	}
	return result
}

func failureLabel(err error) string {
	var failure httpFailure
	switch {
	case errors.Is(err, errThrottled):
		return "rate_limited"
	case errors.Is(err, errSchema):
		return "schema"
	case errors.As(err, &failure) && (failure.status == 401 || failure.status == 403):
		return "auth"
	default:
		return "upstream"
	}
}
