package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xxllllll/tmdb-proxy/internal/config"
)

func TestMatchSingleDomainRoutes(t *testing.T) {
	cfg := config.Default()

	tests := []struct {
		method   string
		path     string
		ok       bool
		provider string
		fallback string
		kind     Kind
		upPath   string
		cache    bool
		shortTTL bool
		isConfig bool
	}{
		{http.MethodGet, "/3/movie/550", true, ProviderTMDBAPI, "", KindAPI, "/3/movie/550", true, false, false},
		{http.MethodGet, "/3/configuration", true, ProviderTMDBAPI, "", KindAPI, "/3/configuration", true, false, true},
		{http.MethodGet, "/3/search/movie", true, ProviderTMDBAPI, "", KindAPI, "/3/search/movie", true, true, false},
		{http.MethodGet, "/3/account/1/lists", true, ProviderTMDBAPI, "", KindAPI, "/3/account/1/lists", false, false, false},
		{http.MethodGet, "/4/list/123", true, ProviderTMDBAPI, "", KindAPI, "/4/list/123", false, false, false},
		{http.MethodGet, "/4/movie/550", true, ProviderTMDBAPI, "", KindAPI, "/4/movie/550", true, false, false},
		{http.MethodGet, "/t/p/original/abc.jpg", true, ProviderTMDBImage, "", KindImage, "/t/p/original/abc.jpg", true, false, false},
		{http.MethodHead, "/t/p/w500/abc.jpg", true, ProviderTMDBImage, "", KindImage, "/t/p/w500/abc.jpg", true, false, false},
		{http.MethodPost, "/v4/login", true, ProviderTVDBAPI, "", KindAPI, "/v4/login", false, false, false},
		{http.MethodGet, "/v4/series/123/extended", true, ProviderTVDBAPI, "", KindAPI, "/v4/series/123/extended", true, false, false},
		{http.MethodGet, "/v4/updates", true, ProviderTVDBAPI, "", KindAPI, "/v4/updates", true, true, false},
		{http.MethodGet, "/v4/user", true, ProviderTVDBAPI, "", KindAPI, "/v4/user", false, false, false},
		{http.MethodGet, "/banners/v4/series/1.jpg", true, ProviderTVDBArtwork, ProviderTVDBLegacy, KindImage, "/banners/v4/series/1.jpg", true, false, false},
		{http.MethodGet, "/tvdb-art/v4/series/1.jpg", true, ProviderTVDBArtwork, "", KindImage, "/v4/series/1.jpg", true, false, false},
		{http.MethodGet, "/unknown/path", false, "", "", KindAPI, "", false, false, false},
	}

	for _, tc := range tests {
		rt, ok := Match(tc.method, tc.path, cfg)
		if ok != tc.ok {
			t.Fatalf("Match(%s %s) ok=%v, want %v", tc.method, tc.path, ok, tc.ok)
		}
		if !ok {
			continue
		}
		if rt.Provider != tc.provider || rt.FallbackProvider != tc.fallback || rt.Kind != tc.kind || rt.UpstreamPath != tc.upPath || rt.Cacheable != tc.cache || rt.IsTMDBConfig != tc.isConfig {
			t.Fatalf("Match(%s %s) = %+v, unexpected fields", tc.method, tc.path, rt)
		}
		if tc.kind == KindAPI {
			wantTTL := cfg.APITTL
			if tc.shortTTL {
				wantTTL = cfg.APIShortTTL
			}
			if rt.FreshTTL != wantTTL {
				t.Fatalf("Match(%s %s) FreshTTL=%v, want %v", tc.method, tc.path, rt.FreshTTL, wantTTL)
			}
		}
	}
}

func TestSanitizeAndRedactQuery(t *testing.T) {
	raw := "api_key=%E2%80%8Babc%20123&language=zh-CN"
	cleaned, changed := SanitizeQuery(raw)
	if !changed {
		t.Fatal("expected api_key to be sanitized")
	}
	if cleaned != "api_key=abc123&language=zh-CN" {
		t.Fatalf("unexpected cleaned query: %s", cleaned)
	}
	redacted := RedactQuery(cleaned)
	if redacted != "api_key=REDACTED&language=zh-CN" {
		t.Fatalf("unexpected redacted query: %s", redacted)
	}

	// Clean query without api_key stays untouched.
	pq := ParseAndPrepareQuery("page=2&language=zh-CN")
	if pq.Sanitized || pq.HasAPIKey || !pq.HasLanguage {
		t.Fatalf("unexpected parsed query: %+v", pq)
	}
	if pq.UpstreamQuery != "page=2&language=zh-CN" || pq.Redacted() != "page=2&language=zh-CN" {
		t.Fatalf("unexpected upstream/redacted query: %q / %q", pq.UpstreamQuery, pq.Redacted())
	}
	if pq.SortedNoKey != "language=zh-CN&page=2" || pq.SortedWithKey != "language=zh-CN&page=2" {
		t.Fatalf("unexpected sorted query: %q / %q", pq.SortedNoKey, pq.SortedWithKey)
	}

	// Empty query fast path.
	empty := ParseAndPrepareQuery("")
	if empty.UpstreamQuery != "" || empty.SortedNoKey != "" || empty.Redacted() != "" {
		t.Fatalf("unexpected empty query: %+v", empty)
	}
}

func TestBuildCacheKeyNormalizationAndSharing(t *testing.T) {
	cfg := config.Default()
	rt, _ := Match(http.MethodGet, "/3/tv/100", cfg)

	// Different query param ordering and different api_key produce identical key when sharePublic=true.
	r1 := httptest.NewRequest(http.MethodGet, "/3/tv/100?language=zh-CN&append_to_response=credits&api_key=keyA", nil)
	r2 := httptest.NewRequest(http.MethodGet, "/3/tv/100?api_key=keyB&append_to_response=credits&language=zh-CN", nil)

	pq1 := ParseAndPrepareQuery(r1.URL.RawQuery)
	pq2 := ParseAndPrepareQuery(r2.URL.RawQuery)

	k1, ok1 := BuildCacheKey(r1, rt, pq1, true)
	k2, ok2 := BuildCacheKey(r2, rt, pq2, true)
	if !ok1 || !ok2 || k1 != k2 {
		t.Fatalf("expected shared identical key, got (%q,%v) vs (%q,%v)", k1, ok1, k2, ok2)
	}

	// Unauthenticated public API request must NOT hit shared cache.
	rNoCred := httptest.NewRequest(http.MethodGet, "/3/tv/100?language=zh-CN", nil)
	if _, ok := BuildCacheKey(rNoCred, rt, ParseAndPrepareQuery(rNoCred.URL.RawQuery), true); ok {
		t.Fatal("expected unauthenticated API request to bypass shared cache")
	}

	// When sharePublic=false, different credentials produce different keys.
	k1Priv, _ := BuildCacheKey(r1, rt, pq1, false)
	k2Priv, _ := BuildCacheKey(r2, rt, pq2, false)
	if k1Priv == k2Priv {
		t.Fatalf("expected isolated keys when sharePublic=false, both were %q", k1Priv)
	}

	// TVDB Bearer token rotation still shares key when sharePublic=true.
	tvRt, _ := Match(http.MethodGet, "/v4/series/42", cfg)
	t1 := httptest.NewRequest(http.MethodGet, "/v4/series/42", nil)
	t1.Header.Set("Authorization", "Bearer jwt-month-1")
	t2 := httptest.NewRequest(http.MethodGet, "/v4/series/42", nil)
	t2.Header.Set("Authorization", "Bearer jwt-month-2")
	tk1, tok1 := BuildCacheKey(t1, tvRt, ParseAndPrepareQuery(""), true)
	tk2, tok2 := BuildCacheKey(t2, tvRt, ParseAndPrepareQuery(""), true)
	if !tok1 || !tok2 || tk1 != tk2 {
		t.Fatalf("expected TVDB shared key across JWT rotation, got (%q,%v) vs (%q,%v)", tk1, tok1, tk2, tok2)
	}
}
