// 统一上游请求客户端：原生 http/https，替代原先 axios(API) + https.request(图片) 双通道。
// 特性：
// - connectTimeoutMs 建连超时 + inactivityTimeoutMs 响应体无活动超时
// - 幂等请求(GET/HEAD)重试：网络错误、429(尊重 Retry-After)、5xx
// - 断路器：连续失败达到阈值后快速失败，resetMs 后进入半开探测
// - 响应体可流式透传(图片)或收集(API)，API 侧支持字节上限与 gzip/br/deflate 解压

const http = require("http");
const https = require("https");
const zlib = require("zlib");
const { inc } = require("./metrics");

const RETRYABLE_NETWORK_ERROR_CODES = new Set([
	"ECONNRESET",
	"ETIMEDOUT",
	"ECONNREFUSED",
	"EPIPE",
	"EAI_AGAIN",
	"ENETUNREACH",
	"ECONNABORTED",
	"ERR_STREAM_PREMATURE_CLOSE",
]);

class UpstreamError extends Error {
	/**
	 * @param {string} message
	 * @param {{code?: string, syscall?: string, retryable?: boolean, attempts?: number, retryReason?: string, retryDelayMs?: number}} [options]
	 */
	constructor(message, options = {}) {
		super(message);
		this.name = "UpstreamError";
		this.code = options.code;
		this.syscall = options.syscall;
		this.retryable = options.retryable === true;
		this.attempts = options.attempts;
		this.retryReason = options.retryReason;
		this.retryDelayMs = options.retryDelayMs;
	}
}

function isRetryableErrorCode(code) {
	return RETRYABLE_NETWORK_ERROR_CODES.has(code);
}

function normalizeError(error, extra = {}) {
	if (error instanceof UpstreamError) {
		return new UpstreamError(error.message, {
			code: error.code,
			syscall: error.syscall,
			retryable: error.retryable,
			attempts: extra.attempts ?? error.attempts,
			retryReason: extra.retryReason ?? error.retryReason,
			retryDelayMs: extra.retryDelayMs ?? error.retryDelayMs,
		});
	}
	const code = error?.code || error?.cause?.code;
	return new UpstreamError(error?.message || "upstream network error", {
		code,
		syscall: error?.syscall,
		retryable: isRetryableErrorCode(code),
		...extra,
	});
}

class CircuitBreaker {
	/**
	 * @param {{failureThreshold?: number, resetMs?: number, now?: () => number}} [options]
	 */
	constructor({ failureThreshold = 5, resetMs = 30000, now = Date.now } = {}) {
		this.failureThreshold = failureThreshold;
		this.resetMs = resetMs;
		this._now = now;
		this.failures = 0;
		this.state = "closed"; // closed | open | half-open
		this.openedAt = 0;
	}

	// 每次请求前检查；open 且超过 resetMs 时转为 half-open 放行一个探测请求
	isOpen() {
		if (this.state !== "open") return false;
		if (this._now() - this.openedAt >= this.resetMs) {
			this.state = "half-open";
			return false;
		}
		return true;
	}

	recordSuccess() {
		this.failures = 0;
		this.state = "closed";
	}

	get stateName() {
		return this.state;
	}

	recordFailure() {
		if (this.state === "half-open") {
			this.state = "open";
			this.openedAt = this._now();
			this.failures = 1;
			inc("circuit_open_total");
			return;
		}
		this.failures += 1;
		if (this.failures >= this.failureThreshold) {
			this.state = "open";
			this.openedAt = this._now();
			inc("circuit_open_total");
		}
	}
}

function drainResponse(response) {
	response.on("error", () => {});
	response.resume();
}

function parseRetryAfter(response, fallbackMs) {
	const value = response.headers?.["retry-after"];
	if (!value) return fallbackMs;
	const seconds = Number.parseInt(String(value), 10);
	if (Number.isFinite(seconds) && seconds >= 0) {
		return Math.min(seconds * 1000, 30000); // 上限 30s，避免长时间卡住
	}
	const parsed = Date.parse(value);
	if (Number.isFinite(parsed)) {
		return Math.min(Math.max(parsed - Date.now(), 0), 30000);
	}
	return fallbackMs;
}

async function sleep(ms) {
	if (!Number.isFinite(ms) || ms <= 0) return;
	await new Promise((resolve) => {
		const timer = setTimeout(resolve, ms);
		timer.unref?.();
	});
}

class UpstreamClient {
	/**
	 * @param {object} options
	 * @param {string} options.protocol "http:" | "https:"
	 * @param {string} options.hostname
	 * @param {number} [options.port]
	 * @param {boolean} [options.keepAlive]
	 * @param {number} [options.connectTimeoutMs] 建连超时，0 禁用
	 * @param {number} [options.inactivityTimeoutMs] 响应体无活动超时，0 禁用
	 * @param {number} [options.maxRetries] 幂等请求额外重试次数（总 attempts = 1 + maxRetries）
	 * @param {number} [options.retryDelayMs]
	 * @param {CircuitBreaker} [options.breaker]
	 */
	constructor({
		protocol,
		hostname,
		port,
		keepAlive = false,
		connectTimeoutMs = 5000,
		inactivityTimeoutMs = 10000,
		maxRetries = 1,
		retryDelayMs = 50,
		breaker,
	}) {
		this.protocol = protocol;
		this.hostname = hostname;
		this.port = port || (protocol === "https:" ? 443 : 80);
		this.keepAlive = keepAlive;
		this.connectTimeoutMs = connectTimeoutMs;
		this.inactivityTimeoutMs = inactivityTimeoutMs;
		this.maxRetries = maxRetries;
		this.retryDelayMs = retryDelayMs;
		this.breaker = breaker;
		const agentModule = protocol === "https:" ? https : http;
		this.agent = keepAlive
			? new agentModule.Agent({ keepAlive: true })
			: undefined;
	}

	// 发起一次原始请求。onResponse 在响应回调内【同步】调用，确保调用方监听器先于任何流中断挂载；
	// 网络/超时错误走 onError。
	_rawRequest({ method, path, headers, bodyStream }, onResponse, onError) {
		try {
			const mod = this.protocol === "https:" ? https : http;
			const options = {
				protocol: this.protocol,
				hostname: this.hostname,
				port: this.port,
				method,
				path,
				headers,
			};
			if (this.agent) options.agent = this.agent;

			const req = mod.request(options, (response) => {
				// 响应体无活动超时：上游半死连接不无限占用
				if (
					this.inactivityTimeoutMs > 0 &&
					typeof response.setTimeout === "function"
				) {
					response.setTimeout(this.inactivityTimeoutMs, () => {
						response.destroy(
							new UpstreamError("upstream response inactivity timeout", {
								code: "ETIMEDOUT",
								retryable: true,
							}),
						);
					});
				}
				onResponse(response);
			});

			if (this.connectTimeoutMs > 0 && typeof req.setTimeout === "function") {
				req.setTimeout(this.connectTimeoutMs, () => {
					req.destroy(
						new UpstreamError("upstream connect timeout", {
							code: "ETIMEDOUT",
							retryable: true,
						}),
					);
				});
			}

			req.on("error", (error) => onError(normalizeError(error)));

			if (bodyStream) {
				bodyStream.on("error", (error) => req.destroy(normalizeError(error)));
				bodyStream.pipe(req);
			} else {
				req.end();
			}
		} catch (error) {
			onError(normalizeError(error));
		}
	}

	/**
	 * 带重试与断路器的高层请求。重试覆盖请求、响应体收集/解析的完整阶段：
	 * 只要 consume 抛出的错误带 retryable 标记（如响应体无活动超时）就会重试。
	 *
	 * 重要：consume / onResponse 会在上游响应回调内【同步】调用，确保监听器在
	 * 任何可能的中断（如流中途被 destroy）之前挂载，避免未捕获异常与响应挂死。
	 *
	 * @param {object} options
	 * @param {string} options.method
	 * @param {string} options.path
	 * @param {object} options.headers
	 * @param {NodeJS.ReadableStream} [options.bodyStream]
	 * @param {boolean} options.idempotent
	 * @param {() => boolean} [options.shouldRetry] 每次重试前额外校验（客户端已断开等）
	 * @param {(response: import("http").IncomingMessage) => Promise<object>} [options.consume]
	 *   消费响应体（API 通道）；错误若带 retryable 标记会触发重试
	 * @param {(result: object) => void} [options.onResponse]
	 *   同步接收响应并流式透传（图片通道）；在响应回调内同步调用
	 * @returns {Promise<object>} { ...consume 的结果或 {response}, attempt, retryReason, retryDelayMs }
	 */
	async request({
		method,
		path,
		headers,
		bodyStream,
		idempotent,
		shouldRetry,
		consume,
		onResponse,
	}) {
		inc("upstream_requests_total");
		if (this.breaker?.isOpen()) {
			inc("circuit_rejected_total");
			throw new UpstreamError("circuit breaker open", {
				code: "CIRCUIT_OPEN",
				retryable: false,
			});
		}

		const maxAttempts = idempotent ? 1 + this.maxRetries : 1;

		return new Promise((resolve, reject) => {
			let retryReason;
			let retryDelayMs;
			let settled = false;
			let retrying = false;

			const failOrRetry = (error, attemptNumber) => {
				if (settled || retrying) return;
				const normalized = normalizeError(error, {
					attempts: attemptNumber,
					retryReason,
					retryDelayMs,
				});
				this.breaker?.recordFailure();
				inc("upstream_errors_total");

				const canRetry =
					normalized.retryable &&
					attemptNumber < maxAttempts &&
					(!shouldRetry || shouldRetry());
				if (!canRetry) {
					settled = true;
					reject(normalized);
					return;
				}

				inc("upstream_retries_total");
				retryReason = normalized.code;
				retryDelayMs = this.retryDelayMs;
				normalized.retryReason = retryReason;
				normalized.retryDelayMs = retryDelayMs;
				retrying = true;
				sleep(retryDelayMs).then(() => {
					retrying = false;
					if (settled) return;
					attempt(attemptNumber + 1);
				});
			};

			const attempt = (attemptNumber) => {
				this._rawRequest(
					{ method, path, headers, bodyStream },
					(response) => {
						const status = response.statusCode || 0;
						const canRetry =
							attemptNumber < maxAttempts && (!shouldRetry || shouldRetry());

						// 429：尊重 Retry-After 退避重试
						if (status === 429 && canRetry) {
							inc("upstream_429_total");
							inc("upstream_retries_total");
							retryReason = "HTTP_429";
							retryDelayMs = parseRetryAfter(response, this.retryDelayMs);
							drainResponse(response);
							sleep(retryDelayMs).then(() => {
								if (!settled) attempt(attemptNumber + 1);
							});
							return;
						}
						// 5xx：幂等请求重试
						if (status >= 500 && canRetry) {
							inc("upstream_5xx_total");
							inc("upstream_retries_total");
							retryReason = `HTTP_${status}`;
							retryDelayMs = this.retryDelayMs;
							drainResponse(response);
							sleep(retryDelayMs).then(() => {
								if (!settled) attempt(attemptNumber + 1);
							});
							return;
						}

						// 无 consume（图片通道）：同步调用 onResponse，确保监听器在流可能中断前挂载
						if (!consume) {
							if (status >= 500 || status === 429) {
								this.breaker?.recordFailure();
							} else {
								this.breaker?.recordSuccess();
							}
							settled = true;
							if (onResponse) {
								onResponse({
									response,
									attempt: attemptNumber,
									retryReason,
									retryDelayMs,
								});
								resolve();
								return;
							}
							resolve({
								response,
								attempt: attemptNumber,
								retryReason,
								retryDelayMs,
							});
							return;
						}

						// consume（API 通道）：同步调用以立即挂载监听器，结果异步返回
						let resultPromise;
						try {
							resultPromise = Promise.resolve(consume(response));
						} catch (error) {
							failOrRetry(error, attemptNumber);
							return;
						}

						resultPromise.then(
							(result) => {
								if (settled) return;
								if (status >= 500 || status === 429) {
									this.breaker?.recordFailure();
								} else {
									this.breaker?.recordSuccess();
								}
								settled = true;

								if (onResponse) {
									onResponse({
										...result,
										attempt: attemptNumber,
										retryReason,
										retryDelayMs,
									});
									resolve();
									return;
								}

								resolve({
									...result,
									attempt: attemptNumber,
									retryReason,
									retryDelayMs,
								});
							},
							(error) => {
								failOrRetry(error, attemptNumber);
							},
						);
					},
					(error) => {
						failOrRetry(error, attemptNumber);
					},
				);
			};

			attempt(1);
		});
	}
}

// 收集响应体到 Buffer；超过 maxBytes 则销毁并报错（不可重试）。
function collectBody(response, maxBytes = Infinity) {
	return new Promise((resolve, reject) => {
		const chunks = [];
		let total = 0;
		let aborted = false;

		response.on("data", (chunk) => {
			total += chunk.length;
			if (total > maxBytes) {
				aborted = true;
				response.destroy(
					new UpstreamError("upstream response too large", {
						code: "RESPONSE_TOO_LARGE",
						retryable: false,
					}),
				);
				return;
			}
			chunks.push(chunk);
		});
		response.on("end", () => {
			if (aborted) return;
			resolve(Buffer.concat(chunks));
		});
		response.on("error", (error) => reject(normalizeError(error)));
	});
}

// 与 axios 行为一致：gzip/br/deflate 透明解压。
function decompressBody(buffer, contentEncoding) {
	const enc = String(contentEncoding || "")
		.toLowerCase()
		.trim();
	if (enc === "gzip") return zlib.gunzipSync(buffer);
	if (enc === "deflate") return zlib.inflateSync(buffer);
	if (enc === "br") return zlib.brotliDecompressSync(buffer);
	return buffer;
}

// 按 Content-Type 解析响应体；JSON 解析失败抛错（与 axios responseType=json 行为一致）。
function parseResponseBody(buffer, contentType) {
	const type = String(contentType || "").toLowerCase();
	if (type.includes("application/json") || type.includes("+json")) {
		try {
			return JSON.parse(buffer.toString("utf8"));
		} catch (error) {
			throw new UpstreamError(`invalid JSON from upstream: ${error?.message}`, {
				code: "INVALID_JSON",
				retryable: false,
			});
		}
	}
	return buffer.toString("utf8");
}

module.exports = {
	UpstreamClient,
	UpstreamError,
	CircuitBreaker,
	collectBody,
	decompressBody,
	parseResponseBody,
	drainResponse,
};
