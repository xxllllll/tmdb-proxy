package upstream

import (
	"sync"
	"time"
)

const (
	BreakerClosed   = 0
	BreakerHalfOpen = 1
	BreakerOpen     = 2
)

// Breaker is a minimal three-state circuit breaker that permits a single probe
// request after resetTimeout elapses.
type Breaker struct {
	mu            sync.Mutex
	threshold     int
	resetTimeout  time.Duration
	now           func() time.Time
	state         int
	failures      int
	openedAt      time.Time
	probeInFlight bool
}

func NewBreaker(threshold int, resetTimeout time.Duration) *Breaker {
	return NewBreakerWithClock(threshold, resetTimeout, time.Now)
}

func NewBreakerWithClock(threshold int, resetTimeout time.Duration, now func() time.Time) *Breaker {
	if threshold < 1 {
		threshold = 5
	}
	if resetTimeout <= 0 {
		resetTimeout = 30 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	return &Breaker{
		threshold:    threshold,
		resetTimeout: resetTimeout,
		now:          now,
		state:        BreakerClosed,
	}
}

// Allow reports whether a request may proceed to the upstream.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case BreakerClosed:
		return true
	case BreakerOpen:
		if b.now().Sub(b.openedAt) >= b.resetTimeout {
			b.state = BreakerHalfOpen
			b.probeInFlight = true
			return true
		}
		return false
	case BreakerHalfOpen:
		if b.probeInFlight {
			return false
		}
		b.probeInFlight = true
		return true
	default:
		return true
	}
}

func (b *Breaker) RecordSuccess() {
	b.mu.Lock()
	b.state = BreakerClosed
	b.failures = 0
	b.probeInFlight = false
	b.mu.Unlock()
}

// RecordFailure records an upstream failure and returns true if this call opened the circuit.
func (b *Breaker) RecordFailure() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == BreakerHalfOpen {
		b.state = BreakerOpen
		b.openedAt = b.now()
		b.failures = 1
		b.probeInFlight = false
		return true
	}

	b.failures++
	if b.failures >= b.threshold {
		wasOpen := b.state == BreakerOpen
		b.state = BreakerOpen
		b.openedAt = b.now()
		return !wasOpen
	}
	return false
}

func (b *Breaker) State() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == BreakerOpen && b.now().Sub(b.openedAt) >= b.resetTimeout {
		return BreakerHalfOpen
	}
	return b.state
}
