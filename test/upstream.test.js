const assert = require("node:assert/strict");
const http = require("node:http");
const test = require("node:test");

const { UpstreamClient, CircuitBreaker } = require("../src/upstream");

async function listen(server) {
	await new Promise((resolve, reject) => {
		server.once("error", reject);
		server.listen(0, "127.0.0.1", resolve);
	});
	return server;
}

async function close(server) {
	if (!server.listening) return;
	await new Promise((resolve, reject) => {
		server.close((error) => (error ? reject(error) : resolve()));
	});
}

function clientFor(server, options = {}) {
	const { port } = server.address();
	return new UpstreamClient({
		protocol: "http:",
		hostname: "127.0.0.1",
		port,
		maxRetries: 1,
		retryDelayMs: 5,
		...options,
	});
}

test("CircuitBreaker opens after threshold failures and half-opens after reset", () => {
	let now = 0;
	const breaker = new CircuitBreaker({
		failureThreshold: 3,
		resetMs: 1000,
		now: () => now,
	});

	assert.equal(breaker.isOpen(), false);
	breaker.recordFailure();
	breaker.recordFailure();
	assert.equal(breaker.isOpen(), false);
	breaker.recordFailure();
	assert.equal(breaker.isOpen(), true); // open
	assert.equal(breaker.stateName, "open");

	now = 500;
	assert.equal(breaker.isOpen(), true); // 未到 reset 时间
	now = 1001;
	assert.equal(breaker.isOpen(), false); // half-open，放行探测
	assert.equal(breaker.stateName, "half-open");

	breaker.recordSuccess();
	assert.equal(breaker.stateName, "closed");
});

test("CircuitBreaker half-open probe failure reopens immediately", () => {
	let now = 0;
	const breaker = new CircuitBreaker({
		failureThreshold: 2,
		resetMs: 1000,
		now: () => now,
	});

	breaker.recordFailure();
	breaker.recordFailure();
	assert.equal(breaker.isOpen(), true);
	now = 1001;
	assert.equal(breaker.isOpen(), false); // half-open
	breaker.recordFailure(); // 探测失败
	assert.equal(breaker.isOpen(), true); // 重新打开
});

test("client retries 5xx once for idempotent requests then returns the response", async () => {
	let hits = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			hits += 1;
			if (hits === 1) {
				res.writeHead(503);
				res.end("unavailable");
				return;
			}
			res.writeHead(200, { "Content-Type": "application/json" });
			res.end('{"ok":true}');
		}),
	);
	const client = clientFor(upstream);

	try {
		const result = await client.request({
			method: "GET",
			path: "/x",
			headers: {},
			idempotent: true,
			consume: async (response) => ({
				status: response.statusCode,
				body: await new Promise((resolve) => {
					const chunks = [];
					response.on("data", (c) => chunks.push(c));
					response.on("end", () => resolve(Buffer.concat(chunks).toString()));
				}),
			}),
		});
		assert.equal(result.attempt, 2);
		assert.equal(result.retryReason, "HTTP_503");
		assert.equal(result.status, 200);
		assert.equal(result.body, '{"ok":true}');
		assert.equal(hits, 2);
	} finally {
		await close(upstream);
	}
});

test("client retries 429 respecting Retry-After", async () => {
	let hits = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			hits += 1;
			if (hits === 1) {
				res.writeHead(429, { "Retry-After": "0" });
				res.end("slow down");
				return;
			}
			res.writeHead(200, { "Content-Type": "application/json" });
			res.end('{"ok":true}');
		}),
	);
	const client = clientFor(upstream);

	try {
		const result = await client.request({
			method: "GET",
			path: "/x",
			headers: {},
			idempotent: true,
			consume: async (response) => ({ status: response.statusCode }),
		});
		assert.equal(result.attempt, 2);
		assert.equal(result.retryReason, "HTTP_429");
		assert.equal(result.status, 200);
		assert.equal(hits, 2);
	} finally {
		await close(upstream);
	}
});

test("non-idempotent requests do not retry", async () => {
	let hits = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			hits += 1;
			res.writeHead(503);
			res.end("unavailable");
		}),
	);
	const client = clientFor(upstream);

	try {
		// HTTP 状态码不会抛错（由调用方决定如何处理），只断言没有重试
		const result = await client.request({
			method: "POST",
			path: "/x",
			headers: {},
			idempotent: false,
		});
		assert.equal(result.response.statusCode, 503);
		assert.equal(result.attempt, 1);
		assert.equal(hits, 1);
	} finally {
		await close(upstream);
	}
});

test("client rejects with CIRCUIT_OPEN when breaker is open", async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(503);
			res.end("unavailable");
		}),
	);
	const breaker = new CircuitBreaker({ failureThreshold: 1, resetMs: 60000 });
	const client = clientFor(upstream, { breaker });

	try {
		// 第一次请求：503 → 重试 → 仍 503，返回响应（HTTP 状态不抛错），但失败已打开断路器
		const result = await client.request({
			method: "GET",
			path: "/x",
			headers: {},
			idempotent: true,
		});
		assert.equal(result.response.statusCode, 503);
		assert.equal(breaker.isOpen(), true);
		await assert.rejects(
			client.request({
				method: "GET",
				path: "/x",
				headers: {},
				idempotent: true,
			}),
			(error) => error.code === "CIRCUIT_OPEN",
		);
	} finally {
		await close(upstream);
	}
});
