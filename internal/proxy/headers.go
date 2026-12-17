package proxy

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xxllllll/tmdb-proxy/internal/cache"
)

var (
	reqIDPrefix [16]byte
	reqIDSeq    atomic.Uint64
)

func init() {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	hex.Encode(reqIDPrefix[:], raw[:])
}

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

var strippedRequestHeaders = map[string]struct{}{
	"Host":                {},
	"Cookie":              {},
	"Accept-Encoding":     {},
	"Cache-Control":       {},
	"Pragma":              {},
	"If-None-Match":       {},
	"If-Modified-Since":   {},
	"If-Match":            {},
	"If-Unmodified-Since": {},
	"If-Range":            {},
	"X-Forwarded-For":     {},
	"X-Forwarded-Host":    {},
	"X-Forwarded-Proto":   {},
	"X-Real-Ip":           {},
}

var cachedManagedResponseHeaders = map[string]struct{}{
	"Age":              {},
	"Cache-Control":    {},
	"Content-Encoding": {},
	"Content-Length":   {},
	"Warning":          {},
	"X-Cache":          {},
}

func SetCORS(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Cache-Control, X-Request-Id")
}

func RequestID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get("X-Request-Id")); id != "" {
		return id
	}
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], reqIDSeq.Add(1))
	var buf [32]byte
	copy(buf[:16], reqIDPrefix[:])
	hex.Encode(buf[16:], seqBytes[:])
	return string(buf[:])
}

// BuildUpstreamHeaders forwards client headers while stripping hop-by-hop and proxy-only headers.
func BuildUpstreamHeaders(src http.Header, isAPI bool) http.Header {
	dst := make(http.Header, len(src)+2)
	extraHop := connectionTokens(src)

	for k, vals := range src {
		ck := http.CanonicalHeaderKey(k)
		if _, skip := hopByHopHeaders[ck]; skip {
			continue
		}
		if _, skip := extraHop[ck]; skip {
			continue
		}
		if _, skip := strippedRequestHeaders[ck]; skip {
			continue
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		dst[ck] = copied
	}

	if dst.Get("User-Agent") == "" {
		dst.Set("User-Agent", "media-proxy/2.0")
	}
	if isAPI {
		// Always negotiate gzip with API upstreams so responses can be cached compressed.
		dst.Set("Accept-Encoding", "gzip")
		if dst.Get("Accept") == "" {
			dst.Set("Accept", "application/json")
		}
	}
	return dst
}

// CopyResponseHeaders copies upstream headers to the downstream response.
func CopyResponseHeaders(dst, src http.Header, managedCacheHeaders bool) {
	extraHop := connectionTokens(src)
	for k, vals := range src {
		ck := http.CanonicalHeaderKey(k)
		if _, skip := hopByHopHeaders[ck]; skip {
			continue
		}
		if _, skip := extraHop[ck]; skip {
			continue
		}
		if strings.HasPrefix(ck, "Access-Control-") || ck == "Set-Cookie" {
			continue
		}
		if managedCacheHeaders {
			if _, skip := cachedManagedResponseHeaders[ck]; skip {
				continue
			}
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		dst[ck] = copied
	}
}

// SetCacheHeaders writes X-Cache, Age, Cache-Control, and optional Warning headers.
func SetCacheHeaders(w http.ResponseWriter, meta cache.Meta, xCache string, isImage bool, now time.Time) {
	h := w.Header()
	h.Set("X-Cache", xCache)
	h.Set("Age", strconv.FormatInt(meta.AgeSeconds(now), 10))
	if meta.ContentType != "" {
		h.Set("Content-Type", meta.ContentType)
	}
	if meta.ETag != "" {
		h.Set("ETag", meta.ETag)
	}
	if meta.LastModified != "" {
		h.Set("Last-Modified", meta.LastModified)
	}

	if xCache == "STALE" {
		h.Set("Cache-Control", "public, max-age=0")
		h.Set("Warning", `110 - "Response is stale"`)
		return
	}

	rem := meta.RemainingSeconds(now)
	if isImage && meta.Status == http.StatusOK {
		h.Set("Cache-Control", fmt.Sprintf("public, max-age=%d, immutable", rem))
		return
	}
	h.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", rem))
}

func AcceptsGzip(r *http.Request) bool {
	ae := strings.ToLower(r.Header.Get("Accept-Encoding"))
	return strings.Contains(ae, "gzip")
}

func UpstreamForbidsSharedCache(cc string) bool {
	if cc == "" {
		return false
	}
	lower := strings.ToLower(cc)
	return strings.Contains(lower, "no-store") || strings.Contains(lower, "private")
}

// ClientRequestsRevalidation reports whether the client sent RFC 9111 Cache-Control
// directives (no-cache or max-age=0) requesting synchronous origin revalidation.
func ClientRequestsRevalidation(r *http.Request) bool {
	for _, hdr := range r.Header.Values("Cache-Control") {
		for _, part := range splitHeaderDirectives(hdr) {
			name, val, hasVal := strings.Cut(part, "=")
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "no-cache" {
				return true
			}
			if name == "max-age" && hasVal {
				v := strings.Trim(strings.TrimSpace(val), `"`)
				if v == "0" {
					return true
				}
			}
		}
	}
	return false
}

func splitHeaderDirectives(s string) []string {
	var parts []string
	start := 0
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuote {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == ',' && !inQuote {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func ClientOrigin(r *http.Request) string {
	scheme := "https"
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		if idx := strings.IndexByte(proto, ','); idx >= 0 {
			proto = strings.TrimSpace(proto[:idx])
		}
		scheme = proto
	} else if r.TLS == nil {
		scheme = "http"
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func connectionTokens(h http.Header) map[string]struct{} {
	var tokens map[string]struct{}
	for _, v := range h.Values("Connection") {
		for _, part := range strings.Split(v, ",") {
			t := strings.TrimSpace(part)
			if t == "" {
				continue
			}
			if tokens == nil {
				tokens = make(map[string]struct{})
			}
			tokens[http.CanonicalHeaderKey(t)] = struct{}{}
		}
	}
	return tokens
}
