// HTTP 辅助函数：响应写入、头处理、URL/请求解析。

const crypto = require("crypto");

// 仅用于把相对路径解析成 URL 对象的 base，不参与任何网络请求
const URL_BASE_FOR_RELATIVE = "http://localhost";

const hopByHopHeaders = new Set([
	"connection",
	"keep-alive",
	"proxy-authenticate",
	"proxy-authorization",
	"te",
	"trailer",
	"transfer-encoding",
	"upgrade",
]);

const allowedUpstreamHeaderNames = new Set([
	"accept",
	"accept-encoding",
	"accept-language",
	"authorization",
	"cache-control",
	"content-length",
	"content-type",
	"if-modified-since",
	"if-none-match",
	"if-range",
	"pragma",
	"range",
	"user-agent",
]);

function setCorsHeaders(res) {
	res.setHeader("Access-Control-Allow-Origin", "*");
	res.setHeader(
		"Access-Control-Allow-Methods",
		"GET, POST, PUT, PATCH, DELETE, OPTIONS",
	);
	res.setHeader("Access-Control-Allow-Headers", "Content-Type, Authorization");
}

// 缓存响应头：命中输出 Cache-Control(按条目剩余 TTL)/Age，stale 输出 max-age=0 + Warning，让下游接力缓存。
function setCacheHeaders(res, entry, xCache) {
	const age = Math.max(0, Math.floor((Date.now() - entry.storedAt) / 1000));
	res.setHeader("Age", String(age));
	res.setHeader("X-Cache", xCache);
	if (xCache === "STALE") {
		res.setHeader("Cache-Control", "public, max-age=0");
		res.setHeader("Warning", '110 - "Response is stale"');
		return;
	}
	const remainingMs = Math.max(0, entry.expiry - Date.now());
	res.setHeader(
		"Cache-Control",
		`public, max-age=${Math.floor(remainingMs / 1000)}`,
	);
}

function sendJson(res, statusCode, body) {
	res.statusCode = statusCode;
	res.setHeader("Content-Type", "application/json; charset=utf-8");
	res.end(JSON.stringify(body));
}

// 回传上游响应体：axios 只在上游是 JSON 时把 data 解析成对象，
// 其余情况是 string/Buffer，必须原样写出，并保留 copyUpstreamHeaders 设过的上游 Content-Type。
function sendUpstreamBody(res, statusCode, data) {
	res.statusCode = statusCode;

	const hasContentType = Boolean(res.getHeader("Content-Type"));

	if (data === undefined) {
		res.end();
		return;
	}

	if (Buffer.isBuffer(data)) {
		if (!hasContentType)
			res.setHeader("Content-Type", "application/octet-stream");
		res.end(data);
		return;
	}

	if (typeof data === "string") {
		if (!hasContentType)
			res.setHeader("Content-Type", "text/plain; charset=utf-8");
		res.end(data);
		return;
	}

	if (!hasContentType)
		res.setHeader("Content-Type", "application/json; charset=utf-8");
	res.end(JSON.stringify(data));
}

function getHeaderValue(headers, name) {
	const value = headers?.[name];
	if (Array.isArray(value)) return value[0];
	return value;
}

function getRequestId(req) {
	const fromHeader = getHeaderValue(req.headers, "x-request-id");
	if (typeof fromHeader === "string" && fromHeader.trim())
		return fromHeader.trim();
	return crypto.randomUUID();
}

function sanitizeApiKeyValue(value) {
	if (typeof value !== "string") return value;
	return value.replace(/\p{Cf}/gu, "").replace(/\s+/gu, "");
}

function sanitizeUrlSearchParams(url) {
	const apiKeyValues = url.searchParams.getAll("api_key");
	if (apiKeyValues.length === 0) return { api_key_sanitized: false };

	const sanitizedValues = apiKeyValues.map(sanitizeApiKeyValue);
	const changed = sanitizedValues.some(
		(next, index) => next !== apiKeyValues[index],
	);
	if (!changed) return { api_key_sanitized: false };

	url.searchParams.delete("api_key");
	for (const value of sanitizedValues) {
		url.searchParams.append("api_key", value);
	}

	return { api_key_sanitized: true };
}

function redactUrlForLog(rawUrl) {
	try {
		const url = new URL(rawUrl, URL_BASE_FOR_RELATIVE);
		if (url.searchParams.has("api_key")) {
			url.searchParams.set("api_key", "REDACTED");
		}
		return url.pathname + (url.search || "");
	} catch {
		return rawUrl;
	}
}

function hashHeader(value) {
	return crypto
		.createHash("sha256")
		.update(String(value))
		.digest("hex")
		.slice(0, 16);
}

function buildCacheKey(url, headers) {
	const auth = headers?.authorization;
	const acceptLanguage = headers?.["accept-language"];

	const parts = [url.pathname + url.search];
	if (auth) {
		parts.push(`auth=${hashHeader(auth)}`);
	}
	if (acceptLanguage) {
		// 归一化：只取第一个语言标签，避免语言列表膨胀缓存条目数
		const primaryLang = String(acceptLanguage)
			.split(",")[0]
			.trim()
			.toLowerCase();
		if (primaryLang) {
			parts.push(`lang=${primaryLang}`);
		}
	}

	return parts.join("|");
}

function buildUpstreamHeaders(req, targetHost, options = {}) {
	const forwardAllHeaders = options.forwardAllHeaders === true;
	const kind = options.kind === "image" ? "image" : "api";
	const upstreamHeaders = {};
	for (const [headerName, headerValue] of Object.entries(req.headers || {})) {
		const lower = headerName.toLowerCase();
		if (hopByHopHeaders.has(lower)) continue;
		if (lower === "host") continue;
		if (!forwardAllHeaders && !allowedUpstreamHeaderNames.has(lower)) continue;
		if (headerValue === undefined) continue;
		upstreamHeaders[headerName] = headerValue;
	}

	upstreamHeaders.host = targetHost;
	if (!upstreamHeaders["user-agent"]) {
		upstreamHeaders["user-agent"] = "tmdb-proxy/1.0";
	}
	if (kind === "api" && !upstreamHeaders.accept) {
		upstreamHeaders.accept = "application/json";
	}
	return upstreamHeaders;
}

function isImagePath(pathname) {
	return pathname.startsWith("/t/p/");
}

function isCacheableRequest(req, url) {
	if (req.method !== "GET") return false;
	if (isImagePath(url.pathname)) return false;
	return true;
}

function copyUpstreamHeaders(res, upstreamHeaders, options = {}) {
	const includeContentLength = options.includeContentLength === true;
	const includeContentEncoding = options.includeContentEncoding === true;

	for (const [headerName, headerValue] of Object.entries(
		upstreamHeaders || {},
	)) {
		if (headerValue === undefined) continue;
		const lower = headerName.toLowerCase();
		if (hopByHopHeaders.has(lower)) continue;
		if (lower.startsWith("access-control-")) continue;
		if (!includeContentLength && lower === "content-length") continue;
		if (!includeContentEncoding && lower === "content-encoding") continue;
		res.setHeader(headerName, headerValue);
	}
}

function formatErrorForLog(error) {
	return {
		error_name: error?.name,
		error_code: error?.code,
		error_syscall: error?.syscall,
		error_message: error?.message,
	};
}

module.exports = {
	URL_BASE_FOR_RELATIVE,
	setCorsHeaders,
	setCacheHeaders,
	sendJson,
	sendUpstreamBody,
	getHeaderValue,
	getRequestId,
	sanitizeUrlSearchParams,
	redactUrlForLog,
	buildCacheKey,
	buildUpstreamHeaders,
	isImagePath,
	isCacheableRequest,
	copyUpstreamHeaders,
	formatErrorForLog,
};
