package metrics

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

// Snapshot holds point-in-time gauge values supplied when /metrics is scraped.
type Snapshot struct {
	MemEntries   int
	MemBytes     int64
	DiskEntries  int64
	DiskBytes    int64
	CircuitState map[string]int // 0=closed, 1=half-open, 2=open
}

var builtinProviders = []string{
	"tmdb_api",
	"tmdb_image",
	"tvdb_api",
	"tvdb_artwork",
	"tvdb_legacy",
}

type providerCounters struct {
	provider string

	req2xx   atomic.Int64
	req3xx   atomic.Int64
	req4xx   atomic.Int64
	req5xx   atomic.Int64
	reqOther atomic.Int64

	cacheMemHit      atomic.Int64
	cacheDiskHit     atomic.Int64
	cacheStale       atomic.Int64
	cacheRevalidate  atomic.Int64
	cacheMiss        atomic.Int64
	cacheNegativeHit atomic.Int64
	cacheBypass      atomic.Int64

	sfShared        atomic.Int64
	upReq           atomic.Int64
	upRetry         atomic.Int64
	upErr           atomic.Int64
	up304           atomic.Int64
	up429           atomic.Int64
	up5xx           atomic.Int64
	circuitOpen     atomic.Int64
	circuitRejected atomic.Int64
}

// Registry tracks allocation-free atomic counters for built-in providers and renders Prometheus text format.
type Registry struct {
	known map[string]*providerCounters // read-only after construction: lock-free, 0-alloc lookups
	extra sync.Map                     // fallback for ad-hoc/test provider names
}

func New() *Registry {
	known := make(map[string]*providerCounters, len(builtinProviders))
	for _, p := range builtinProviders {
		known[p] = &providerCounters{provider: p}
	}
	return &Registry{known: known}
}

func (r *Registry) get(provider string) *providerCounters {
	if c, ok := r.known[provider]; ok {
		return c
	}
	if v, ok := r.extra.Load(provider); ok {
		return v.(*providerCounters)
	}
	c := &providerCounters{provider: provider}
	actual, _ := r.extra.LoadOrStore(provider, c)
	return actual.(*providerCounters)
}

func (r *Registry) IncRequest(provider string, status int) {
	c := r.get(provider)
	switch status / 100 {
	case 2:
		c.req2xx.Add(1)
	case 3:
		c.req3xx.Add(1)
	case 4:
		c.req4xx.Add(1)
	case 5:
		c.req5xx.Add(1)
	default:
		c.reqOther.Add(1)
	}
}

func (r *Registry) IncCache(provider, result string) {
	c := r.get(provider)
	switch result {
	case "mem_hit":
		c.cacheMemHit.Add(1)
	case "disk_hit":
		c.cacheDiskHit.Add(1)
	case "stale":
		c.cacheStale.Add(1)
	case "revalidate":
		c.cacheRevalidate.Add(1)
	case "miss":
		c.cacheMiss.Add(1)
	case "negative_hit":
		c.cacheNegativeHit.Add(1)
	case "bypass":
		c.cacheBypass.Add(1)
	}
}

func (r *Registry) IncSingleflightShared(provider string) {
	r.get(provider).sfShared.Add(1)
}

func (r *Registry) IncUpstreamRequest(provider string) {
	r.get(provider).upReq.Add(1)
}

func (r *Registry) IncUpstreamRetry(provider string) {
	r.get(provider).upRetry.Add(1)
}

func (r *Registry) IncUpstreamError(provider string) {
	r.get(provider).upErr.Add(1)
}

func (r *Registry) IncUpstream304(provider string) {
	r.get(provider).up304.Add(1)
}

func (r *Registry) IncUpstream429(provider string) {
	r.get(provider).up429.Add(1)
}

func (r *Registry) IncUpstream5xx(provider string) {
	r.get(provider).up5xx.Add(1)
}

func (r *Registry) IncCircuitOpen(provider string) {
	r.get(provider).circuitOpen.Add(1)
}

func (r *Registry) IncCircuitRejected(provider string) {
	r.get(provider).circuitRejected.Add(1)
}

func (r *Registry) allProviders() []*providerCounters {
	list := make([]*providerCounters, 0, len(r.known))
	for _, c := range r.known {
		list = append(list, c)
	}
	r.extra.Range(func(_, v any) bool {
		list = append(list, v.(*providerCounters))
		return true
	})
	sort.Slice(list, func(i, j int) bool {
		return list[i].provider < list[j].provider
	})
	return list
}

// WritePrometheus writes all non-zero counters and current gauges in Prometheus text format 0.0.4.
func (r *Registry) WritePrometheus(w io.Writer, snap Snapshot) {
	providers := r.allProviders()

	writeSeries := func(metricName string, emit func(p *providerCounters, add func(labels string, v int64))) {
		type row struct {
			labels string
			val    int64
		}
		var rows []row
		for _, p := range providers {
			emit(p, func(labels string, v int64) {
				if v > 0 {
					rows = append(rows, row{labels: labels, val: v})
				}
			})
		}
		if len(rows) == 0 {
			return
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].labels < rows[j].labels })
		fmt.Fprintf(w, "# TYPE %s counter\n", metricName)
		for _, r := range rows {
			fmt.Fprintf(w, "%s{%s} %d\n", metricName, r.labels, r.val)
		}
	}

	writeSeries("media_proxy_cache_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q,result="bypass"`, p.provider), p.cacheBypass.Load())
		add(fmt.Sprintf(`provider=%q,result="disk_hit"`, p.provider), p.cacheDiskHit.Load())
		add(fmt.Sprintf(`provider=%q,result="mem_hit"`, p.provider), p.cacheMemHit.Load())
		add(fmt.Sprintf(`provider=%q,result="miss"`, p.provider), p.cacheMiss.Load())
		add(fmt.Sprintf(`provider=%q,result="negative_hit"`, p.provider), p.cacheNegativeHit.Load())
		add(fmt.Sprintf(`provider=%q,result="revalidate"`, p.provider), p.cacheRevalidate.Load())
		add(fmt.Sprintf(`provider=%q,result="stale"`, p.provider), p.cacheStale.Load())
	})
	writeSeries("media_proxy_circuit_open_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.circuitOpen.Load())
	})
	writeSeries("media_proxy_circuit_rejected_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.circuitRejected.Load())
	})
	writeSeries("media_proxy_requests_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q,status_class="2xx"`, p.provider), p.req2xx.Load())
		add(fmt.Sprintf(`provider=%q,status_class="3xx"`, p.provider), p.req3xx.Load())
		add(fmt.Sprintf(`provider=%q,status_class="4xx"`, p.provider), p.req4xx.Load())
		add(fmt.Sprintf(`provider=%q,status_class="5xx"`, p.provider), p.req5xx.Load())
		add(fmt.Sprintf(`provider=%q,status_class="other"`, p.provider), p.reqOther.Load())
	})
	writeSeries("media_proxy_singleflight_shared_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.sfShared.Load())
	})
	writeSeries("media_proxy_upstream_304_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.up304.Load())
	})
	writeSeries("media_proxy_upstream_429_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.up429.Load())
	})
	writeSeries("media_proxy_upstream_5xx_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.up5xx.Load())
	})
	writeSeries("media_proxy_upstream_errors_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.upErr.Load())
	})
	writeSeries("media_proxy_upstream_requests_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.upReq.Load())
	})
	writeSeries("media_proxy_upstream_retries_total", func(p *providerCounters, add func(string, int64)) {
		add(fmt.Sprintf(`provider=%q`, p.provider), p.upRetry.Load())
	})

	fmt.Fprintf(w, "# TYPE media_proxy_cache_mem_entries gauge\nmedia_proxy_cache_mem_entries %d\n", snap.MemEntries)
	fmt.Fprintf(w, "# TYPE media_proxy_cache_mem_bytes gauge\nmedia_proxy_cache_mem_bytes %d\n", snap.MemBytes)
	fmt.Fprintf(w, "# TYPE media_proxy_cache_disk_entries gauge\nmedia_proxy_cache_disk_entries %d\n", snap.DiskEntries)
	fmt.Fprintf(w, "# TYPE media_proxy_cache_disk_bytes gauge\nmedia_proxy_cache_disk_bytes %d\n", snap.DiskBytes)

	if len(snap.CircuitState) > 0 {
		fmt.Fprintln(w, "# TYPE media_proxy_circuit_state gauge")
		names := make([]string, 0, len(snap.CircuitState))
		for p := range snap.CircuitState {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			fmt.Fprintf(w, "media_proxy_circuit_state{provider=%q} %d\n", p, snap.CircuitState[p])
		}
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(w, "# TYPE media_proxy_go_goroutines gauge\nmedia_proxy_go_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(w, "# TYPE media_proxy_go_mem_alloc_bytes gauge\nmedia_proxy_go_mem_alloc_bytes %d\n", ms.Alloc)
	fmt.Fprintf(w, "# TYPE media_proxy_go_mem_sys_bytes gauge\nmedia_proxy_go_mem_sys_bytes %d\n", ms.Sys)
}
