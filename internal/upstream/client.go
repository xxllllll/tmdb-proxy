package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/xxllllll/tmdb-proxy/internal/metrics"
)

// ErrCircuitOpen is returned when the provider circuit breaker rejects a request.
var ErrCircuitOpen = errors.New("upstream circuit breaker open")

// Request describes an outbound request to an upstream provider.
type Request struct {
	Method     string
	Path       string
	RawQuery   string
	Header     http.Header
	Body       io.Reader
	Idempotent bool
}

// Result wraps the upstream HTTP response and retry metadata.
type Result struct {
	Response    *http.Response
	Attempts    int
	RetryReason string
}

// Options configures an upstream Client.
type Options struct {
	Provider        string
	Origin          *url.URL
	ConnectTimeout  time.Duration
	HeaderTimeout   time.Duration
	RequestTimeout  time.Duration
	MaxRetries      int
	RetryDelay      time.Duration
	RPS             float64
	Burst           int
	Breaker         *Breaker
	Metrics         *metrics.Registry
	Transport       http.RoundTripper // optional override for tests
}

// Client manages HTTP/2 pooling, rate limiting, retries, and circuit breaking for one provider.
type Client struct {
	provider   string
	origin     *url.URL
	httpClient *http.Client
	maxRetries int
	retryDelay time.Duration
	limiter    *rate.Limiter
	breaker    *Breaker
	metrics    *metrics.Registry
}

func NewClient(opts Options) *Client {
	rt := opts.Transport
	if rt == nil {
		dialer := &net.Dialer{
			Timeout:   opts.ConnectTimeout,
			KeepAlive: 30 * time.Second,
		}
		rt = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   opts.ConnectTimeout,
			ResponseHeaderTimeout: opts.HeaderTimeout,
			ExpectContinueTimeout: time.Second,
			// Preserve upstream Content-Encoding so the cache can store compressed bytes as-is.
			DisableCompression: true,
		}
	}

	var limiter *rate.Limiter
	if opts.RPS > 0 {
		burst := opts.Burst
		if burst < 1 {
			burst = 1
		}
		limiter = rate.NewLimiter(rate.Limit(opts.RPS), burst)
	}

	return &Client{
		provider: opts.Provider,
		origin:   opts.Origin,
		httpClient: &http.Client{
			Transport: rt,
			Timeout:   opts.RequestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("stopped after 5 redirects")
				}
				return nil
			},
		},
		maxRetries: opts.MaxRetries,
		retryDelay: opts.RetryDelay,
		limiter:    limiter,
		breaker:    opts.Breaker,
		metrics:    opts.Metrics,
	}
}

func (c *Client) Provider() string { return c.provider }
func (c *Client) Origin() *url.URL { return c.origin }

func (c *Client) BreakerState() int {
	if c.breaker == nil {
		return BreakerClosed
	}
	return c.breaker.State()
}

// Do sends a request with rate limiting, retries (for idempotent requests), and circuit breaking.
func (c *Client) Do(ctx context.Context, spec Request) (*Result, error) {
	maxAttempts := 1
	if spec.Idempotent && spec.Body == nil && c.maxRetries > 0 {
		maxAttempts = 1 + c.maxRetries
	}

	targetURL := c.buildURL(spec.Path, spec.RawQuery)
	var retryReason string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if c.breaker != nil && !c.breaker.Allow() {
			c.metrics.IncCircuitRejected(c.provider)
			return nil, ErrCircuitOpen
		}
		if c.limiter != nil {
			if err := c.limiter.Wait(ctx); err != nil {
				return nil, err
			}
		}

		c.metrics.IncUpstreamRequest(c.provider)

		req, err := http.NewRequestWithContext(ctx, spec.Method, targetURL, spec.Body)
		if err != nil {
			return nil, err
		}
		if spec.Header != nil {
			req.Header = spec.Header.Clone()
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// Do not punish the breaker or retry when the caller canceled the context.
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, err
			}
			c.metrics.IncUpstreamError(c.provider)
			c.recordFailure()

			if attempt < maxAttempts {
				retryReason = "network_error"
				c.metrics.IncUpstreamRetry(c.provider)
				if waitErr := sleepCtx(ctx, c.backoffDelay(attempt)); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			return nil, err
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			c.metrics.IncUpstream429(c.provider)
			if attempt < maxAttempts {
				delay := parseRetryAfter(resp.Header.Get("Retry-After"), c.backoffDelay(attempt))
				drainAndClose(resp.Body)
				retryReason = "http_429"
				c.metrics.IncUpstreamRetry(c.provider)
				if waitErr := sleepCtx(ctx, delay); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			c.recordFailure()
			return &Result{Response: resp, Attempts: attempt, RetryReason: retryReason}, nil
		}

		if resp.StatusCode >= 500 {
			c.metrics.IncUpstream5xx(c.provider)
			if attempt < maxAttempts {
				retryReason = fmt.Sprintf("http_%d", resp.StatusCode)
				drainAndClose(resp.Body)
				c.metrics.IncUpstreamRetry(c.provider)
				if waitErr := sleepCtx(ctx, c.backoffDelay(attempt)); waitErr != nil {
					return nil, waitErr
				}
				continue
			}
			c.recordFailure()
			return &Result{Response: resp, Attempts: attempt, RetryReason: retryReason}, nil
		}

		if c.breaker != nil {
			c.breaker.RecordSuccess()
		}
		return &Result{Response: resp, Attempts: attempt, RetryReason: retryReason}, nil
	}

	return nil, errors.New("unreachable upstream retry loop")
}

// Probe performs a lightweight connectivity check without polluting business request metrics.
func (c *Client) Probe(ctx context.Context, path string) (int, time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.buildURL(path, ""), nil)
	if err != nil {
		return 0, time.Since(start), err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "media-proxy/2.0")

	resp, err := c.httpClient.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return 0, elapsed, err
	}
	drainAndClose(resp.Body)
	return resp.StatusCode, elapsed, nil
}

func (c *Client) recordFailure() {
	if c.breaker != nil && c.breaker.RecordFailure() {
		c.metrics.IncCircuitOpen(c.provider)
	}
}

func (c *Client) buildURL(path, rawQuery string) string {
	u := *c.origin
	u.Path = path
	u.RawQuery = rawQuery
	return u.String()
}

func (c *Client) backoffDelay(attempt int) time.Duration {
	if c.retryDelay <= 0 {
		return 0
	}
	return c.retryDelay * time.Duration(attempt)
}

func parseRetryAfter(val string, fallback time.Duration) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return fallback
	}
	const maxWait = 10 * time.Second
	if secs, err := strconv.Atoi(val); err == nil && secs >= 0 {
		d := time.Duration(secs) * time.Second
		if d > maxWait {
			return maxWait
		}
		return d
	}
	if t, err := http.ParseTime(val); err == nil {
		d := time.Until(t)
		if d < 0 {
			return 0
		}
		if d > maxWait {
			return maxWait
		}
		return d
	}
	return fallback
}

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64*1024))
	_ = rc.Close()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
