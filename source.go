package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// snapshot is one upstream reading and when it was fetched.
type snapshot[T any] struct {
	Data      T
	FetchedAt time.Time
	Stale     bool
}

// source caches one upstream API. Concurrent misses share a single refresh,
// and a failed refresh may fall back to the last good reading.
type source[T any] struct {
	name     string // metric label
	ttl      time.Duration
	key      func(now time.Time) string
	fetch    func(ctx context.Context, now time.Time) (T, error)
	fallback func(fetchedAt, now time.Time) bool // nil: never serve stale data

	mu         sync.Mutex // held while refreshing
	current    snapshot[T]
	currentKey string
	expires    time.Time
	latest     *snapshot[T]
}

func newSource[T any](name, ttlEnv string, ttl time.Duration, key func(time.Time) string, fetch func(context.Context, time.Time) (T, error), fallback func(fetchedAt, now time.Time) bool) *source[T] {
	return &source[T]{name: name, ttl: parseEnvDurationSeconds(ttlEnv, ttl), key: key, fetch: fetch, fallback: fallback}
}

func (s *source[T]) get(ctx context.Context, now time.Time) (snapshot[T], error) {
	waited := !s.mu.TryLock()
	if waited {
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	key := s.key(now)
	if s.latest != nil && s.currentKey == key && !time.Now().After(s.expires) {
		result := "hit"
		if waited {
			result = "hit_after_wait"
		}
		cacheRequestsTotal.WithLabelValues(s.name, result).Inc()
		return s.current, nil
	}

	data, err := s.fetch(ctx, now)
	if err != nil {
		apiRequestErrors.WithLabelValues(s.name).Inc()
		if s.latest != nil && s.fallback != nil && s.fallback(s.latest.FetchedAt, now) {
			logMessage("WARN", "Using cached %s data after refresh failure: %v", s.name, err)
			cacheRequestsTotal.WithLabelValues(s.name, "stale").Inc()
			last := *s.latest
			last.Stale = true
			return last, nil
		}
		return snapshot[T]{}, err
	}
	cacheRequestsTotal.WithLabelValues(s.name, "miss").Inc()
	s.current = snapshot[T]{Data: data, FetchedAt: now}
	s.currentKey, s.expires, s.latest = key, time.Now().Add(s.ttl), &s.current
	return s.current, nil
}

func easternDate(now time.Time) string { return now.In(easternLocation()).Format("2006-01-02") }

func constantKey(time.Time) string { return "" }

// getJSON decodes one upstream response into out. what names the data in
// errors ("weather"), api labels the request metrics. retry reports whether
// the failure is worth another attempt.
func getJSON(ctx context.Context, client *http.Client, api, what, rawURL string, out any) (retry bool, err error) {
	apiRequestsTotal.WithLabelValues(api).Inc()
	started := time.Now()
	defer func() { apiRequestDuration.WithLabelValues(api).Observe(time.Since(started).Seconds()) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, &APIError{URL: rawURL, Operation: "build " + what + " request", Err: err}
	}
	req.Header.Set("User-Agent", "kindle-weather/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return true, &APIError{URL: rawURL, Operation: "GET " + what + " data", Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= http.StatusInternalServerError
		return retry, &APIError{URL: rawURL, Operation: "GET " + what + " data", Err: fmt.Errorf("status code %d", resp.StatusCode)}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAPIResponseBytes)).Decode(out); err != nil {
		return true, &APIError{URL: rawURL, Operation: "decode " + what + " data", Err: err}
	}
	return false, nil
}
