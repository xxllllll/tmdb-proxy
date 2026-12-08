package proxy

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxllllll/tmdb-proxy/internal/cache"
	"github.com/xxllllll/tmdb-proxy/internal/config"
	"github.com/xxllllll/tmdb-proxy/internal/metrics"
	"github.com/xxllllll/tmdb-proxy/internal/router"
	"github.com/xxllllll/tmdb-proxy/internal/upstream"
)

type testEnv struct {
	handler *Handler
	mem     *cache.MemCache
	disk    *cache.DiskCache
	reg     *metrics.Registry
	now     *atomic.Int64
	cleanup func()
}

func newTestEnv(t *testing.T, modifyCfg func(*config.Config), handlers map[string]http.HandlerFunc) *testEnv {
	t.Helper()

	cfg := config.Default()
	cfg.CacheDir = t.TempDir()
	cfg.CacheMemMaxBytes = 8 * 1024 * 1024
	cfg.CacheDiskMaxBytes = 32 * 1024 * 1024
	cfg.UpstreamAPIRPS = 0
	cfg.UpstreamRetryDelay = 5 * time.Millisecond
	if modifyCfg != nil {
		modifyCfg(&cfg)
	}

	var nowUnix atomic.Int64
	nowUnix.Store(1_700_000_000)
	clock := func() time.Time { return time.Unix(nowUnix.Load(), 0) }

	reg := metrics.New()
	mem := cache.NewMemCacheWithClock(cfg.CacheMemMaxBytes, clock)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disk, err := cache.NewDiskCacheWithClock(cfg.CacheDir, cfg.CacheDiskMaxBytes, logger, clock)
	if err != nil {
		t.Fatalf("NewDiskCache: %v", err)
	}

	servers := make([]*httptest.Server, 0, 5)
	clients := make(map[string]*upstream.Client, 5)
	for _, provider := range []string{
		router.ProviderTMDBAPI,
		router.ProviderTMDBImage,
		router.ProviderTVDBAPI,
		router.ProviderTVDBArtwork,
		router.ProviderTVDBLegacy,
	} {
		fn := handlers[provider]
		if fn == nil {
			fn = func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}
		srv := httptest.NewServer(fn)
		servers = append(servers, srv)
		u, _ := url.Parse(srv.URL)
		clients[provider] = upstream.NewClient(upstream.Options{
			Provider:       provider,
			Origin:         u,
			ConnectTimeout: 2 * time.Second,
			HeaderTimeout:  2 * time.Second,
			RequestTimeout: 5 * time.Second,
			MaxRetries:     cfg.UpstreamMaxRetries,
			RetryDelay:     cfg.UpstreamRetryDelay,
			Breaker:        upstream.NewBreaker(cfg.BreakerFailureThreshold, cfg.BreakerResetTimeout),
			Metrics:        reg,
		})
	}

	h := NewHandler(Dependencies{
		Config:  cfg,
		Mem:     mem,
		Disk:    disk,
		Clients: clients,
		Metrics: reg,
		Logger:  logger,
		Now:     clock,
	})

	return &testEnv{
		handler: h,
		mem:     mem,
		disk:    disk,
		reg:     reg,
		now:     &nowUnix,
		cleanup: func() {
			h.Close()
			disk.Close()
			for _, s := range servers {
				s.Close()
			}
		},
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTMDBAPICachingGzipRewriteAndNegative(t *testing.T) {
	var upstreamHits atomic.Int32
	configJSON := []byte(`{"images":{"secure_base_url":"https://image.tmdb.org/t/p/"}}`)

	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.RewriteTMDBConfigImageHost = true
	}, map[string]http.HandlerFunc{
		router.ProviderTMDBAPI: func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			switch r.URL.Path {
			case "/3/movie/550":
				if r.URL.Query().Get("api_key") == "" {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"status_code":7}`))
					return
				}
				payload := gzipBytes(t, []byte(`{"id":550,"title":"Fight Club"}`))
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Cache-Control", "public, max-age=10") // must NOT clobber proxy Cache-Control
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			case "/3/configuration":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(configJSON)
			case "/3/tv/999999":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status_code":34}`))
			case "/3/private-resp":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "private, max-age=60")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"secret":true}`))
			}
		},
	})
	defer env.cleanup()

	// 1. First request (with gzip accept) -> MISS, receives compressed bytes.
	req := httptest.NewRequest(http.MethodGet, "https://tmdb.thkss.com/3/movie/550?language=zh-CN&api_key=key1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("X-Cache") != "MISS" || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("unexpected 1st resp: code=%d headers=%v", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=259200") {
		t.Fatalf("expected proxy TTL Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	// 2. Second request with DIFFERENT api_key, DIFFERENT query order, and NO gzip accept -> HIT & auto-decompressed.
	req2 := httptest.NewRequest(http.MethodGet, "https://tmdb.thkss.com/3/movie/550?api_key=key2&language=zh-CN", nil)
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)
	if rec2.Code != 200 || rec2.Header().Get("X-Cache") != "HIT" || rec2.Header().Get("Content-Encoding") != "" {
		t.Fatalf("unexpected 2nd resp: code=%d headers=%v", rec2.Code, rec2.Header())
	}
	if rec2.Body.String() != `{"id":550,"title":"Fight Club"}` {
		t.Fatalf("unexpected body: %s", rec2.Body.String())
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", upstreamHits.Load())
	}

	// 3. Unauthenticated request must bypass shared cache and get 401 from upstream.
	reqNoAuth := httptest.NewRequest(http.MethodGet, "https://tmdb.thkss.com/3/movie/550?language=zh-CN", nil)
	recNoAuth := httptest.NewRecorder()
	env.handler.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != 401 || recNoAuth.Header().Get("X-Cache") != "BYPASS" {
		t.Fatalf("expected 401 BYPASS for unauthenticated caller, got %d %s", recNoAuth.Code, recNoAuth.Header().Get("X-Cache"))
	}

	// 4. Wait briefly for async L2 disk write, clear L1, and confirm HIT-DISK.
	time.Sleep(50 * time.Millisecond)
	env.mem.Delete("tmdb_api:/3/movie/550?language=zh-CN")
	recDisk := httptest.NewRecorder()
	env.handler.ServeHTTP(recDisk, req2)
	if recDisk.Code != 200 || recDisk.Header().Get("X-Cache") != "HIT-DISK" {
		t.Fatalf("expected HIT-DISK after L1 clear, got %d %s", recDisk.Code, recDisk.Header().Get("X-Cache"))
	}

	// 5. /3/configuration image host rewrite.
	reqCfg := httptest.NewRequest(http.MethodGet, "https://tmdb.thkss.com/3/configuration?api_key=key1", nil)
	reqCfg.Header.Set("X-Forwarded-Proto", "https")
	recCfg := httptest.NewRecorder()
	env.handler.ServeHTTP(recCfg, reqCfg)
	if !strings.Contains(recCfg.Body.String(), "https://tmdb.thkss.com/t/p/") {
		t.Fatalf("expected rewritten config image host, got: %s", recCfg.Body.String())
	}

	// 6. 404 negative cache.
	hitsBefore := upstreamHits.Load()
	req404 := httptest.NewRequest(http.MethodGet, "/3/tv/999999?api_key=key1", nil)
	rec404a := httptest.NewRecorder()
	env.handler.ServeHTTP(rec404a, req404)
	rec404b := httptest.NewRecorder()
	env.handler.ServeHTTP(rec404b, req404)
	if rec404a.Code != 404 || rec404b.Code != 404 || rec404b.Header().Get("X-Cache") != "NEGATIVE" {
		t.Fatalf("expected 404 NEGATIVE hit, got %d/%s and %d/%s", rec404a.Code, rec404a.Header().Get("X-Cache"), rec404b.Code, rec404b.Header().Get("X-Cache"))
	}
	if upstreamHits.Load()-hitsBefore != 1 {
		t.Fatalf("expected single upstream hit for cached 404, got %d", upstreamHits.Load()-hitsBefore)
	}

	// 7. Upstream Cache-Control: private must not be cached.
	hitsBefore = upstreamHits.Load()
	reqPriv := httptest.NewRequest(http.MethodGet, "/3/private-resp?api_key=key1", nil)
	env.handler.ServeHTTP(httptest.NewRecorder(), reqPriv)
	env.handler.ServeHTTP(httptest.NewRecorder(), reqPriv)
	if upstreamHits.Load()-hitsBefore != 2 {
		t.Fatalf("expected private response not to be cached, hits=%d", upstreamHits.Load()-hitsBefore)
	}
}

func TestStaleWhileRevalidateWith304AndSingleflight(t *testing.T) {
	var upstreamHits atomic.Int32
	var sawIfNoneMatch atomic.Bool

	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.APITTL = 60 * time.Second
		cfg.APIStaleTTL = 120 * time.Second
	}, map[string]http.HandlerFunc{
		router.ProviderTMDBAPI: func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			if r.Header.Get("If-None-Match") == `"etag-1"` {
				sawIfNoneMatch.Store(true)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			time.Sleep(30 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"v":1}`))
		},
	})
	defer env.cleanup()

	// Concurrent singleflight miss: 8 callers should trigger only 1 upstream call.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/3/movie/10?api_key=k", nil)
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			if rec.Code != 200 || rec.Body.String() != `{"v":1}` {
				t.Errorf("unexpected sf resp: %d %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce to 1 call, got %d", upstreamHits.Load())
	}

	// Move clock into stale window -> serves STALE immediately and revalidates with 304.
	env.now.Add(70)
	req := httptest.NewRequest(http.MethodGet, "/3/movie/10?api_key=k", nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("X-Cache") != "STALE" || rec.Header().Get("Warning") == "" {
		t.Fatalf("expected STALE response with Warning, got %d headers=%v", rec.Code, rec.Header())
	}

	// Wait for background revalidation to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sawIfNoneMatch.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !sawIfNoneMatch.Load() {
		t.Fatal("expected background revalidation with If-None-Match")
	}
	time.Sleep(30 * time.Millisecond)

	// Next request should be fresh HIT after 304 extension.
	recFresh := httptest.NewRecorder()
	env.handler.ServeHTTP(recFresh, req)
	if recFresh.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected fresh HIT after 304 renewal, got %s", recFresh.Header().Get("X-Cache"))
	}
}

func TestTVDBLoginPassthroughAndBearerCaching(t *testing.T) {
	var apiHits atomic.Int32
	env := newTestEnv(t, nil, map[string]http.HandlerFunc{
		router.ProviderTVDBAPI: func(w http.ResponseWriter, r *http.Request) {
			apiHits.Add(1)
			if r.Method == http.MethodPost && r.URL.Path == "/v4/login" {
				body, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(body), `"apikey"`) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":{"token":"jwt-123"}}`))
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"id":75897,"name":"Breaking Bad"}}`))
		},
	})
	defer env.cleanup()

	// POST /v4/login must pass body through and never be cached.
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v4/login", strings.NewReader(`{"apikey":"secret"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Header().Get("X-Cache") != "BYPASS" {
			t.Fatalf("expected login 200 BYPASS, got %d %s", rec.Code, rec.Header().Get("X-Cache"))
		}
	}
	if apiHits.Load() != 2 {
		t.Fatalf("expected 2 login calls, got %d", apiHits.Load())
	}

	// GET /v4/series/75897 with Bearer token caches and shares across token rotation.
	req1 := httptest.NewRequest(http.MethodGet, "/v4/series/75897", nil)
	req1.Header.Set("Authorization", "Bearer jwt-month-1")
	rec1 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec1, req1)

	req2 := httptest.NewRequest(http.MethodGet, "/v4/series/75897", nil)
	req2.Header.Set("Authorization", "Bearer jwt-month-2")
	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req2)

	if rec1.Code != 200 || rec2.Code != 200 || rec2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected TVDB series HIT across rotated token, got %d/%s", rec2.Code, rec2.Header().Get("X-Cache"))
	}
	if apiHits.Load() != 3 {
		t.Fatalf("expected total 3 TVDB hits (2 login + 1 series), got %d", apiHits.Load())
	}
}

func TestImageDiskCacheAndTVDBFallback(t *testing.T) {
	var tmdbImgHits, tvdbArtHits, tvdbLegacyHits atomic.Int32
	imgData := []byte("FAKE-JPEG-BINARY-DATA")
	legacyData := []byte("LEGACY-BANNER-DATA")

	env := newTestEnv(t, nil, map[string]http.HandlerFunc{
		router.ProviderTMDBImage: func(w http.ResponseWriter, r *http.Request) {
			tmdbImgHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(imgData)
		},
		router.ProviderTVDBArtwork: func(w http.ResponseWriter, r *http.Request) {
			tvdbArtHits.Add(1)
			if r.URL.Path == "/v4/series/ok.jpg" {
				w.Header().Set("Content-Type", "image/jpeg")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(imgData)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		},
		router.ProviderTVDBLegacy: func(w http.ResponseWriter, r *http.Request) {
			tvdbLegacyHits.Add(1)
			if r.URL.Path == "/banners/legacy.jpg" {
				w.Header().Set("Content-Type", "image/jpeg")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(legacyData)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		},
	})
	defer env.cleanup()

	// 1. TMDB image -> stored on disk, NOT in L1 RAM, second request HIT-DISK + immutable, HEAD works too.
	req := httptest.NewRequest(http.MethodGet, "/t/p/original/poster.jpg", nil)
	rec1 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec1, req)
	if rec1.Code != 200 || !bytes.Equal(rec1.Body.Bytes(), imgData) {
		t.Fatalf("unexpected 1st image resp: %d %q", rec1.Code, rec1.Body.String())
	}
	if memEntries, _ := env.mem.Stats(); memEntries != 0 {
		t.Fatalf("images must not enter L1 RAM, got %d entries", memEntries)
	}

	rec2 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec2, req)
	if rec2.Code != 200 || rec2.Header().Get("X-Cache") != "HIT-DISK" || !strings.Contains(rec2.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected HIT-DISK immutable, got %d headers=%v", rec2.Code, rec2.Header())
	}
	if tmdbImgHits.Load() != 1 {
		t.Fatalf("expected 1 TMDB image upstream hit, got %d", tmdbImgHits.Load())
	}

	// HEAD hits disk cache without body.
	recHead := httptest.NewRecorder()
	env.handler.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, "/t/p/original/poster.jpg", nil))
	if recHead.Code != 200 || recHead.Header().Get("X-Cache") != "HIT-DISK" || recHead.Body.Len() != 0 {
		t.Fatalf("unexpected HEAD image resp: %d %s len=%d", recHead.Code, recHead.Header().Get("X-Cache"), recHead.Body.Len())
	}

	// 2. /banners/legacy.jpg falls back from tvdb_artwork 404 -> tvdb_legacy 200 and caches on disk.
	recFB1 := httptest.NewRecorder()
	env.handler.ServeHTTP(recFB1, httptest.NewRequest(http.MethodGet, "/banners/legacy.jpg", nil))
	if recFB1.Code != 200 || !bytes.Equal(recFB1.Body.Bytes(), legacyData) {
		t.Fatalf("expected legacy fallback 200, got %d %q", recFB1.Code, recFB1.Body.String())
	}
	recFB2 := httptest.NewRecorder()
	env.handler.ServeHTTP(recFB2, httptest.NewRequest(http.MethodGet, "/banners/legacy.jpg", nil))
	if recFB2.Header().Get("X-Cache") != "HIT-DISK" || tvdbLegacyHits.Load() != 1 {
		t.Fatalf("expected fallback image cached on disk, got %s legacyHits=%d", recFB2.Header().Get("X-Cache"), tvdbLegacyHits.Load())
	}

	// 3. /banners/missing.jpg 404 on both -> negative cached, must NOT set immutable.
	recMiss1 := httptest.NewRecorder()
	env.handler.ServeHTTP(recMiss1, httptest.NewRequest(http.MethodGet, "/banners/missing.jpg", nil))
	recMiss2 := httptest.NewRecorder()
	env.handler.ServeHTTP(recMiss2, httptest.NewRequest(http.MethodGet, "/banners/missing.jpg", nil))
	if recMiss1.Code != 404 || recMiss2.Code != 404 || recMiss2.Header().Get("X-Cache") != "NEGATIVE" {
		t.Fatalf("expected 404 NEGATIVE for missing banner, got %d/%s", recMiss2.Code, recMiss2.Header().Get("X-Cache"))
	}
	if strings.Contains(recMiss1.Header().Get("Cache-Control"), "immutable") || strings.Contains(recMiss2.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("404 image must never carry immutable Cache-Control")
	}

	// 4. /tvdb-art/ explicit prefix strips /tvdb-art before forwarding to tvdb_artwork.
	recArt := httptest.NewRecorder()
	env.handler.ServeHTTP(recArt, httptest.NewRequest(http.MethodGet, "/tvdb-art/v4/series/ok.jpg", nil))
	if recArt.Code != 200 || !bytes.Equal(recArt.Body.Bytes(), imgData) {
		t.Fatalf("expected /tvdb-art/ stripped route to return 200, got %d", recArt.Code)
	}
	_ = tvdbArtHits.Load()
}

func TestOperationalEndpoints(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	defer env.cleanup()

	// Root
	recRoot := httptest.NewRecorder()
	env.handler.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	if recRoot.Code != 200 || !strings.Contains(recRoot.Body.String(), `"tvdb"`) {
		t.Fatalf("unexpected root resp: %d %s", recRoot.Code, recRoot.Body.String())
	}

	// Healthz
	recHz := httptest.NewRecorder()
	env.handler.ServeHTTP(recHz, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recHz.Code != 200 || !strings.Contains(recHz.Body.String(), `"tmdb_api"`) || !strings.Contains(recHz.Body.String(), `"tvdb_api"`) {
		t.Fatalf("unexpected healthz resp: %d %s", recHz.Code, recHz.Body.String())
	}

	// Metrics: healthz must NOT have incremented media_proxy_requests_total.
	recM := httptest.NewRecorder()
	env.handler.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recM.Body.String()
	if recM.Code != 200 || !strings.Contains(body, "media_proxy_circuit_state") {
		t.Fatalf("unexpected metrics resp: %d %s", recM.Code, body)
	}
	if strings.Contains(body, "media_proxy_requests_total") {
		t.Fatalf("healthz/root should not pollute business requests_total: %s", body)
	}
	_ = fmt.Sprintf("%s", "")
}

func TestH2CSupport(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	defer env.cleanup()

	var srvProtocols http.Protocols
	srvProtocols.SetHTTP1(true)
	srvProtocols.SetUnencryptedHTTP2(true)

	srv := httptest.NewUnstartedServer(env.handler)
	srv.Config.Protocols = &srvProtocols
	srv.Start()
	defer srv.Close()

	var cliProtocols http.Protocols
	cliProtocols.SetUnencryptedHTTP2(true)
	client := &http.Client{
		Transport: &http.Transport{
			Protocols: &cliProtocols,
		},
	}
	defer client.CloseIdleConnections()

	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("h2c GET /: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 200 over h2c, got proto=%s status=%d", resp.Proto, resp.StatusCode)
	}
}

type discardResponseWriter struct {
	h      http.Header
	status int
}

func (d *discardResponseWriter) Header() http.Header         { return d.h }
func (d *discardResponseWriter) WriteHeader(code int)        { d.status = code }
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkHandlerAPICacheHit(b *testing.B) {
	// ~20 KB realistic TV season + translations JSON payload compressed with gzip.
	rawPayload := []byte(`{"id":94773,"episodes":[` + strings.Repeat(`{"episode_number":1,"name":"Episode Title","overview":"A detailed overview text for benchmarking cache hit throughput."},`, 160) + `{}]}`)
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(rawPayload)
	_ = gw.Close()
	gzPayload := gzBuf.Bytes()

	cfg := config.Default()
	cfg.CacheDir = ""
	cfg.CacheMemMaxBytes = 32 * 1024 * 1024
	cfg.UpstreamAPIRPS = 0

	reg := metrics.New()
	mem := cache.NewMemCache(cfg.CacheMemMaxBytes)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzPayload)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	clients := map[string]*upstream.Client{
		router.ProviderTMDBAPI: upstream.NewClient(upstream.Options{
			Provider:       router.ProviderTMDBAPI,
			Origin:         u,
			ConnectTimeout: 2 * time.Second,
			HeaderTimeout:  2 * time.Second,
			RequestTimeout: 5 * time.Second,
			Metrics:        reg,
		}),
	}

	h := NewHandler(Dependencies{
		Config:  cfg,
		Mem:     mem,
		Clients: clients,
		Metrics: reg,
		Logger:  logger,
	})
	defer h.Close()

	// Warm up L1 cache.
	warmReq := httptest.NewRequest(http.MethodGet, "https://tmdb.thkss.com/3/tv/94773/season/2?api_key=abcdef1234567890&append_to_response=translations&language=zh-CN", nil)
	warmReq.Header.Set("Accept-Encoding", "gzip")
	warmRec := httptest.NewRecorder()
	h.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: %d", warmRec.Code)
	}

	b.Run("sequential", func(b *testing.B) {
		b.ReportAllocs()
		req := warmReq.Clone(warmReq.Context())
		dw := &discardResponseWriter{h: make(http.Header, 12)}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			clear(dw.h)
			dw.status = 0
			h.ServeHTTP(dw, req)
		}
	})

	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			req := warmReq.Clone(warmReq.Context())
			dw := &discardResponseWriter{h: make(http.Header, 12)}
			for pb.Next() {
				clear(dw.h)
				dw.status = 0
				h.ServeHTTP(dw, req)
			}
		})
	})
}
