package cache

import (
	"net/http"
	"time"
)

// State represents the freshness of a cache lookup.
type State uint8

const (
	StateMiss State = iota
	StateFresh
	StateStale
)

// Meta stores minimal response metadata persisted alongside raw response bytes.
type Meta struct {
	Key             string `json:"key"`
	Status          int    `json:"status"`
	ContentType     string `json:"content_type,omitempty"`
	ContentEncoding string `json:"content_encoding,omitempty"`
	ETag            string `json:"etag,omitempty"`
	LastModified    string `json:"last_modified,omitempty"`
	StoredAt        int64  `json:"stored_at"`
	ExpiresAt       int64  `json:"expires_at"`
	StaleUntil      int64  `json:"stale_until"`
}

// StateAt evaluates whether the entry is fresh, stale, or dead at the given time.
func (m Meta) StateAt(now time.Time) State {
	unix := now.Unix()
	if unix < m.ExpiresAt {
		return StateFresh
	}
	if m.StaleUntil > m.ExpiresAt && unix < m.StaleUntil {
		return StateStale
	}
	return StateMiss
}

func (m Meta) IsNegative() bool {
	return m.Status == http.StatusNotFound
}

func (m Meta) AgeSeconds(now time.Time) int64 {
	age := now.Unix() - m.StoredAt
	if age < 0 {
		return 0
	}
	return age
}

func (m Meta) RemainingSeconds(now time.Time) int64 {
	rem := m.ExpiresAt - now.Unix()
	if rem < 0 {
		return 0
	}
	return rem
}

// Entry holds an immutable in-memory cache value. Callers must not mutate Body.
type Entry struct {
	Meta Meta
	Body []byte
}

func (e *Entry) SizeBytes() int64 {
	return int64(len(e.Body) + len(e.Meta.Key) + 128)
}
