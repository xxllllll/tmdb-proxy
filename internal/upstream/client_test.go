package upstream

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxllllll/tmdb-proxy/internal/metrics"
)

func TestBreakerTransitions(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	b := NewBreakerWithClock(2, 10*time.Second, func() time.Time { return now })

	if !b.Allow() || b.State() != BreakerClosed {
		t.Fatal("expected initial closed state")
	}
	if opened := b.RecordFailure(); opened {
		t.Fatal("should not open on first failure")
	}
	if opened := b.RecordFailure(); !opened || b.State() != BreakerOpen {
		t.Fatal("expected breaker to open on threshold")
	}
	if b.Allow() {
		t.Fatal("expected open breaker to reject")
	}

	// Advance past reset timeout -> half-open admits exactly one probe.
	now = now.Add(11 * time.Second)
	if !b.Allow() {
		t.Fatal("expected half-open to admit first probe")
	}
	if b.Allow() {
		t.Fatal("expected half-open to reject concurrent second probe")
	}

	// Probe failure immediately re-opens.
	if opened := b.RecordFailure(); !opened || b.State() != BreakerOpen {
		t.Fatal("expected failed probe to re-open breaker")
	}

	// Advance again and succeed -> closed.
	now = now.Add(11 * time.Second)
	if !b.Allow() {
		t.Fatal("expected probe after second reset")
	}
	b.RecordSuccess()
	if b.State() != BreakerClosed || !b.Allow() {
		t.Fatal("expected closed breaker after probe success")
	}
}

func TestClientRetryAndBreaker(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		switch r.URL.Path {
		case "/retry-502":
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/retry-429":
			if n == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/post-no-retry":
			w.WriteHeader(http.StatusBadGateway)
		case "/always-500":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	cli := NewClient(Options{
		Provider:       "test",
		Origin:         u,
		ConnectTimeout: 2 * time.Second,
		HeaderTimeout:  2 * time.Second,
		RequestTimeout: 5 * time.Second,
		MaxRetries:     1,
		RetryDelay:     5 * time.Millisecond,
		Breaker:        NewBreaker(2, time.Minute),
		Metrics:        metrics.New(),
	})

	// 502 retry succeeds on 2nd attempt.
	res, err := cli.Do(context.Background(), Request{
		Method:     http.MethodGet,
		Path:       "/retry-502",
		Idempotent: true,
	})
	if err != nil || res.Response.StatusCode != 200 || res.Attempts != 2 {
		t.Fatalf("expected 502 retry success on attempt 2, got res=%+v err=%v", res, err)
	}
	_ = res.Response.Body.Close()

	// 429 retry succeeds.
	hits.Store(0)
	res, err = cli.Do(context.Background(), Request{
		Method:     http.MethodGet,
		Path:       "/retry-429",
		Idempotent: true,
	})
	if err != nil || res.Response.StatusCode != 200 || res.Attempts != 2 {
		t.Fatalf("expected 429 retry success, got res=%+v err=%v", res, err)
	}
	_ = res.Response.Body.Close()

	// Non-idempotent POST must not retry.
	hits.Store(0)
	res, err = cli.Do(context.Background(), Request{
		Method:     http.MethodPost,
		Path:       "/post-no-retry",
		Body:       bytes.NewReader([]byte(`{"apikey":"x"}`)),
		Idempotent: false,
	})
	if err != nil || res.Response.StatusCode != 502 || hits.Load() != 1 {
		t.Fatalf("expected POST single attempt, hits=%d err=%v", hits.Load(), err)
	}
	_ = res.Response.Body.Close()

	// Second failure opens breaker, third call rejected immediately.
	res, err = cli.Do(context.Background(), Request{
		Method:     http.MethodGet,
		Path:       "/always-500",
		Idempotent: true,
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	_ = res.Response.Body.Close()

	_, err = cli.Do(context.Background(), Request{
		Method:     http.MethodGet,
		Path:       "/always-500",
		Idempotent: true,
	})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
}
