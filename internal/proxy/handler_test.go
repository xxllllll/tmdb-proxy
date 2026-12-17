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
	if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=3600") {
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

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestCacheControlRevalidation304RefreshDiskAndError(t *testing.T) {
	var mode atomic.Int32 // 0=v1, 1=304-on-etag1, 2=v2, 3=503-error, 4=404-then-200, 5=200, 6=404-purge, 7=no-store-purge
	var leakedHeader atomic.Bool

	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.APITTL = 1 * time.Hour
		cfg.APIStaleTTL = 24 * time.Hour
		cfg.NegativeTTL = 5 * time.Minute
		cfg.UpstreamMaxRetries = 0
	}, map[string]http.HandlerFunc{
		router.ProviderTMDBAPI: func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Cache-Control") != "" || r.Header.Get("Pragma") != "" {
				leakedHeader.Store(true)
			}
			switch r.URL.Path {
			case "/3/tv/229192/season/1":
				switch mode.Load() {
				case 0:
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("ETag", `"etag-v1"`)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ep":107,"name":"第 107 集"}`))
				case 1:
					if r.Header.Get("If-None-Match") == `"etag-v1"` {
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.WriteHeader(http.StatusInternalServerError)
				case 2:
					if r.Header.Get("If-None-Match") != `"etag-v1"` {
						t.Errorf("expected If-None-Match etag-v1 on refresh, got %q", r.Header.Get("If-None-Match"))
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("ETag", `"etag-v2"`)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ep":107,"name":"我叫孟三竖"}`))
				case 3:
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"upstream down"}`))
				case 6:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"status_code":34}`))
				case 7:
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ep":107,"private":true}`))
				}
			case "/3/tv/888888/season/1":
				if mode.Load() == 4 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"status_code":34}`))
					return
				}
				if r.Header.Get("If-None-Match") != "" {
					t.Errorf("negative cache must not send If-None-Match, got %q", r.Header.Get("If-None-Match"))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":888888,"ok":true}`))
			case "/3/tv/777777/season/1":
				if r.Header.Get("If-Modified-Since") == "Mon, 15 Dec 2025 00:00:00 GMT" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Last-Modified", "Mon, 15 Dec 2025 00:00:00 GMT")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":777777,"lm":true}`))
			case "/3/tv/666666/season/1":
				// No ETag/Last-Modified stored; client-sent If-None-Match must be stripped.
				if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
					t.Errorf("client conditional headers must be stripped, got INM=%q IMS=%q",
						r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since"))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":666666,"v":2}`))
			}
		},
	})
	defer env.cleanup()

	targetURL := "https://tmdb.thkss.com/3/tv/229192/season/1?api_key=k&append_to_response=translations&language=zh-CN"
	cacheKey := "tmdb_api:/3/tv/229192/season/1?append_to_response=translations&language=zh-CN"

	// 1. Seed canonical cache with v1 and wait for L2 disk write.
	rec1 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, targetURL, nil))
	if rec1.Code != 200 || rec1.Header().Get("X-Cache") != "MISS" || !strings.Contains(rec1.Body.String(), "第 107 集") {
		t.Fatalf("seed failed: code=%d xcache=%s body=%s", rec1.Code, rec1.Header().Get("X-Cache"), rec1.Body.String())
	}
	waitUntil(t, "initial L2 disk write", func() bool {
		_, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateFresh
	})

	// 2. Advance 30m (still fresh), send Cache-Control: no-cache -> upstream 304 -> REVALIDATED, Age reset to 0.
	env.now.Add(1800)
	mode.Store(1)
	reqReval := httptest.NewRequest(http.MethodGet, targetURL, nil)
	reqReval.Header.Set("Cache-Control", `no-cache="Set-Cookie, ETag"`)
	reqReval.Header.Set("Pragma", "no-cache")
	recReval := httptest.NewRecorder()
	env.handler.ServeHTTP(recReval, reqReval)
	if recReval.Code != 200 || recReval.Header().Get("X-Cache") != "REVALIDATED" || recReval.Header().Get("Age") != "0" {
		t.Fatalf("expected 200 REVALIDATED Age=0, got code=%d headers=%v", recReval.Code, recReval.Header())
	}
	if !strings.Contains(recReval.Body.String(), "第 107 集") {
		t.Fatalf("unexpected 304 body: %s", recReval.Body.String())
	}

	// 3. Advance >1h past previous expiry so L2 becomes STALE, evict L1, send max-age="0" -> 304 renews L1+L2.
	env.now.Add(4000)
	env.mem.Delete(cacheKey)
	if _, st, _ := env.disk.GetBytes(cacheKey); st != cache.StateStale {
		t.Fatalf("expected L2 entry to be STALE before disk 304 revalidation, got %v", st)
	}
	reqMaxAge0 := httptest.NewRequest(http.MethodGet, targetURL, nil)
	reqMaxAge0.Header.Set("Cache-Control", `private, max-age="0"`)
	recDiskReval := httptest.NewRecorder()
	env.handler.ServeHTTP(recDiskReval, reqMaxAge0)
	if recDiskReval.Code != 200 || recDiskReval.Header().Get("X-Cache") != "REVALIDATED" || !strings.Contains(recDiskReval.Body.String(), "第 107 集") {
		t.Fatalf("disk revalidation failed: code=%d xcache=%s body=%s", recDiskReval.Code, recDiskReval.Header().Get("X-Cache"), recDiskReval.Body.String())
	}
	if _, st := env.mem.Get(cacheKey); st != cache.StateFresh {
		t.Fatalf("expected L2 304 revalidation to promote entry to L1 fresh, got state=%v", st)
	}
	// Confirm L2 disk metadata itself was renewed to StateFresh (not stuck in StateStale).
	waitUntil(t, "L2 disk 304 TTL extension", func() bool {
		_, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateFresh
	})
	env.mem.Delete(cacheKey)
	recAfterDisk304 := httptest.NewRecorder()
	env.handler.ServeHTTP(recAfterDisk304, httptest.NewRequest(http.MethodGet, targetURL, nil))
	if recAfterDisk304.Code != 200 || recAfterDisk304.Header().Get("X-Cache") != "HIT-DISK" {
		t.Fatalf("expected fresh HIT-DISK after L2 304 renewal, got %d %s", recAfterDisk304.Code, recAfterDisk304.Header().Get("X-Cache"))
	}

	// 4. Upstream updates to v2; Cache-Control: no-cache returns REFRESH and overwrites canonical L1+L2 cache.
	mode.Store(2)
	recRefresh := httptest.NewRecorder()
	env.handler.ServeHTTP(recRefresh, reqReval)
	if recRefresh.Code != 200 || recRefresh.Header().Get("X-Cache") != "REFRESH" || !strings.Contains(recRefresh.Body.String(), "我叫孟三竖") {
		t.Fatalf("refresh failed: code=%d xcache=%s body=%s", recRefresh.Code, recRefresh.Header().Get("X-Cache"), recRefresh.Body.String())
	}
	recAfter := httptest.NewRecorder()
	env.handler.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, targetURL, nil))
	if recAfter.Code != 200 || recAfter.Header().Get("X-Cache") != "HIT" || !strings.Contains(recAfter.Body.String(), "我叫孟三竖") {
		t.Fatalf("expected canonical HIT with v2 after refresh, got code=%d xcache=%s body=%s", recAfter.Code, recAfter.Header().Get("X-Cache"), recAfter.Body.String())
	}
	waitUntil(t, "L2 disk v2 write", func() bool {
		e, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateFresh && e != nil && strings.Contains(string(e.Body), "我叫孟三竖")
	})
	env.mem.Delete(cacheKey)
	recDiskV2 := httptest.NewRecorder()
	env.handler.ServeHTTP(recDiskV2, httptest.NewRequest(http.MethodGet, targetURL, nil))
	if recDiskV2.Code != 200 || recDiskV2.Header().Get("X-Cache") != "HIT-DISK" || !strings.Contains(recDiskV2.Body.String(), "我叫孟三竖") {
		t.Fatalf("expected canonical L2 HIT-DISK with v2, got code=%d xcache=%s body=%s", recDiskV2.Code, recDiskV2.Header().Get("X-Cache"), recDiskV2.Body.String())
	}

	// 5. Upstream 503 during Cache-Control: no-cache must NOT silently return stale cached 200.
	mode.Store(3)
	recErr := httptest.NewRecorder()
	env.handler.ServeHTTP(recErr, reqReval)
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 error on upstream failure during no-cache, got code=%d xcache=%s body=%s", recErr.Code, recErr.Header().Get("X-Cache"), recErr.Body.String())
	}

	// 6. Upstream 404 during Cache-Control: no-cache purges stale L2 200 and does not resurrect it after negative TTL.
	mode.Store(6)
	recPurge404 := httptest.NewRecorder()
	env.handler.ServeHTTP(recPurge404, reqReval)
	if recPurge404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 during no-cache, got %d", recPurge404.Code)
	}
	waitUntil(t, "L2 disk purged on 404", func() bool {
		_, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateMiss
	})

	// 6b. Live L1 negative 404 + no-cache receiving 200 no-store must also purge the L1 404 entry.
	mode.Store(7)
	recNegNoStore := httptest.NewRecorder()
	env.handler.ServeHTTP(recNegNoStore, reqReval)
	if recNegNoStore.Code != http.StatusOK || recNegNoStore.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected 200 MISS replacing L1 404 on no-store, got %d %s", recNegNoStore.Code, recNegNoStore.Header().Get("X-Cache"))
	}
	if _, st := env.mem.Get(cacheKey); st != cache.StateMiss {
		t.Fatalf("expected L1 negative 404 purged after 200 no-store, got state=%v", st)
	}

	// 7. Re-seed v1 then return 200 Cache-Control: no-store -> must purge both L1 and L2 old 200.
	mode.Store(0)
	env.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, targetURL, nil))
	waitUntil(t, "L2 re-seeded before no-store", func() bool {
		_, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateFresh
	})
	mode.Store(7)
	recNoStore := httptest.NewRecorder()
	env.handler.ServeHTTP(recNoStore, reqReval)
	if recNoStore.Code != http.StatusOK || recNoStore.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected uncached 200 MISS on no-store, got %d %s", recNoStore.Code, recNoStore.Header().Get("X-Cache"))
	}
	if _, st := env.mem.Get(cacheKey); st != cache.StateMiss {
		t.Fatalf("expected L1 purged on no-store, got state=%v", st)
	}
	waitUntil(t, "L2 disk purged on no-store", func() bool {
		_, st, _ := env.disk.GetBytes(cacheKey)
		return st == cache.StateMiss
	})

	// 8. Negative 404 entry + Cache-Control: no-cache fetches live 200 once available without sending old ETag.
	mode.Store(4)
	negURL := "https://tmdb.thkss.com/3/tv/888888/season/1?api_key=k"
	rec404 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, negURL, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected initial 404, got %d", rec404.Code)
	}
	mode.Store(5)
	reqNegReval := httptest.NewRequest(http.MethodGet, negURL, nil)
	reqNegReval.Header.Set("Cache-Control", "no-cache")
	rec200 := httptest.NewRecorder()
	env.handler.ServeHTTP(rec200, reqNegReval)
	if rec200.Code != http.StatusOK || rec200.Header().Get("X-Cache") != "REFRESH" {
		t.Fatalf("expected 200 REFRESH replacing negative 404, got code=%d xcache=%s", rec200.Code, rec200.Header().Get("X-Cache"))
	}

	// 9. Last-Modified / If-Modified-Since 304 synchronous revalidation.
	lmURL := "https://tmdb.thkss.com/3/tv/777777/season/1?api_key=k"
	recLM1 := httptest.NewRecorder()
	env.handler.ServeHTTP(recLM1, httptest.NewRequest(http.MethodGet, lmURL, nil))
	if recLM1.Code != http.StatusOK || recLM1.Header().Get("Last-Modified") == "" {
		t.Fatalf("expected Last-Modified seed 200, got %d headers=%v", recLM1.Code, recLM1.Header())
	}
	reqLMReval := httptest.NewRequest(http.MethodGet, lmURL, nil)
	reqLMReval.Header.Set("Cache-Control", "no-cache")
	recLM2 := httptest.NewRecorder()
	env.handler.ServeHTTP(recLM2, reqLMReval)
	if recLM2.Code != http.StatusOK || recLM2.Header().Get("X-Cache") != "REVALIDATED" {
		t.Fatalf("expected Last-Modified 304 REVALIDATED, got %d %s", recLM2.Code, recLM2.Header().Get("X-Cache"))
	}

	// 10. Client-supplied If-None-Match is stripped when proxy cache has no validator.
	noValURL := "https://tmdb.thkss.com/3/tv/666666/season/1?api_key=k"
	env.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, noValURL, nil))
	reqSpoof := httptest.NewRequest(http.MethodGet, noValURL, nil)
	reqSpoof.Header.Set("Cache-Control", "no-cache")
	reqSpoof.Header.Set("If-None-Match", `"client-etag"`)
	reqSpoof.Header.Set("If-Modified-Since", "Mon, 15 Dec 2025 00:00:00 GMT")
	recSpoof := httptest.NewRecorder()
	env.handler.ServeHTTP(recSpoof, reqSpoof)
	if recSpoof.Code != http.StatusOK || recSpoof.Header().Get("X-Cache") != "REFRESH" {
		t.Fatalf("expected REFRESH with stripped client conditional headers, got %d %s", recSpoof.Code, recSpoof.Header().Get("X-Cache"))
	}

	if leakedHeader.Load() {
		t.Fatal("client Cache-Control/Pragma headers must be stripped before forwarding upstream")
	}

	// 11. Verify Prometheus /metrics exports revalidate counter and upstream 304 counter.
	recMetrics := httptest.NewRecorder()
	env.handler.ServeHTTP(recMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	metricsBody := recMetrics.Body.String()
	if !strings.Contains(metricsBody, `media_proxy_cache_total{provider="tmdb_api",result="revalidate"}`) {
		t.Fatalf("expected revalidate cache metric, got:\n%s", metricsBody)
	}
	if !strings.Contains(metricsBody, `media_proxy_upstream_304_total{provider="tmdb_api"} 3`) {
		t.Fatalf("expected 3 upstream 304s, got:\n%s", metricsBody)
	}
}

func TestCacheControlRevalidationSingleflightAndNetworkError(t *testing.T) {
	var hits atomic.Int32
	var release = make(chan struct{})
	var entered = make(chan struct{}, 1)

	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.UpstreamMaxRetries = 0
	}, map[string]http.HandlerFunc{
		router.ProviderTMDBAPI: func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"sf-v1"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"v":1}`))
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"sf-v2"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"v":2}`))
		},
	})
	defer env.cleanup()

	u := "https://tmdb.thkss.com/3/tv/12345/season/1?api_key=k"
	env.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, u, nil))

	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, u, nil)
			req.Header.Set("Cache-Control", "no-cache")
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "REFRESH" || rec.Body.String() != `{"v":2}` {
				t.Errorf("unexpected concurrent no-cache resp: code=%d xcache=%s body=%s", rec.Code, rec.Header().Get("X-Cache"), rec.Body.String())
			}
		}()
	}
	<-entered
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if hits.Load() != 2 {
		t.Fatalf("expected 6 concurrent no-cache requests to coalesce into 1 upstream call (total 2), got %d", hits.Load())
	}

	// Network error (closed upstream server) during no-cache must return 502, never stale 200.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL, _ := url.Parse(closedSrv.URL)
	closedSrv.Close()
	env.handler.clients[router.ProviderTMDBAPI] = upstream.NewClient(upstream.Options{
		Provider:       router.ProviderTMDBAPI,
		Origin:         closedURL,
		ConnectTimeout: 500 * time.Millisecond,
		HeaderTimeout:  500 * time.Millisecond,
		RequestTimeout: 1 * time.Second,
		MaxRetries:     0,
		Breaker:        upstream.NewBreaker(5, 30*time.Second),
		Metrics:        env.reg,
	})
	reqNetErr := httptest.NewRequest(http.MethodGet, u, nil)
	reqNetErr.Header.Set("Cache-Control", "no-cache")
	recNetErr := httptest.NewRecorder()
	env.handler.ServeHTTP(recNetErr, reqNetErr)
	if recNetErr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway on upstream network error during no-cache, got %d %s", recNetErr.Code, recNetErr.Body.String())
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
