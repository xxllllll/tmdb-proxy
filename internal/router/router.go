package router

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/xxllllll/tmdb-proxy/internal/config"
)

const (
	ProviderTMDBAPI     = "tmdb_api"
	ProviderTMDBImage   = "tmdb_image"
	ProviderTVDBAPI     = "tvdb_api"
	ProviderTVDBArtwork = "tvdb_artwork"
	ProviderTVDBLegacy  = "tvdb_legacy"
)

type Kind uint8

const (
	KindAPI Kind = iota
	KindImage
)

// Route describes the resolved upstream target and caching policy for a request.
type Route struct {
	Provider         string
	FallbackProvider string
	Kind             Kind
	UpstreamPath     string
	Cacheable        bool
	PublicMetadata   bool
	FreshTTL         time.Duration
	StaleTTL         time.Duration
	IsTMDBConfig     bool
}

// ParsedQuery holds single-pass sanitized, normalized, and redactable query views.
type ParsedQuery struct {
	UpstreamQuery  string
	SortedNoKey    string
	SortedWithKey  string
	HasAPIKey      bool
	HasLanguage    bool
	Sanitized      bool
	hasAPIKeyParam bool
}

// Match maps a single-domain request path to its upstream provider and cache tier.
func Match(method, path string, cfg config.Config) (Route, bool) {
	isGet := method == http.MethodGet
	isGetOrHead := isGet || method == http.MethodHead

	switch {
	case strings.HasPrefix(path, "/3/") || path == "/3" || strings.HasPrefix(path, "/4/") || path == "/4":
		private := isPrivateTMDBPath(path)
		fresh, stale := cfg.APITTL, cfg.APIStaleTTL
		if isShortTMDBPath(path) {
			fresh, stale = cfg.APIShortTTL, cfg.APIShortStaleTTL
		}
		return Route{
			Provider:       ProviderTMDBAPI,
			Kind:           KindAPI,
			UpstreamPath:   path,
			Cacheable:      isGet && !private,
			PublicMetadata: !private,
			FreshTTL:       fresh,
			StaleTTL:       stale,
			IsTMDBConfig:   path == "/3/configuration",
		}, true

	case strings.HasPrefix(path, "/t/p/"):
		return Route{
			Provider:       ProviderTMDBImage,
			Kind:           KindImage,
			UpstreamPath:   path,
			Cacheable:      isGetOrHead,
			PublicMetadata: true,
			FreshTTL:       cfg.ImageTTL,
			StaleTTL:       cfg.ImageStaleTTL,
		}, true

	case strings.HasPrefix(path, "/v4/") || path == "/v4":
		private := isPrivateTVDBPath(path)
		fresh, stale := cfg.APITTL, cfg.APIStaleTTL
		if isShortTVDBPath(path) {
			fresh, stale = cfg.APIShortTTL, cfg.APIShortStaleTTL
		}
		return Route{
			Provider:       ProviderTVDBAPI,
			Kind:           KindAPI,
			UpstreamPath:   path,
			Cacheable:      isGet && !private,
			PublicMetadata: !private,
			FreshTTL:       fresh,
			StaleTTL:       stale,
		}, true

	case strings.HasPrefix(path, "/banners/"):
		return Route{
			Provider:         ProviderTVDBArtwork,
			FallbackProvider: ProviderTVDBLegacy,
			Kind:             KindImage,
			UpstreamPath:     path,
			Cacheable:        isGetOrHead,
			PublicMetadata:   true,
			FreshTTL:         cfg.ImageTTL,
			StaleTTL:         cfg.ImageStaleTTL,
		}, true

	case strings.HasPrefix(path, "/tvdb-art/"):
		trimmed := strings.TrimPrefix(path, "/tvdb-art")
		return Route{
			Provider:       ProviderTVDBArtwork,
			Kind:           KindImage,
			UpstreamPath:   trimmed,
			Cacheable:      isGetOrHead,
			PublicMetadata: true,
			FreshTTL:       cfg.ImageTTL,
			StaleTTL:       cfg.ImageStaleTTL,
		}, true

	default:
		return Route{}, false
	}
}

func isPrivateTMDBPath(path string) bool {
	return strings.HasPrefix(path, "/3/account") ||
		strings.HasPrefix(path, "/4/account") ||
		strings.HasPrefix(path, "/3/authentication") ||
		strings.HasPrefix(path, "/4/auth") ||
		strings.HasPrefix(path, "/3/guest_session") ||
		strings.HasPrefix(path, "/4/list")
}

func isShortTMDBPath(path string) bool {
	return strings.HasPrefix(path, "/3/search/") ||
		strings.HasPrefix(path, "/3/trending/") ||
		strings.HasPrefix(path, "/3/discover/") ||
		strings.HasPrefix(path, "/3/changes") ||
		strings.HasPrefix(path, "/3/movie/now_playing") ||
		strings.HasPrefix(path, "/3/movie/upcoming") ||
		strings.HasPrefix(path, "/3/tv/airing_today") ||
		strings.HasPrefix(path, "/3/tv/on_the_air") ||
		strings.HasSuffix(path, "/changes")
}

func isPrivateTVDBPath(path string) bool {
	return path == "/v4/login" ||
		strings.HasPrefix(path, "/v4/user") ||
		strings.HasPrefix(path, "/v4/favorites")
}

func isShortTVDBPath(path string) bool {
	return strings.HasPrefix(path, "/v4/search") ||
		strings.HasPrefix(path, "/v4/updates")
}

type kvPair struct {
	key   string
	raw   string
	isKey bool
}

// ParseAndPrepareQuery parses rawQuery in a single pass without allocating a map,
// sanitizing api_key values and precomputing canonical sorted query strings for caching.
func ParseAndPrepareQuery(rawQuery string) ParsedQuery {
	if rawQuery == "" {
		return ParsedQuery{}
	}

	var stackBuf [8]kvPair
	pairs := stackBuf[:0]

	var pq ParsedQuery
	rest := rawQuery
	for rest != "" {
		var part string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			part = rest[:idx]
			rest = rest[idx+1:]
		} else {
			part = rest
			rest = ""
		}
		if part == "" {
			continue
		}

		rawKey := part
		rawVal := ""
		hasEq := false
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			rawKey = part[:eq]
			rawVal = part[eq+1:]
			hasEq = true
		}

		key := unescapeFast(rawKey)
		seg := part
		isAPIKey := key == "api_key"
		if key == "language" {
			pq.HasLanguage = true
		}

		if isAPIKey {
			pq.hasAPIKeyParam = true
			if isCleanASCIIValue(rawVal) {
				pq.HasAPIKey = true
			} else if rawVal != "" {
				decoded := unescapeFast(rawVal)
				cleaned := stripInvisibleAndSpace(decoded)
				if cleaned != decoded {
					pq.Sanitized = true
					seg = "api_key=" + url.QueryEscape(cleaned)
				}
				if cleaned != "" {
					pq.HasAPIKey = true
				}
			} else if !hasEq {
				seg = "api_key="
			}
		}

		pairs = append(pairs, kvPair{
			key:   key,
			raw:   seg,
			isKey: isAPIKey,
		})
	}

	if len(pairs) == 0 {
		pq.UpstreamQuery = rawQuery
		return pq
	}

	if !pq.Sanitized {
		pq.UpstreamQuery = rawQuery
	} else {
		pq.UpstreamQuery = joinPairs(pairs, false)
	}

	// Fast path for a single parameter: already sorted.
	if len(pairs) == 1 {
		pq.SortedWithKey = pairs[0].raw
		if !pairs[0].isKey {
			pq.SortedNoKey = pairs[0].raw
		}
		return pq
	}

	sortPairs(pairs)
	if !pq.hasAPIKeyParam {
		sorted := joinPairs(pairs, false)
		pq.SortedWithKey = sorted
		pq.SortedNoKey = sorted
	} else {
		pq.SortedWithKey = joinPairs(pairs, false)
		pq.SortedNoKey = joinPairs(pairs, true)
	}

	return pq
}

// Redacted returns UpstreamQuery with api_key values masked as REDACTED for logs.
func (pq ParsedQuery) Redacted() string {
	if !pq.hasAPIKeyParam {
		return pq.UpstreamQuery
	}
	var b strings.Builder
	b.Grow(len(pq.UpstreamQuery))

	rest := pq.UpstreamQuery
	first := true
	for rest != "" {
		var part string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			part = rest[:idx]
			rest = rest[idx+1:]
		} else {
			part = rest
			rest = ""
		}
		if part == "" {
			continue
		}
		if !first {
			b.WriteByte('&')
		}
		first = false

		rawKey := part
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			rawKey = part[:eq]
		}
		if unescapeFast(rawKey) == "api_key" {
			b.WriteString("api_key=REDACTED")
		} else {
			b.WriteString(part)
		}
	}
	return b.String()
}

func sortPairs(pairs []kvPair) {
	if len(pairs) <= 12 {
		for i := 1; i < len(pairs); i++ {
			cur := pairs[i]
			j := i - 1
			for j >= 0 && pairLess(cur, pairs[j]) {
				pairs[j+1] = pairs[j]
				j--
			}
			pairs[j+1] = cur
		}
		return
	}
	sort.Slice(pairs, func(i, j int) bool {
		return pairLess(pairs[i], pairs[j])
	})
}

func pairLess(a, b kvPair) bool {
	if a.key != b.key {
		return a.key < b.key
	}
	return a.raw < b.raw
}

func joinPairs(pairs []kvPair, skipAPIKey bool) string {
	totalLen := 0
	count := 0
	for _, p := range pairs {
		if skipAPIKey && p.isKey {
			continue
		}
		totalLen += len(p.raw)
		count++
	}
	if count == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(totalLen + count - 1)
	first := true
	for _, p := range pairs {
		if skipAPIKey && p.isKey {
			continue
		}
		if !first {
			b.WriteByte('&')
		}
		first = false
		b.WriteString(p.raw)
	}
	return b.String()
}

func unescapeFast(s string) string {
	if strings.IndexByte(s, '%') < 0 && strings.IndexByte(s, '+') < 0 {
		return s
	}
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return s
}

func isCleanASCIIValue(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x21 || c > 0x7E || c == '%' || c == '+' {
			return false
		}
	}
	return true
}

// SanitizeQuery strips zero-width format characters and whitespace from api_key values.
func SanitizeQuery(rawQuery string) (string, bool) {
	pq := ParseAndPrepareQuery(rawQuery)
	return pq.UpstreamQuery, pq.Sanitized
}

func stripInvisibleAndSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// RedactQuery masks api_key values before writing paths to logs.
func RedactQuery(rawQuery string) string {
	return ParseAndPrepareQuery(rawQuery).Redacted()
}

// BuildCacheKey returns a canonical cache key and whether this request is eligible to read/write cache.
func BuildCacheKey(r *http.Request, route Route, pq ParsedQuery, sharePublic bool) (string, bool) {
	if !route.Cacheable {
		return "", false
	}

	if route.Kind == KindImage {
		if pq.SortedWithKey == "" {
			return route.Provider + ":" + route.UpstreamPath, true
		}
		return route.Provider + ":" + route.UpstreamPath + "?" + pq.SortedWithKey, true
	}

	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	hasCred := pq.HasAPIKey || auth != ""

	share := route.PublicMetadata && sharePublic
	if share && !hasCred {
		// Do not serve shared cached API payloads to unauthenticated callers; let upstream decide (401).
		return "", false
	}

	var encoded string
	if share {
		encoded = pq.SortedNoKey
	} else {
		encoded = pq.SortedWithKey
	}

	var authHash string
	if !share && auth != "" {
		authHash = shortHash(auth)
	}

	var lang string
	if !pq.HasLanguage {
		lang = primaryLanguage(r.Header.Get("Accept-Language"))
	}

	var b strings.Builder
	b.Grow(len(route.Provider) + 1 + len(route.UpstreamPath) + len(encoded) + len(authHash) + len(lang) + 16)
	b.WriteString(route.Provider)
	b.WriteByte(':')
	b.WriteString(route.UpstreamPath)

	if encoded != "" {
		b.WriteByte('?')
		b.WriteString(encoded)
	}
	if authHash != "" {
		b.WriteString("|auth=")
		b.WriteString(authHash)
	}
	if lang != "" {
		b.WriteString("|lang=")
		b.WriteString(lang)
	}

	return b.String(), true
}

func primaryLanguage(header string) string {
	if header == "" {
		return ""
	}
	first := header
	if idx := strings.IndexByte(first, ','); idx >= 0 {
		first = first[:idx]
	}
	if idx := strings.IndexByte(first, ';'); idx >= 0 {
		first = first[:idx]
	}
	return strings.ToLower(strings.TrimSpace(first))
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}
