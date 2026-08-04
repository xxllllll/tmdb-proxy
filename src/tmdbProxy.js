const { logLine } = require("./log");
const {
	URL_BASE_FOR_RELATIVE,
	setCorsHeaders,
	setCacheHeaders,
	sendJson,
	sendUpstreamBody,
	getRequestId,
	getHeaderValue,
	sanitizeUrlSearchParams,
	redactUrlForLog,
	buildCacheKey,
	buildUpstreamHeaders,
	isImagePath,
	isCacheableRequest,
	copyUpstreamHeaders,
	formatErrorForLog,
} = require("./httputil");
const { TtlCache } = require("./cache");
const {
	UpstreamClient,
	UpstreamError,
	CircuitBreaker,
	collectBody,
	decompressBody,
	parseResponseBody,
	drainResponse,
} = require("./upstream");
const { inc, formatMetrics } = require("./metrics");

const DEFAULT_TMDB_API_BASE_URL = "https://api.themoviedb.org";
const DEFAULT_TMDB_IMAGE_BASE_URL = "https://image.tmdb.org";
const DEFAULT_CACHE_DURATION_MS = 10 * 60 * 1000;
const DEFAULT_MAX_CACHE_SIZE = 1000;
const DEFAULT_MAX_CACHE_BODY_BYTES = 1024 * 1024;

function toPositiveInteger(value, fallback) {
	const parsed = Number.parseInt(String(value ?? ""), 10);
	return Number.isFinite(parsed) && parsed > 0 ? parsed : fallback;
}

function toRatio(value, fallback) {
	const parsed = Number.parseFloat(String(value ?? ""));
	if (!Number.isFinite(parsed)) return fallback;
	if (parsed < 0) return 0;
	if (parsed > 1) return 1;
	return parsed;
}

function parseBaseUrl(value, name) {
	try {
		return new URL(value);
	} catch (error) {
		throw new Error(`Invalid ${name}: ${value}`, { cause: error });
	}
}

function hitRatio() {
	const { snapshot } = require("./metrics");
	const counts = snapshot();
	const hits = counts.cache_hit_total + counts.cache_stale_total;
	const total = hits + counts.cache_miss_total;
	if (total === 0) return 0;
	return Number((hits / total).toFixed(4));
}

function createTmdbProxyHandler(options = {}) {
	const tmdbApiBaseUrl =
		options.tmdbApiBaseUrl ||
		process.env.TMDB_API_BASE_URL ||
		DEFAULT_TMDB_API_BASE_URL;
	const tmdbImageBaseUrl =
		options.tmdbImageBaseUrl ||
		process.env.TMDB_IMAGE_BASE_URL ||
		DEFAULT_TMDB_IMAGE_BASE_URL;

	// 启动时校验上游 URL，非法配置 fail-fast，而不是等首个请求才在 new URL() 处抛错
	const tmdbApiUpstreamUrl = parseBaseUrl(tmdbApiBaseUrl, "TMDB_API_BASE_URL");
	const tmdbImageUpstreamUrl = parseBaseUrl(
		tmdbImageBaseUrl,
		"TMDB_IMAGE_BASE_URL",
	);

	const forwardAllHeaders =
		typeof options.forwardAllHeaders === "boolean"
			? options.forwardAllHeaders
			: process.env.UPSTREAM_FORWARD_ALL_HEADERS === "true";

	const upstreamKeepAlive =
		typeof options.upstreamKeepAlive === "boolean"
			? options.upstreamKeepAlive
			: process.env.UPSTREAM_KEEP_ALIVE === "true";

	const upstreamConnectTimeoutMs =
		options.connectTimeoutMs ??
		toPositiveInteger(process.env.UPSTREAM_CONNECT_TIMEOUT_MS, 5000);
	const upstreamInactivityTimeoutMs =
		options.inactivityTimeoutMs ??
		toPositiveInteger(process.env.UPSTREAM_INACTIVITY_TIMEOUT_MS, 10000);
	const upstreamMaxRetries =
		options.upstreamMaxRetries ??
		toPositiveInteger(process.env.UPSTREAM_MAX_RETRIES, 1);
	const upstreamRetryDelayMs =
		options.retryDelayMs ??
		toPositiveInteger(process.env.UPSTREAM_RETRY_DELAY_MS, 50);
	const upstreamBreakerThreshold =
		options.circuitBreakerThreshold ??
		toPositiveInteger(process.env.UPSTREAM_CIRCUIT_BREAKER_THRESHOLD, 5);
	const upstreamBreakerResetMs =
		options.circuitBreakerResetMs ??
		toPositiveInteger(process.env.UPSTREAM_CIRCUIT_BREAKER_RESET_MS, 30000);
	const upstreamMaxBodyBytes =
		options.upstreamMaxBodyBytes ??
		toPositiveInteger(process.env.UPSTREAM_MAX_BODY_BYTES, 16 * 1024 * 1024);

	const cacheDurationMs = toPositiveInteger(
		process.env.CACHE_DURATION_MS,
		DEFAULT_CACHE_DURATION_MS,
	);
	const maxCacheSize = toPositiveInteger(
		process.env.MAX_CACHE_SIZE,
		DEFAULT_MAX_CACHE_SIZE,
	);
	const maxCacheBodyBytes = toPositiveInteger(
		process.env.MAX_CACHE_BODY_BYTES,
		DEFAULT_MAX_CACHE_BODY_BYTES,
	);
	const maxCacheBytes =
		options.maxCacheBytes ??
		toPositiveInteger(process.env.CACHE_MAX_BYTES, 128 * 1024 * 1024);
	const cacheStaleTtlMs =
		options.cacheStaleTtlMs ??
		toPositiveInteger(process.env.CACHE_STALE_TTL_MS, cacheDurationMs);
	// 负缓存：404 用独立短 TTL（0 关闭），避免客户端反复回源打不存在的资源
	const negativeCacheTtlMs =
		options.negativeCacheTtlMs ??
		toPositiveInteger(process.env.NEGATIVE_CACHE_TTL_MS, 300000);

	const cache = new TtlCache({
		maxEntries: maxCacheSize,
		maxBytes: maxCacheBytes,
		staleTtlMs: cacheStaleTtlMs,
	});
	const inflight = new Map();

	const cacheMissSingleflight =
		typeof options.cacheMissSingleflight === "boolean"
			? options.cacheMissSingleflight
			: process.env.CACHE_MISS_SINGLEFLIGHT !== "false";

	const accessLogSampleRate = toRatio(process.env.ACCESS_LOG_SAMPLE_RATE, 1);

	const apiClient = new UpstreamClient({
		protocol: tmdbApiUpstreamUrl.protocol,
		hostname: tmdbApiUpstreamUrl.hostname,
		port: tmdbApiUpstreamUrl.port || undefined,
		keepAlive: upstreamKeepAlive,
		connectTimeoutMs: upstreamConnectTimeoutMs,
		inactivityTimeoutMs: upstreamInactivityTimeoutMs,
		maxRetries: upstreamMaxRetries,
		retryDelayMs: upstreamRetryDelayMs,
		breaker: new CircuitBreaker({
			failureThreshold: upstreamBreakerThreshold,
			resetMs: upstreamBreakerResetMs,
		}),
	});
	const imageClient = new UpstreamClient({
		protocol: tmdbImageUpstreamUrl.protocol,
		hostname: tmdbImageUpstreamUrl.hostname,
		port: tmdbImageUpstreamUrl.port || undefined,
		keepAlive: upstreamKeepAlive,
		connectTimeoutMs: upstreamConnectTimeoutMs,
		inactivityTimeoutMs: upstreamInactivityTimeoutMs,
		maxRetries: upstreamMaxRetries,
		retryDelayMs: upstreamRetryDelayMs,
		breaker: new CircuitBreaker({
			failureThreshold: upstreamBreakerThreshold,
			resetMs: upstreamBreakerResetMs,
		}),
	});

	try {
		logLine("info", "config", {
			tmdb_api_origin: new URL(tmdbApiBaseUrl).origin,
			tmdb_image_origin: new URL(tmdbImageBaseUrl).origin,
			upstream_forward_all_headers: forwardAllHeaders,
			upstream_keep_alive: upstreamKeepAlive,
			upstream_connect_timeout_ms: upstreamConnectTimeoutMs,
			upstream_inactivity_timeout_ms: upstreamInactivityTimeoutMs,
			upstream_max_retries: upstreamMaxRetries,
			upstream_retry_delay_ms: upstreamRetryDelayMs,
			upstream_circuit_breaker_threshold: upstreamBreakerThreshold,
			upstream_circuit_breaker_reset_ms: upstreamBreakerResetMs,
			upstream_max_body_bytes: upstreamMaxBodyBytes,
			cache_miss_singleflight: cacheMissSingleflight,
			access_log_sample_rate: accessLogSampleRate,
			cache_duration_ms: cacheDurationMs,
			cache_max_bytes: maxCacheBytes,
			cache_stale_ttl_ms: cacheStaleTtlMs,
			negative_cache_ttl_ms: negativeCacheTtlMs,
			max_cache_size: maxCacheSize,
			max_cache_body_bytes: maxCacheBodyBytes,
		});
	} catch {
		// ignore config log failures
	}

	const cleanupInterval = setInterval(() => {
		cache.cleanup();
	}, cacheDurationMs);
	cleanupInterval.unref?.();

	function proxyImage(req, res, url, ctx) {
		const isIdempotent = ["GET", "HEAD"].includes(req.method);
		ctx.proxy = "image";
		ctx.upstream_host = imageClient.hostname;

		let clientGone = false;
		res.on("close", () => {
			clientGone = true;
		});

		const failGateway = (error) => {
			ctx.error = error?.message || "upstream_error";
			logLine("error", "image.upstream_error", {
				...ctx,
				...formatErrorForLog(error),
			});
			// 已经开始回传响应体时无法再改状态码/头，只能断开连接，否则会抛 ERR_HTTP_HEADERS_SENT。
			if (res.headersSent) {
				if (!res.writableEnded) res.destroy();
				return;
			}
			if (res.writableEnded || res.destroyed) {
				return;
			}
			res.removeHeader("Content-Length");
			res.removeHeader("Content-Encoding");
			setCorsHeaders(res);
			sendJson(res, 502, {
				error: "Bad Gateway",
				details: error?.message || "upstream_error",
			});
		};

		imageClient.request({
			method: req.method,
			path: url.pathname + url.search,
			headers: buildUpstreamHeaders(req, imageClient.hostname, {
				forwardAllHeaders,
				kind: "image",
			}),
			bodyStream: isIdempotent ? undefined : req,
			idempotent: isIdempotent,
			shouldRetry: () => !clientGone && !res.headersSent && !res.writableEnded,
			onResponse: ({ response, attempt, retryReason, retryDelayMs }) => {
				// 在响应回调内同步执行，确保 error 监听先于任何流中断挂载
				if (clientGone || res.writableEnded || res.destroyed) {
					drainResponse(response);
					return;
				}
				ctx.upstream_attempts = attempt;
				if (retryReason) ctx.upstream_retry_reason = retryReason;
				if (retryDelayMs) ctx.upstream_retry_delay_ms = retryDelayMs;
				ctx.upstream_status = response.statusCode || 502;
				res.statusCode = response.statusCode || 502;
				copyUpstreamHeaders(res, response.headers, {
					includeContentLength: true,
					includeContentEncoding: true,
				});
				setCorsHeaders(res);
				// pipe 不会转发上游的错误，中途断流必须显式处理，否则响应永远不结束。
				response.on("error", failGateway);
				response.pipe(res);
			},
			onError: (error) => {
				failGateway(error);
			},
		});
	}

	async function proxyApi(req, res, url, ctx) {
		const requestPath = url.pathname + url.search;
		ctx.proxy = "api";
		ctx.upstream_host = apiClient.hostname;

		const cacheKey = buildCacheKey(url, req.headers);

		const cacheable = isCacheableRequest(req, url);
		ctx.cache = cacheable ? "miss" : "bypass";

		const cachedData = cacheable ? cache.get(cacheKey) : undefined;
		if (cachedData) {
			ctx.cache = "hit";
			inc("cache_hit_total");
			logLine("info", "cache.hit", {
				path: redactUrlForLog(requestPath),
				status: cachedData.status || 200,
			});
			setCacheHeaders(res, cachedData, "HIT");
			setCorsHeaders(res);
			copyUpstreamHeaders(res, cachedData.headers);
			return sendUpstreamBody(res, cachedData.status || 200, cachedData.data);
		}

		const fetchFromUpstream = async () => {
			const upstreamHeaders = buildUpstreamHeaders(req, apiClient.hostname, {
				forwardAllHeaders,
				kind: "api",
			});
			const upstreamStart = Date.now();
			const isIdempotent = ["GET", "HEAD"].includes(req.method);

			const consume = async (response) => {
				const status = response.statusCode || 502;
				const upstreamContentType = getHeaderValue(
					response.headers,
					"content-type",
				);

				let buffer;
				try {
					buffer = await collectBody(response, upstreamMaxBodyBytes);
				} catch (error) {
					throw new UpstreamError(error.message, {
						code: error.code,
						syscall: error.syscall,
						retryable: error.retryable,
					});
				}

				const contentEncoding = getHeaderValue(
					response.headers,
					"content-encoding",
				);
				if (contentEncoding) {
					try {
						buffer = decompressBody(buffer, contentEncoding);
						// 解压后移除 content-encoding（与 axios 行为一致），下游与缓存都收到解压后的数据
						delete response.headers["content-encoding"];
					} catch (error) {
						throw new UpstreamError(
							`failed to decompress upstream response: ${error?.message}`,
							{ code: "DECOMPRESS_FAILED", retryable: false },
						);
					}
				}

				// HEAD 无响应体，跳过解析（否则空 buffer 会被当成非法 JSON）
				const data =
					buffer.length === 0
						? ""
						: parseResponseBody(buffer, upstreamContentType);

				return {
					status,
					headers: response.headers,
					data,
					upstream_content_type: upstreamContentType,
				};
			};

			let result;
			try {
				result = await apiClient.request({
					method: req.method,
					path: requestPath,
					headers: upstreamHeaders,
					bodyStream: isIdempotent ? undefined : req,
					idempotent: isIdempotent,
					consume,
				});
			} catch (error) {
				ctx.upstream_attempts = error.attempts;
				ctx.upstream_retry_reason = error.retryReason;
				ctx.upstream_retry_delay_ms = error.retryDelayMs;
				throw error;
			}

			const {
				status,
				headers,
				data,
				upstream_content_type: upstreamContentType,
			} = result;

			const shared = {
				status,
				headers,
				data,
				upstream_duration_ms: Date.now() - upstreamStart,
				upstream_attempts: result.attempt,
				upstream_retry_reason: result.retryReason,
				upstream_retry_delay_ms: result.retryDelayMs,
				upstream_content_type: upstreamContentType,
				cache_result: cacheable ? "skip_status" : "bypass",
			};

			if (status >= 400) {
				if (data && typeof data === "object") {
					if (typeof data.status_code === "number")
						shared.tmdb_status_code = data.status_code;
					if (typeof data.status_message === "string")
						shared.tmdb_status_message = data.status_message;
				} else if (typeof data === "string" && data) {
					shared.tmdb_status_message = data.slice(0, 200);
				}
			}

			// 负缓存：404 短 TTL 入库，其余非 200 状态不缓存（skip_status）
			const isNegative = status === 404 && negativeCacheTtlMs > 0;
			if (cacheable && (status === 200 || isNegative)) {
				const serialized = JSON.stringify(data);
				const sizeBytes = Buffer.byteLength(serialized);
				if (sizeBytes <= maxCacheBodyBytes) {
					cache.set(cacheKey, {
						data,
						headers,
						status,
						expiry:
							Date.now() +
							(isNegative ? negativeCacheTtlMs : cacheDurationMs),
						sizeBytes,
					});
					shared.cache_result = isNegative ? "store_negative" : "store";
					if (isNegative) inc("cache_negative_total");
					logLine("info", "cache.store", {
						path: redactUrlForLog(requestPath),
						status,
					});
				} else {
					shared.cache_result = "skip_size";
					logLine("info", "cache.skip_size", {
						path: redactUrlForLog(requestPath),
						size_bytes: sizeBytes,
					});
				}
			}

			return shared;
		};

		// stale-while-revalidate：过期但仍在 stale 窗口内 → 立即回旧数据 + 后台单飞刷新。
		// 刷新失败静默（继续用 stale），不阻塞也不报错。
		const staleData = cacheable ? cache.getStale(cacheKey) : undefined;
		if (staleData) {
			ctx.cache = "stale";
			inc("cache_stale_total");
			if (!inflight.has(cacheKey)) {
				const promise = (async () => {
					try {
						return await fetchFromUpstream();
					} finally {
						inflight.delete(cacheKey);
					}
				})();
				inflight.set(cacheKey, promise);
				promise.catch(() => {});
			}
			logLine("info", "cache.stale", {
				path: redactUrlForLog(requestPath),
			});
			setCacheHeaders(res, staleData, "STALE");
			setCorsHeaders(res);
			copyUpstreamHeaders(res, staleData.headers);
			return sendUpstreamBody(res, staleData.status || 200, staleData.data);
		}

		if (cacheable) {
			inc("cache_miss_total");
		}

		if (cacheable && cacheMissSingleflight) {
			const existing = inflight.get(cacheKey);
			if (existing) {
				ctx.singleflight = "hit";
				const waitStart = Date.now();
				const shared = await existing;
				ctx.singleflight_wait_ms = Date.now() - waitStart;

				ctx.upstream_status = shared.status;
				ctx.upstream_duration_ms = shared.upstream_duration_ms;

				if (typeof shared.upstream_attempts === "number")
					ctx.upstream_attempts = shared.upstream_attempts;
				if (typeof shared.upstream_retry_reason === "string")
					ctx.upstream_retry_reason = shared.upstream_retry_reason;
				if (typeof shared.upstream_retry_delay_ms === "number")
					ctx.upstream_retry_delay_ms = shared.upstream_retry_delay_ms;
				ctx.upstream_content_type = shared.upstream_content_type;
				if (typeof shared.tmdb_status_code === "number")
					ctx.tmdb_status_code = shared.tmdb_status_code;
				if (typeof shared.tmdb_status_message === "string")
					ctx.tmdb_status_message = shared.tmdb_status_message;

				if (
					shared.cache_result === "store" ||
					shared.cache_result === "store_negative"
				) {
					ctx.cache = "singleflight";
				} else {
					ctx.cache = shared.cache_result;
				}

				setCorsHeaders(res);
				copyUpstreamHeaders(res, shared.headers);
				sendUpstreamBody(res, shared.status, shared.data);
				return;
			}

			ctx.singleflight = "miss";
			const promise = (async () => {
				try {
					return await fetchFromUpstream();
				} finally {
					inflight.delete(cacheKey);
				}
			})();
			inflight.set(cacheKey, promise);

			const shared = await promise;
			ctx.upstream_status = shared.status;
			ctx.upstream_duration_ms = shared.upstream_duration_ms;
			if (typeof shared.upstream_attempts === "number")
				ctx.upstream_attempts = shared.upstream_attempts;
			if (typeof shared.upstream_retry_reason === "string")
				ctx.upstream_retry_reason = shared.upstream_retry_reason;
			if (typeof shared.upstream_retry_delay_ms === "number")
				ctx.upstream_retry_delay_ms = shared.upstream_retry_delay_ms;
			ctx.upstream_content_type = shared.upstream_content_type;
			if (typeof shared.tmdb_status_code === "number")
				ctx.tmdb_status_code = shared.tmdb_status_code;
			if (typeof shared.tmdb_status_message === "string")
				ctx.tmdb_status_message = shared.tmdb_status_message;
			ctx.cache = shared.cache_result;

			setCorsHeaders(res);
			copyUpstreamHeaders(res, shared.headers);
			sendUpstreamBody(res, shared.status, shared.data);
			return;
		}

		const response = await fetchFromUpstream();
		ctx.upstream_status = response.status;
		ctx.upstream_duration_ms = response.upstream_duration_ms;
		if (typeof response.upstream_attempts === "number")
			ctx.upstream_attempts = response.upstream_attempts;
		if (typeof response.upstream_retry_reason === "string")
			ctx.upstream_retry_reason = response.upstream_retry_reason;
		if (typeof response.upstream_retry_delay_ms === "number")
			ctx.upstream_retry_delay_ms = response.upstream_retry_delay_ms;
		ctx.upstream_content_type = response.upstream_content_type;
		if (typeof response.tmdb_status_code === "number")
			ctx.tmdb_status_code = response.tmdb_status_code;
		if (typeof response.tmdb_status_message === "string")
			ctx.tmdb_status_message = response.tmdb_status_message;

		if (req.method === "HEAD") {
			res.statusCode = response.status;
			setCorsHeaders(res);
			copyUpstreamHeaders(res, response.headers, {
				includeContentLength: true,
				includeContentEncoding: true,
			});
			res.end();
			return;
		}

		if (cacheable) {
			ctx.cache = response.cache_result;
		}

		setCorsHeaders(res);
		copyUpstreamHeaders(res, response.headers);
		sendUpstreamBody(res, response.status, response.data);
	}

	return async (req, res) => {
		setCorsHeaders(res);

		inc("requests_total");

		const startTime = Date.now();
		const requestId = getRequestId(req);

		const url = new URL(req.url || "/", URL_BASE_FOR_RELATIVE);
		const sanitizeResult = sanitizeUrlSearchParams(url);
		const urlForLog = redactUrlForLog(url.pathname + url.search);

		const ctx = {
			request_id: requestId,
			method: req.method,
			path: urlForLog,
			has_auth: Boolean(req.headers?.authorization),
			...sanitizeResult,
		};

		res.setHeader("X-Request-Id", requestId);

		let accessLogged = false;
		const emitAccessLog = (event) => {
			if (accessLogged) return;
			const status = res.statusCode || 0;
			const isSuccess = status > 0 && status < 400;
			const isEndEvent = event === "request.end";
			const shouldSample = isEndEvent && isSuccess && accessLogSampleRate < 1;
			if (shouldSample && Math.random() >= accessLogSampleRate) {
				accessLogged = true;
				return;
			}
			accessLogged = true;
			logLine("info", event, {
				...ctx,
				status,
				duration_ms: Date.now() - startTime,
			});
		};

		res.on("finish", () => emitAccessLog("request.end"));
		res.on("close", () => {
			if (!accessLogged && !res.writableEnded) {
				ctx.aborted = true;
				emitAccessLog("request.aborted");
			}
		});

		if (req.method === "OPTIONS") {
			res.statusCode = 200;
			res.end();
			return;
		}

		if (url.pathname === "/") {
			ctx.proxy = "health";
			res.statusCode = 200;
			res.setHeader("Content-Type", "application/json; charset=utf-8");
			res.end(
				JSON.stringify({
					name: "tmdb-proxy",
					status: "ok",
				}),
			);
			return;
		}

		if (url.pathname === "/metrics") {
			ctx.proxy = "metrics";
			res.statusCode = 200;
			res.setHeader("Content-Type", "text/plain; version=0.0.4; charset=utf-8");
			res.end(
				formatMetrics({
					cache_entries: cache.size,
					cache_bytes: cache.totalBytes,
					cache_hit_ratio: hitRatio(),
					memory_rss_bytes: process.memoryUsage().rss,
					circuit_api_state: apiClient.breaker?.stateName ?? "closed",
					circuit_image_state: imageClient.breaker?.stateName ?? "closed",
				}),
			);
			return;
		}

		if (url.pathname === "/healthz") {
			ctx.proxy = "healthz";
			try {
				// 真实探测 API 上游连通性：任意状态码都视为连通，只验证网络可达
				await apiClient.request({
					method: "GET",
					path: "/3/configuration",
					headers: {
						host: apiClient.hostname,
						accept: "application/json",
						"user-agent": "tmdb-proxy/1.0",
					},
					idempotent: true,
					consume: async (response) => {
						drainResponse(response);
						return { status: response.statusCode || 0 };
					},
				});
				res.statusCode = 200;
				res.setHeader("Content-Type", "application/json; charset=utf-8");
				res.end(JSON.stringify({ status: "ok", upstream: apiClient.hostname }));
			} catch (error) {
				res.statusCode = 503;
				res.setHeader("Content-Type", "application/json; charset=utf-8");
				res.end(
					JSON.stringify({
						status: "unhealthy",
						error: error.code || error.message,
					}),
				);
			}
			return;
		}

		try {
			if (isImagePath(url.pathname)) {
				proxyImage(req, res, url, ctx);
				return;
			}

			await proxyApi(req, res, url, ctx);
		} catch (error) {
			ctx.error = error?.message || "proxy_error";
			logLine("error", "proxy.error", {
				...ctx,
				...formatErrorForLog(error),
			});
			const status = error.status || 500;
			sendJson(res, status, {
				error: error.message,
				details: error.response?.data,
			});
		}
	};
}

module.exports = { createTmdbProxyHandler };
