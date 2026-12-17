package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/xxllllll/tmdb-proxy/internal/cache"
	"github.com/xxllllll/tmdb-proxy/internal/config"
	"github.com/xxllllll/tmdb-proxy/internal/metrics"
	"github.com/xxllllll/tmdb-proxy/internal/router"
	"github.com/xxllllll/tmdb-proxy/internal/upstream"
)

type diskOp struct {
	entry     *cache.Entry
	deleteKey string
}

// Handler is the HTTP entrypoint for the unified TMDB + TVDB media proxy.
type Handler struct {
	cfg     config.Config
	mem     *cache.MemCache
	disk    *cache.DiskCache
	clients map[string]*upstream.Client
	metrics *metrics.Registry
	logger  *slog.Logger
	now     func() time.Time

	apiSF      singleflight.Group
	imgSF      singleflight.Group
	bgInflight sync.Map // cacheKey -> struct{}

	diskOpCh chan diskOp
	bgCtx    context.Context
	bgCancel context.CancelFunc
	revalWG  sync.WaitGroup
	diskWG   sync.WaitGroup
}

type Dependencies struct {
	Config  config.Config
	Mem     *cache.MemCache
	Disk    *cache.DiskCache
	Clients map[string]*upstream.Client
	Metrics *metrics.Registry
	Logger  *slog.Logger
	Now     func() time.Time
}

func NewHandler(deps Dependencies) *Handler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	reg := deps.Metrics
	if reg == nil {
		reg = metrics.New()
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	h := &Handler{
		cfg:      deps.Config,
		mem:      deps.Mem,
		disk:     deps.Disk,
		clients:  deps.Clients,
		metrics:  reg,
		logger:   logger,
		now:      now,
		diskOpCh: make(chan diskOp, 512),
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}

	if h.disk != nil {
		h.diskWG.Add(1)
		go h.diskOpWorker()
	}

	return h
}

// Close cancels background revalidations, waits for them to exit, then drains pending disk operations.
func (h *Handler) Close() {
	h.bgCancel()
	h.revalWG.Wait()
	close(h.diskOpCh)
	h.diskWG.Wait()
}

func (h *Handler) diskOpWorker() {
	defer h.diskWG.Done()
	for op := range h.diskOpCh {
		if op.deleteKey != "" {
			if err := h.disk.Delete(op.deleteKey); err != nil {
				h.logger.Warn("cache.disk.delete_failed", "key", op.deleteKey, "error", err)
			}
			continue
		}
		if op.entry != nil {
			if err := h.disk.PutBytes(op.entry, h.cfg.CacheMaxEntryBytes); err != nil && !errors.Is(err, cache.ErrEntryTooLarge) {
				h.logger.Warn("cache.disk.write_failed", "key", op.entry.Meta.Key, "error", err)
			}
		}
	}
}

func (h *Handler) enqueueDiskWrite(entry *cache.Entry) {
	if h.disk == nil || entry == nil {
		return
	}
	select {
	case h.diskOpCh <- diskOp{entry: entry}:
	default:
		// Drop async L2 write under heavy backpressure; L1 already holds the entry.
	}
}

func (h *Handler) enqueueDiskDelete(key string) {
	if h.disk == nil || key == "" {
		return
	}
	select {
	case h.diskOpCh <- diskOp{deleteKey: key}:
	case <-h.bgCtx.Done():
	}
}

type reqAudit struct {
	provider          string
	cacheResult       string
	singleflightHit   bool
	upstreamAttempts  int
	retryReason       string
	apiKeySanitized   bool
	fallbackTriggered bool
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.status == 0 {
		sr.status = code
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if sr.status == 0 {
		sr.status = http.StatusOK
	}
	n, err := sr.ResponseWriter.Write(p)
	sr.bytes += int64(n)
	return n, err
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	SetCORS(w)

	reqID := RequestID(r)
	w.Header().Set("X-Request-Id", reqID)

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	switch r.URL.Path {
	case "/":
		h.serveRoot(w)
		return
	case "/healthz":
		h.serveHealthz(w, r)
		return
	case "/metrics":
		h.serveMetrics(w)
		return
	}

	route, ok := router.Match(r.Method, r.URL.Path, h.cfg)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	pq := router.ParseAndPrepareQuery(r.URL.RawQuery)
	rec := &statusRecorder{ResponseWriter: w}
	audit := &reqAudit{
		provider:        route.Provider,
		cacheResult:     "bypass",
		apiKeySanitized: pq.Sanitized,
	}

	defer func() {
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		h.metrics.IncRequest(audit.provider, status)

		logPath := r.URL.Path
		if rq := pq.Redacted(); rq != "" {
			logPath += "?" + rq
		}
		attrs := []any{
			"request_id", reqID,
			"provider", audit.provider,
			"method", r.Method,
			"path", logPath,
			"status", status,
			"cache", audit.cacheResult,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
		}
		if audit.singleflightHit {
			attrs = append(attrs, "singleflight", true)
		}
		if audit.upstreamAttempts > 0 {
			attrs = append(attrs, "attempts", audit.upstreamAttempts)
		}
		if audit.retryReason != "" {
			attrs = append(attrs, "retry_reason", audit.retryReason)
		}
		if audit.apiKeySanitized {
			attrs = append(attrs, "api_key_sanitized", true)
		}
		if audit.fallbackTriggered {
			attrs = append(attrs, "fallback", route.FallbackProvider)
		}

		if status >= 500 {
			h.logger.Warn("request.end", attrs...)
		} else {
			h.logger.Info("request.end", attrs...)
		}
	}()

	if route.Kind == router.KindImage {
		h.handleImage(rec, r, route, pq, audit)
		return
	}
	h.handleAPI(rec, r, route, pq, audit)
}

func (h *Handler) serveRoot(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":      "media-proxy",
		"status":    "ok",
		"providers": []string{"tmdb", "tvdb"},
	})
}

func (h *Handler) serveMetrics(w http.ResponseWriter) {
	memEntries, memBytes := h.mem.Stats()
	var diskEntries, diskBytes int64
	if h.disk != nil {
		diskEntries, diskBytes = h.disk.Stats()
	}
	states := make(map[string]int, len(h.clients))
	for name, cli := range h.clients {
		states[name] = cli.BreakerState()
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	h.metrics.WritePrometheus(w, metrics.Snapshot{
		MemEntries:   memEntries,
		MemBytes:     memBytes,
		DiskEntries:  diskEntries,
		DiskBytes:    diskBytes,
		CircuitState: states,
	})
}

func (h *Handler) serveHealthz(w http.ResponseWriter, r *http.Request) {
	type probeTarget struct {
		name string
		path string
	}
	targets := []probeTarget{
		{name: router.ProviderTMDBAPI, path: "/3/configuration"},
		{name: router.ProviderTVDBAPI, path: "/v4/languages"},
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	type probeResult struct {
		OK         bool   `json:"ok"`
		Upstream   string `json:"upstream"`
		StatusCode int    `json:"status_code,omitempty"`
		LatencyMs  int64  `json:"latency_ms"`
		Error      string `json:"error,omitempty"`
	}

	results := make(map[string]probeResult, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	allOK := true

	for _, t := range targets {
		cli := h.clients[t.name]
		if cli == nil {
			continue
		}
		wg.Add(1)
		go func(t probeTarget, cli *upstream.Client) {
			defer wg.Done()
			code, dur, err := cli.Probe(ctx, t.path)
			res := probeResult{
				OK:         err == nil,
				Upstream:   cli.Origin().Host,
				StatusCode: code,
				LatencyMs:  dur.Milliseconds(),
			}
			if err != nil {
				res.Error = err.Error()
			}
			mu.Lock()
			results[t.name] = res
			if !res.OK {
				allOK = false
			}
			mu.Unlock()
		}(t, cli)
	}
	wg.Wait()

	status := http.StatusOK
	overall := "ok"
	if !allOK {
		status = http.StatusServiceUnavailable
		overall = "degraded"
		h.logger.Warn("healthz.degraded", "upstreams", results)
	} else {
		h.logger.Debug("healthz.ok", "upstreams", results)
	}

	writeJSON(w, status, map[string]any{
		"status":    overall,
		"upstreams": results,
	})
}

type apiFetchResult struct {
	entry       *cache.Entry // populated when cacheable or for uniform response writing
	rawHeaders  http.Header
	cached      bool
	revalidated bool
	isNegative  bool
	attempts    int
	retryReason string
}

func (h *Handler) handleAPI(w http.ResponseWriter, r *http.Request, route router.Route, pq router.ParsedQuery, audit *reqAudit) {
	cleanQuery := pq.UpstreamQuery
	cacheKey, allowCache := router.BuildCacheKey(r, route, pq, h.cfg.CacheSharePublic)
	if !allowCache {
		h.metrics.IncCache(route.Provider, "bypass")
		h.proxyPassthrough(w, r, route, cleanQuery, audit)
		return
	}

	forceRevalidate := ClientRequestsRevalidation(r)
	var existingEntry *cache.Entry

	// 1. Check L1 memory cache.
	if entry, st := h.mem.Get(cacheKey); st != cache.StateMiss {
		if !forceRevalidate {
			h.serveCachedAPI(w, r, route, cleanQuery, cacheKey, entry, st, true, audit)
			return
		}
		existingEntry = entry
	}

	// 2. Check L2 disk cache (skip when L1 already holds a live entry, including negative 404).
	if existingEntry == nil && h.disk != nil {
		if entry, st, err := h.disk.GetBytes(cacheKey); err == nil && st != cache.StateMiss && entry != nil {
			if !forceRevalidate {
				h.mem.Set(entry)
				h.serveCachedAPI(w, r, route, cleanQuery, cacheKey, entry, st, false, audit)
				return
			}
			existingEntry = entry
		}
	}

	// 3. Cache miss or forced revalidation -> singleflight fetch from upstream.
	if forceRevalidate {
		h.metrics.IncCache(route.Provider, "revalidate")
		audit.cacheResult = "revalidate"
	} else {
		h.metrics.IncCache(route.Provider, "miss")
		audit.cacheResult = "miss"
	}

	reqHeaders := BuildUpstreamHeaders(r.Header, true)
	val, err, shared := h.apiSF.Do(cacheKey, func() (any, error) {
		ctx, cancel := context.WithTimeout(h.bgCtx, h.cfg.UpstreamRequestTimeout)
		defer cancel()
		return h.fetchAPI(ctx, route, cleanQuery, reqHeaders, cacheKey, existingEntry)
	})
	if shared {
		audit.singleflightHit = true
		h.metrics.IncSingleflightShared(route.Provider)
	}
	if err != nil {
		h.writeUpstreamError(w, err)
		return
	}

	res := val.(*apiFetchResult)
	audit.upstreamAttempts = res.attempts
	audit.retryReason = res.retryReason
	xCache := "MISS"
	if res.revalidated {
		audit.cacheResult = "revalidated"
		xCache = "REVALIDATED"
	} else if res.isNegative {
		audit.cacheResult = "store_negative"
	} else if res.cached {
		if forceRevalidate {
			audit.cacheResult = "refresh"
			xCache = "REFRESH"
		} else {
			audit.cacheResult = "store"
		}
	}

	if !res.cached && res.rawHeaders != nil {
		CopyResponseHeaders(w.Header(), res.rawHeaders, true)
	}
	h.writeAPIResponse(w, r, route, res.entry, xCache)
}

func (h *Handler) serveCachedAPI(
	w http.ResponseWriter,
	r *http.Request,
	route router.Route,
	cleanQuery string,
	cacheKey string,
	entry *cache.Entry,
	st cache.State,
	fromMem bool,
	audit *reqAudit,
) {
	if st == cache.StateFresh {
		if entry.Meta.IsNegative() {
			audit.cacheResult = "negative_hit"
			h.metrics.IncCache(route.Provider, "negative_hit")
			h.writeAPIResponse(w, r, route, entry, "NEGATIVE")
			return
		}
		if fromMem {
			audit.cacheResult = "mem_hit"
			h.metrics.IncCache(route.Provider, "mem_hit")
			h.writeAPIResponse(w, r, route, entry, "HIT")
			return
		}
		audit.cacheResult = "disk_hit"
		h.metrics.IncCache(route.Provider, "disk_hit")
		h.writeAPIResponse(w, r, route, entry, "HIT-DISK")
		return
	}

	// Stale: serve immediately and revalidate asynchronously in background.
	audit.cacheResult = "stale"
	h.metrics.IncCache(route.Provider, "stale")
	h.triggerAPIRevalidate(route, cleanQuery, BuildUpstreamHeaders(r.Header, true), cacheKey, entry)
	h.writeAPIResponse(w, r, route, entry, "STALE")
}

func (h *Handler) triggerAPIRevalidate(route router.Route, cleanQuery string, reqHeaders http.Header, cacheKey string, existingEntry *cache.Entry) {
	if _, loaded := h.bgInflight.LoadOrStore(cacheKey, struct{}{}); loaded {
		return
	}
	h.revalWG.Add(1)
	go func() {
		defer h.revalWG.Done()
		defer h.bgInflight.Delete(cacheKey)

		_, err, _ := h.apiSF.Do(cacheKey, func() (any, error) {
			ctx, cancel := context.WithTimeout(h.bgCtx, h.cfg.UpstreamRequestTimeout)
			defer cancel()
			return h.fetchAPI(ctx, route, cleanQuery, reqHeaders, cacheKey, existingEntry)
		})
		if err != nil {
			h.logger.Debug("cache.revalidate.failed",
				"provider", route.Provider,
				"key", cacheKey,
				"error", err,
			)
		}
	}()
}

func (h *Handler) fetchAPI(
	ctx context.Context,
	route router.Route,
	cleanQuery string,
	reqHeaders http.Header,
	cacheKey string,
	existingEntry *cache.Entry,
) (*apiFetchResult, error) {
	cli := h.clients[route.Provider]
	headers := reqHeaders.Clone()
	canRevalidate := existingEntry != nil && !existingEntry.Meta.IsNegative() &&
		(existingEntry.Meta.ETag != "" || existingEntry.Meta.LastModified != "")
	if canRevalidate {
		if existingEntry.Meta.ETag != "" {
			headers.Set("If-None-Match", existingEntry.Meta.ETag)
		}
		if existingEntry.Meta.LastModified != "" {
			headers.Set("If-Modified-Since", existingEntry.Meta.LastModified)
		}
	}

	res, err := cli.Do(ctx, upstream.Request{
		Method:     http.MethodGet,
		Path:       route.UpstreamPath,
		RawQuery:   cleanQuery,
		Header:     headers,
		Idempotent: true,
	})
	if err != nil {
		return nil, err
	}
	defer res.Response.Body.Close()

	now := h.now()
	status := res.Response.StatusCode

	// 304 Not Modified during background or synchronous revalidation: extend TTL in place.
	if status == http.StatusNotModified && canRevalidate {
		h.metrics.IncUpstream304(route.Provider)
		refreshed := &cache.Entry{
			Meta: existingEntry.Meta,
			Body: existingEntry.Body,
		}
		refreshed.Meta.StoredAt = now.Unix()
		refreshed.Meta.ExpiresAt = now.Add(route.FreshTTL).Unix()
		refreshed.Meta.StaleUntil = now.Add(route.FreshTTL + route.StaleTTL).Unix()
		if etag := res.Response.Header.Get("ETag"); etag != "" {
			refreshed.Meta.ETag = etag
		}
		if lm := res.Response.Header.Get("Last-Modified"); lm != "" {
			refreshed.Meta.LastModified = lm
		}
		h.mem.Set(refreshed)
		h.enqueueDiskWrite(refreshed)
		return &apiFetchResult{
			entry:       refreshed,
			cached:      true,
			revalidated: true,
			attempts:    res.Attempts,
			retryReason: res.RetryReason,
		}, nil
	}

	limited := io.LimitReader(res.Response.Body, h.cfg.CacheMaxEntryBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > h.cfg.CacheMaxEntryBytes {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", h.cfg.CacheMaxEntryBytes)
	}

	encoding := normalizeEncoding(res.Response.Header.Get("Content-Encoding"))
	meta := cache.Meta{
		Key:             cacheKey,
		Status:          status,
		ContentType:     res.Response.Header.Get("Content-Type"),
		ContentEncoding: encoding,
		ETag:            res.Response.Header.Get("ETag"),
		LastModified:    res.Response.Header.Get("Last-Modified"),
		StoredAt:        now.Unix(),
	}

	forbidCache := UpstreamForbidsSharedCache(res.Response.Header.Get("Cache-Control"))
	entry := &cache.Entry{Meta: meta, Body: body}
	out := &apiFetchResult{
		entry:       entry,
		rawHeaders:  res.Response.Header.Clone(),
		attempts:    res.Attempts,
		retryReason: res.RetryReason,
	}

	if !forbidCache && status == http.StatusOK {
		entry.Meta.ExpiresAt = now.Add(route.FreshTTL).Unix()
		entry.Meta.StaleUntil = now.Add(route.FreshTTL + route.StaleTTL).Unix()
		h.mem.Set(entry)
		h.enqueueDiskWrite(entry)
		out.cached = true
	} else if !forbidCache && status == http.StatusNotFound && h.cfg.NegativeTTL > 0 {
		// Negative 404 entries stay in L1 memory only; remove any stale L2 200 entry.
		entry.Meta.ExpiresAt = now.Add(h.cfg.NegativeTTL).Unix()
		entry.Meta.StaleUntil = entry.Meta.ExpiresAt
		h.mem.Set(entry)
		h.enqueueDiskDelete(cacheKey)
		out.cached = true
		out.isNegative = true
	} else if existingEntry != nil && (forbidCache || status == http.StatusNotFound) {
		h.mem.Delete(cacheKey)
		h.enqueueDiskDelete(cacheKey)
	}

	return out, nil
}

func (h *Handler) writeAPIResponse(w http.ResponseWriter, r *http.Request, route router.Route, entry *cache.Entry, xCache string) {
	now := h.now()
	if entry.Meta.ExpiresAt > 0 {
		SetCacheHeaders(w, entry.Meta, xCache, false, now)
	} else {
		w.Header().Set("X-Cache", xCache)
		if entry.Meta.ContentType != "" {
			w.Header().Set("Content-Type", entry.Meta.ContentType)
		}
	}

	body := entry.Body
	isGzip := entry.Meta.ContentEncoding == "gzip"
	needRewrite := route.IsTMDBConfig && h.cfg.RewriteTMDBConfigImageHost && entry.Meta.Status == http.StatusOK

	if isGzip {
		w.Header().Add("Vary", "Accept-Encoding")
	}

	if needRewrite {
		plain := body
		if isGzip {
			if decoded, err := gunzipBytes(body); err == nil {
				plain = decoded
				isGzip = false
			}
		}
		if !isGzip {
			if origin := ClientOrigin(r); origin != "" {
				plain = h.rewriteTMDBConfig(plain, origin)
			}
			body = plain
		}
	}

	if isGzip && AcceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(entry.Meta.Status)
		_, _ = w.Write(body)
		return
	}

	if isGzip {
		gr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			// Fallback: pass raw bytes if upstream sent malformed gzip.
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(entry.Meta.Status)
			_, _ = w.Write(body)
			return
		}
		defer gr.Close()
		w.WriteHeader(entry.Meta.Status)
		_, _ = io.Copy(w, gr)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(entry.Meta.Status)
	_, _ = w.Write(body)
}

func (h *Handler) rewriteTMDBConfig(body []byte, clientOrigin string) []byte {
	target := []byte(strings.TrimRight(clientOrigin, "/") + "/t/p/")
	out := bytes.ReplaceAll(body, []byte("https://image.tmdb.org/t/p/"), target)
	out = bytes.ReplaceAll(out, []byte("http://image.tmdb.org/t/p/"), target)
	if custom := strings.TrimRight(h.cfg.TMDBImageOrigin.String(), "/"); custom != "https://image.tmdb.org" {
		out = bytes.ReplaceAll(out, []byte(custom+"/t/p/"), target)
	}
	return out
}

type imgFetchResult struct {
	storedOnDisk bool
	tooLarge     bool
	status       int
	contentType  string
	body         []byte
	headers      http.Header
	attempts     int
	retryReason  string
	usedFallback bool
}

func (h *Handler) handleImage(w http.ResponseWriter, r *http.Request, route router.Route, pq router.ParsedQuery, audit *reqAudit) {
	cleanQuery := pq.UpstreamQuery
	cacheKey, allowCache := router.BuildCacheKey(r, route, pq, true)
	if !allowCache {
		h.metrics.IncCache(route.Provider, "bypass")
		h.proxyPassthrough(w, r, route, cleanQuery, audit)
		return
	}

	// 1. Check L2 disk cache (images skip L1 RAM).
	if h.disk != nil {
		if stream, st, err := h.disk.Open(cacheKey); err == nil && st != cache.StateMiss && stream != nil {
			defer stream.Close()
			if st == cache.StateFresh {
				audit.cacheResult = "disk_hit"
				h.metrics.IncCache(route.Provider, "disk_hit")
				h.serveDiskImage(w, r, stream, "HIT-DISK")
				return
			}
			audit.cacheResult = "stale"
			h.metrics.IncCache(route.Provider, "stale")
			h.triggerImageRevalidate(route, cleanQuery, BuildUpstreamHeaders(r.Header, false), cacheKey, stream.Meta)
			h.serveDiskImage(w, r, stream, "STALE")
			return
		}
	}

	// 2. Check L1 negative 404 cache for missing images.
	if entry, st := h.mem.Get(cacheKey); st == cache.StateFresh && entry.Meta.IsNegative() {
		audit.cacheResult = "negative_hit"
		h.metrics.IncCache(route.Provider, "negative_hit")
		SetCacheHeaders(w, entry.Meta, "NEGATIVE", true, h.now())
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write(entry.Body)
		}
		return
	}

	// HEAD miss: pass through directly without attempting disk write.
	if r.Method == http.MethodHead || h.disk == nil {
		h.metrics.IncCache(route.Provider, "miss")
		audit.cacheResult = "miss"
		h.proxyImagePassthrough(w, r, route, cleanQuery, audit)
		return
	}

	// 3. GET miss with L2 enabled: singleflight download directly to disk, then stream from disk.
	h.metrics.IncCache(route.Provider, "miss")
	audit.cacheResult = "miss"

	reqHeaders := BuildUpstreamHeaders(r.Header, false)
	val, err, shared := h.imgSF.Do(cacheKey, func() (any, error) {
		ctx, cancel := context.WithTimeout(h.bgCtx, h.cfg.UpstreamRequestTimeout)
		defer cancel()
		return h.fetchImageToDisk(ctx, route, cleanQuery, reqHeaders, cacheKey, nil)
	})
	if shared {
		audit.singleflightHit = true
		h.metrics.IncSingleflightShared(route.Provider)
	}
	if err != nil {
		h.writeUpstreamError(w, err)
		return
	}

	res := val.(*imgFetchResult)
	audit.upstreamAttempts = res.attempts
	audit.retryReason = res.retryReason
	audit.fallbackTriggered = res.usedFallback

	if res.tooLarge {
		// Rare oversized image (> CacheMaxEntryBytes): stream directly without caching.
		h.proxyImagePassthrough(w, r, route, cleanQuery, audit)
		return
	}

	if res.storedOnDisk {
		audit.cacheResult = "store"
		if stream, st, err := h.disk.Open(cacheKey); err == nil && st != cache.StateMiss && stream != nil {
			defer stream.Close()
			h.serveDiskImage(w, r, stream, "MISS")
			return
		}
		// Edge case: pruned immediately; fall back to streaming directly.
		h.proxyImagePassthrough(w, r, route, cleanQuery, audit)
		return
	}

	// Non-200 response (e.g. 404 or 403).
	if res.status == http.StatusNotFound && h.cfg.NegativeTTL > 0 {
		audit.cacheResult = "store_negative"
	}
	CopyResponseHeaders(w.Header(), res.headers, true)
	w.Header().Set("X-Cache", "MISS")
	if res.contentType != "" {
		w.Header().Set("Content-Type", res.contentType)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(res.body)))
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

func (h *Handler) serveDiskImage(w http.ResponseWriter, r *http.Request, stream *cache.DiskStream, xCache string) {
	SetCacheHeaders(w, stream.Meta, xCache, true, h.now())
	if stream.BodySize >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(stream.BodySize, 10))
	}
	w.WriteHeader(stream.Meta.Status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, stream)
}

func (h *Handler) triggerImageRevalidate(route router.Route, cleanQuery string, reqHeaders http.Header, cacheKey string, oldMeta cache.Meta) {
	if _, loaded := h.bgInflight.LoadOrStore(cacheKey, struct{}{}); loaded {
		return
	}
	h.revalWG.Add(1)
	go func() {
		defer h.revalWG.Done()
		defer h.bgInflight.Delete(cacheKey)

		ctx, cancel := context.WithTimeout(h.bgCtx, h.cfg.UpstreamRequestTimeout)
		defer cancel()

		if _, err := h.fetchImageToDisk(ctx, route, cleanQuery, reqHeaders, cacheKey, &oldMeta); err != nil {
			h.logger.Debug("cache.image.revalidate.failed",
				"provider", route.Provider,
				"key", cacheKey,
				"error", err,
			)
		}
	}()
}

func (h *Handler) fetchImageToDisk(
	ctx context.Context,
	route router.Route,
	cleanQuery string,
	reqHeaders http.Header,
	cacheKey string,
	conditional *cache.Meta,
) (*imgFetchResult, error) {
	headers := reqHeaders.Clone()
	if conditional != nil {
		if conditional.ETag != "" {
			headers.Set("If-None-Match", conditional.ETag)
		}
		if conditional.LastModified != "" {
			headers.Set("If-Modified-Since", conditional.LastModified)
		}
	}

	res, usedFallback, err := h.doImageRequest(ctx, http.MethodGet, route, cleanQuery, headers)
	if err != nil {
		return nil, err
	}
	defer res.Response.Body.Close()

	now := h.now()
	status := res.Response.StatusCode

	if status == http.StatusNotModified && conditional != nil {
		h.metrics.IncUpstream304(route.Provider)
		_ = h.disk.RefreshMeta(
			cacheKey,
			now.Unix(),
			now.Add(route.FreshTTL).Unix(),
			now.Add(route.FreshTTL+route.StaleTTL).Unix(),
		)
		return &imgFetchResult{
			storedOnDisk: true,
			status:       http.StatusOK,
			attempts:     res.Attempts,
			retryReason:  res.RetryReason,
			usedFallback: usedFallback,
		}, nil
	}

	if status == http.StatusOK && !UpstreamForbidsSharedCache(res.Response.Header.Get("Cache-Control")) {
		meta := cache.Meta{
			Key:          cacheKey,
			Status:       status,
			ContentType:  res.Response.Header.Get("Content-Type"),
			ETag:         res.Response.Header.Get("ETag"),
			LastModified: res.Response.Header.Get("Last-Modified"),
			StoredAt:     now.Unix(),
			ExpiresAt:    now.Add(route.FreshTTL).Unix(),
			StaleUntil:   now.Add(route.FreshTTL + route.StaleTTL).Unix(),
		}
		dw, err := h.disk.NewWriter(meta, h.cfg.CacheMaxEntryBytes)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(dw, res.Response.Body); err != nil {
			dw.Abort()
			if errors.Is(err, cache.ErrEntryTooLarge) {
				return &imgFetchResult{
					tooLarge:     true,
					attempts:     res.Attempts,
					retryReason:  res.RetryReason,
					usedFallback: usedFallback,
				}, nil
			}
			return nil, err
		}
		if err := dw.Commit(); err != nil {
			return nil, err
		}
		return &imgFetchResult{
			storedOnDisk: true,
			status:       status,
			attempts:     res.Attempts,
			retryReason:  res.RetryReason,
			usedFallback: usedFallback,
		}, nil
	}

	// Non-200 image response: read capped error body (never cache large errors).
	errBody, _ := io.ReadAll(io.LimitReader(res.Response.Body, 256*1024))
	ct := res.Response.Header.Get("Content-Type")
	if status == http.StatusNotFound && h.cfg.NegativeTTL > 0 {
		h.mem.Set(&cache.Entry{
			Meta: cache.Meta{
				Key:         cacheKey,
				Status:      http.StatusNotFound,
				ContentType: ct,
				StoredAt:    now.Unix(),
				ExpiresAt:   now.Add(h.cfg.NegativeTTL).Unix(),
				StaleUntil:  now.Add(h.cfg.NegativeTTL).Unix(),
			},
			Body: errBody,
		})
	}
	return &imgFetchResult{
		status:       status,
		contentType:  ct,
		body:         errBody,
		headers:      res.Response.Header.Clone(),
		attempts:     res.Attempts,
		retryReason:  res.RetryReason,
		usedFallback: usedFallback,
	}, nil
}

// doImageRequest sends the image request to the primary provider and retries on FallbackProvider upon 404.
func (h *Handler) doImageRequest(
	ctx context.Context,
	method string,
	route router.Route,
	cleanQuery string,
	headers http.Header,
) (*upstream.Result, bool, error) {
	primary := h.clients[route.Provider]
	res, err := primary.Do(ctx, upstream.Request{
		Method:     method,
		Path:       route.UpstreamPath,
		RawQuery:   cleanQuery,
		Header:     headers,
		Idempotent: method == http.MethodGet || method == http.MethodHead,
	})
	if err != nil {
		return nil, false, err
	}

	if res.Response.StatusCode == http.StatusNotFound && route.FallbackProvider != "" {
		if fb := h.clients[route.FallbackProvider]; fb != nil {
			fbRes, fbErr := fb.Do(ctx, upstream.Request{
				Method:     method,
				Path:       route.UpstreamPath,
				RawQuery:   cleanQuery,
				Header:     headers,
				Idempotent: method == http.MethodGet || method == http.MethodHead,
			})
			if fbErr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Response.Body, 8*1024))
				_ = res.Response.Body.Close()
				return fbRes, true, nil
			}
			// Fallback failed; return original 404 response.
		}
	}
	return res, false, nil
}

func (h *Handler) proxyImagePassthrough(w http.ResponseWriter, r *http.Request, route router.Route, cleanQuery string, audit *reqAudit) {
	headers := BuildUpstreamHeaders(r.Header, false)
	res, usedFallback, err := h.doImageRequest(r.Context(), r.Method, route, cleanQuery, headers)
	if err != nil {
		h.writeUpstreamError(w, err)
		return
	}
	defer res.Response.Body.Close()

	audit.upstreamAttempts = res.Attempts
	audit.retryReason = res.RetryReason
	audit.fallbackTriggered = usedFallback

	CopyResponseHeaders(w.Header(), res.Response.Header, false)
	w.Header().Set("X-Cache", "BYPASS")
	w.WriteHeader(res.Response.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, res.Response.Body)
	}
}

func (h *Handler) proxyPassthrough(w http.ResponseWriter, r *http.Request, route router.Route, cleanQuery string, audit *reqAudit) {
	cli := h.clients[route.Provider]
	headers := BuildUpstreamHeaders(r.Header, route.Kind == router.KindAPI)
	// For passthrough requests, let client Accept-Encoding pass through cleanly.
	if ae := r.Header.Get("Accept-Encoding"); ae != "" {
		headers.Set("Accept-Encoding", ae)
	} else {
		headers.Del("Accept-Encoding")
	}

	isIdempotent := r.Method == http.MethodGet || r.Method == http.MethodHead
	var body io.Reader
	if !isIdempotent && r.Body != nil {
		body = r.Body
	}

	res, err := cli.Do(r.Context(), upstream.Request{
		Method:     r.Method,
		Path:       route.UpstreamPath,
		RawQuery:   cleanQuery,
		Header:     headers,
		Body:       body,
		Idempotent: isIdempotent,
	})
	if err != nil {
		h.writeUpstreamError(w, err)
		return
	}
	defer res.Response.Body.Close()

	audit.upstreamAttempts = res.Attempts
	audit.retryReason = res.RetryReason

	CopyResponseHeaders(w.Header(), res.Response.Header, false)
	w.Header().Set("X-Cache", "BYPASS")
	w.WriteHeader(res.Response.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, res.Response.Body)
	}
}

func (h *Handler) writeUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, upstream.ErrCircuitOpen) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":   "Service Unavailable",
			"details": "upstream circuit breaker open",
		})
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{
		"error":   "Bad Gateway",
		"details": err.Error(),
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func normalizeEncoding(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "gzip", "x-gzip":
		return "gzip"
	default:
		return ""
	}
}

func gunzipBytes(data []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	return io.ReadAll(gr)
}
