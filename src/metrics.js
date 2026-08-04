// 极简 Prometheus 文本格式计数指标，供 /metrics 端点输出。

const counters = {
	requests_total: 0,
	cache_hit_total: 0,
	cache_stale_total: 0,
	cache_miss_total: 0,
	cache_negative_total: 0,
	upstream_requests_total: 0,
	upstream_retries_total: 0,
	upstream_errors_total: 0,
	upstream_429_total: 0,
	upstream_5xx_total: 0,
	circuit_open_total: 0,
	circuit_rejected_total: 0,
};

function inc(name, by = 1) {
	counters[name] = (counters[name] ?? 0) + by;
}

function snapshot() {
	return { ...counters };
}

function formatMetrics(extra = {}) {
	const merged = { ...counters, ...extra };
	const lines = [];
	for (const [name, value] of Object.entries(merged)) {
		// 字符串值（如断路器状态）原样输出，数值做 0 兜底
		const rendered = typeof value === "string" ? value : Number(value) || 0;
		lines.push(`tmdb_proxy_${name} ${rendered}`);
	}
	return lines.join("\n") + "\n";
}

module.exports = { inc, snapshot, formatMetrics };
