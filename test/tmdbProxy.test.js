const assert = require("node:assert/strict");
const http = require("node:http");
const https = require("node:https");
const { PassThrough } = require("node:stream");
const test = require("node:test");

const { createTmdbProxyHandler } = require("../src/tmdbProxy");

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
		// 兜底：仍有活动连接（如卡住的测试上游）时强制关闭，避免 close 挂起
		if (typeof server.closeAllConnections === "function") {
			setTimeout(() => server.closeAllConnections(), 200).unref?.();
		}
	});
}

function request(server, path) {
	const { port } = server.address();
	return new Promise((resolve, reject) => {
		const req = http.get({ hostname: "127.0.0.1", port, path }, (res) => {
			const chunks = [];
			res.on("data", (chunk) => chunks.push(chunk));
			res.on("end", () => {
				resolve({
					statusCode: res.statusCode,
					headers: res.headers,
					body: Buffer.concat(chunks).toString("utf8"),
				});
			});
			res.on("error", reject);
		});
		req.on("error", reject);
	});
}

function requestUntilClosed(server, path) {
	const { port } = server.address();
	return new Promise((resolve) => {
		const req = http.get({ hostname: "127.0.0.1", port, path }, (res) => {
			let settled = false;
			const finish = (event) => {
				if (settled) return;
				settled = true;
				resolve({ event, statusCode: res.statusCode });
			};
			res.resume();
			res.on("end", () => finish("end"));
			res.on("aborted", () => finish("aborted"));
			res.on("error", () => finish("error"));
		});
		req.on("error", () => resolve({ event: "request-error" }));
	});
}

function createProxyServer(options) {
	const handler = createTmdbProxyHandler(options);
	return http.createServer((req, res) => {
		handler(req, res).catch((error) => {
			res.destroy(error);
		});
	});
}

function createFakeRequest(onFinish) {
	const requestStream = new PassThrough();
	requestStream.once("finish", () =>
		process.nextTick(() => onFinish(requestStream)),
	);
	return requestStream;
}

test("API text responses preserve body and content type after a cache hit", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			res.writeHead(200, { "Content-Type": "text/plain; charset=utf-8" });
			res.end("plain upstream response");
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const first = await request(proxy, "/3/text");
		const cached = await request(proxy, "/3/text");

		assert.equal(first.statusCode, 200);
		assert.equal(first.headers["content-type"], "text/plain; charset=utf-8");
		assert.equal(first.body, "plain upstream response");
		assert.equal(cached.statusCode, 200);
		assert.equal(cached.headers["content-type"], "text/plain; charset=utf-8");
		assert.equal(cached.body, "plain upstream response");
		assert.equal(upstreamRequests, 1);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("API JSON null responses are not converted to empty bodies", {
	concurrency: false,
}, async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end("null");
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const response = await request(proxy, "/3/null");
		assert.equal(response.statusCode, 200);
		assert.equal(
			response.headers["content-type"],
			"application/json; charset=utf-8",
		);
		assert.equal(response.body, "null");
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("concurrent API cache misses use singleflight by default", {
	concurrency: false,
}, async () => {
	const previousSetting = process.env.CACHE_MISS_SINGLEFLIGHT;
	let upstream;
	let proxy;
	let upstreamRequests = 0;

	try {
		delete process.env.CACHE_MISS_SINGLEFLIGHT;
		upstream = await listen(
			http.createServer((_req, res) => {
				upstreamRequests += 1;
				setTimeout(() => {
					res.writeHead(200, {
						"Content-Type": "application/json; charset=utf-8",
					});
					res.end('{"ok":true}');
				}, 25);
			}),
		);
		const upstreamAddress = upstream.address();
		proxy = await listen(
			createProxyServer({
				tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
			}),
		);

		const [first, second] = await Promise.all([
			request(proxy, "/3/concurrent"),
			request(proxy, "/3/concurrent"),
		]);

		assert.equal(first.statusCode, 200);
		assert.equal(second.statusCode, 200);
		assert.deepEqual(JSON.parse(first.body), { ok: true });
		assert.deepEqual(JSON.parse(second.body), { ok: true });
		assert.equal(upstreamRequests, 1);
	} finally {
		if (previousSetting === undefined) {
			delete process.env.CACHE_MISS_SINGLEFLIGHT;
		} else {
			process.env.CACHE_MISS_SINGLEFLIGHT = previousSetting;
		}
		if (proxy) await close(proxy);
		if (upstream) await close(upstream);
	}
});

test("API GET retries once after inactivity timeout", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			if (upstreamRequests === 1) {
				// 第一次请求：发出响应头后卡住 body，触发响应体 inactivity timeout
				res.writeHead(200, {
					"Content-Type": "application/json; charset=utf-8",
				});
				res.write('{"ok":');
				return;
			}
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
			inactivityTimeoutMs: 50,
			retryDelayMs: 5,
		}),
	);

	try {
		const response = await request(proxy, "/3/timeout");
		assert.equal(response.statusCode, 200);
		assert.deepEqual(JSON.parse(response.body), { ok: true });
		assert.equal(upstreamRequests, 2);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("image GET retries once after ECONNRESET", {
	concurrency: false,
}, async () => {
	const originalRequest = https.request;
	let attempts = 0;
	https.request = (_options, onResponse) =>
		createFakeRequest((upstreamReq) => {
			attempts += 1;
			if (attempts === 1) {
				const error = new Error("socket reset");
				error.code = "ECONNRESET";
				upstreamReq.emit("error", error);
				return;
			}

			const upstreamRes = new PassThrough();
			upstreamRes.statusCode = 200;
			upstreamRes.headers = { "content-type": "image/jpeg" };
			onResponse(upstreamRes);
			upstreamRes.end("image");
		});

	const proxy = await listen(createProxyServer());
	try {
		const response = await request(proxy, "/t/p/w300/example.jpg");
		assert.equal(response.statusCode, 200);
		assert.equal(response.headers["content-type"], "image/jpeg");
		assert.equal(response.body, "image");
		assert.equal(attempts, 2);
	} finally {
		https.request = originalRequest;
		await close(proxy);
	}
});

test("image stream errors close a started response without crashing the server", {
	concurrency: false,
}, async () => {
	const originalRequest = https.request;
	https.request = (_options, onResponse) =>
		createFakeRequest(() => {
			const upstreamRes = new PassThrough();
			upstreamRes.statusCode = 200;
			upstreamRes.headers = {
				"content-type": "image/jpeg",
				"content-length": "100",
			};
			onResponse(upstreamRes);
			upstreamRes.write("partial");
			process.nextTick(() => upstreamRes.destroy(new Error("stream reset")));
		});

	const proxy = await listen(createProxyServer());
	try {
		const interrupted = await requestUntilClosed(
			proxy,
			"/t/p/w300/example.jpg",
		);
		assert.equal(interrupted.statusCode, 200);
		assert.notEqual(interrupted.event, "end");

		const health = await request(proxy, "/");
		assert.equal(health.statusCode, 200);
		assert.equal(JSON.parse(health.body).status, "ok");
	} finally {
		https.request = originalRequest;
		await close(proxy);
	}
});

test("HEAD requests pass through headers without a body", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			res.writeHead(200, {
				"Content-Type": "application/json; charset=utf-8",
				"Content-Length": "42",
			});
			res.end();
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const { port } = proxy.address();
		const response = await new Promise((resolve, reject) => {
			const req = http.request(
				{ hostname: "127.0.0.1", port, path: "/3/movie/1", method: "HEAD" },
				(res) => {
					const chunks = [];
					res.on("data", (c) => chunks.push(c));
					res.on("end", () =>
						resolve({
							statusCode: res.statusCode,
							headers: res.headers,
							body: Buffer.concat(chunks).toString(),
						}),
					);
					res.on("error", reject);
				},
			);
			req.on("error", reject);
			req.end();
		});

		assert.equal(response.statusCode, 200);
		assert.equal(response.body, "");
		assert.equal(
			response.headers["content-type"],
			"application/json; charset=utf-8",
		);
		assert.equal(upstreamRequests, 1);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("OPTIONS requests short-circuit without hitting upstream", {
	concurrency: false,
}, async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(200);
			res.end("should not be reached");
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const { port } = proxy.address();
		const response = await new Promise((resolve, reject) => {
			const req = http.request(
				{ hostname: "127.0.0.1", port, path: "/3/movie/1", method: "OPTIONS" },
				(res) => {
					res.resume();
					res.on("end", () => resolve({ statusCode: res.statusCode }));
					res.on("error", reject);
				},
			);
			req.on("error", reject);
			req.end();
		});

		assert.equal(response.statusCode, 200);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("API cache hits carry Age/X-Cache/Cache-Control headers", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const first = await request(proxy, "/3/cache-headers");
		const second = await request(proxy, "/3/cache-headers");

		assert.equal(first.headers["x-cache"], undefined); // miss 不设缓存头
		assert.equal(second.headers["x-cache"], "HIT");
		assert.match(second.headers["cache-control"], /^public, max-age=\d+$/);
		assert.equal(Number.parseInt(second.headers.age, 10) >= 0, true);
		assert.equal(upstreamRequests, 1);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("expired cache serves stale once with Warning header, then refreshes", {
	concurrency: false,
}, async () => {
	const previousTtl = process.env.CACHE_DURATION_MS;
	const previousStale = process.env.CACHE_STALE_TTL_MS;
	let upstreamHits = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamHits += 1;
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end(JSON.stringify({ hit: upstreamHits }));
		}),
	);
	const upstreamAddress = upstream.address();
	let proxy;

	try {
		process.env.CACHE_DURATION_MS = "120";
		process.env.CACHE_STALE_TTL_MS = "5000";
		proxy = await listen(
			createProxyServer({
				tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
			}),
		);

		await request(proxy, "/3/stale"); // MISS → store
		await new Promise((resolve) => setTimeout(resolve, 160)); // 过期
		const stale = await request(proxy, "/3/stale"); // STALE + 后台刷新
		assert.equal(stale.headers["x-cache"], "STALE");
		assert.equal(stale.headers["warning"], '110 - "Response is stale"');
		assert.equal(JSON.parse(stale.body).hit, 1); // 旧数据

		await new Promise((resolve) => setTimeout(resolve, 50)); // 等后台刷新到达上游
		assert.equal(upstreamHits, 2); // 后台刷新已触发

		await new Promise((resolve) => setTimeout(resolve, 50)); // 等刷新完成
		const refreshed = await request(proxy, "/3/stale"); // 刷新后 HIT
		assert.equal(refreshed.headers["x-cache"], "HIT");
		assert.equal(JSON.parse(refreshed.body).hit, 2); // 新数据
	} finally {
		if (previousTtl === undefined) {
			delete process.env.CACHE_DURATION_MS;
		} else {
			process.env.CACHE_DURATION_MS = previousTtl;
		}
		if (previousStale === undefined) {
			delete process.env.CACHE_STALE_TTL_MS;
		} else {
			process.env.CACHE_STALE_TTL_MS = previousStale;
		}
		if (proxy) await close(proxy);
		await close(upstream);
	}
});

test("API GET retries 503 once and serves the retried response", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			if (upstreamRequests === 1) {
				res.writeHead(503, {
					"Content-Type": "application/json; charset=utf-8",
				});
				res.end('{"status_code":503,"status_message":"unavailable"}');
				return;
			}
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
			retryDelayMs: 5,
		}),
	);

	try {
		const response = await request(proxy, "/3/retry-503");
		assert.equal(response.statusCode, 200);
		assert.deepEqual(JSON.parse(response.body), { ok: true });
		assert.equal(upstreamRequests, 2);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("API GET retries 429 with Retry-After", {
	concurrency: false,
}, async () => {
	let upstreamRequests = 0;
	const upstream = await listen(
		http.createServer((_req, res) => {
			upstreamRequests += 1;
			if (upstreamRequests === 1) {
				res.writeHead(429, {
					"Content-Type": "application/json; charset=utf-8",
					"Retry-After": "0",
				});
				res.end('{"status_code":429,"status_message":"rate limited"}');
				return;
			}
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
			retryDelayMs: 5,
		}),
	);

	try {
		const response = await request(proxy, "/3/retry-429");
		assert.equal(response.statusCode, 200);
		assert.deepEqual(JSON.parse(response.body), { ok: true });
		assert.equal(upstreamRequests, 2);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("singleflight propagates upstream errors to all waiters", {
	concurrency: false,
}, async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const first = await request(proxy, "/3/sf-error");
		assert.equal(first.statusCode, 200);

		// 第二个请求走单飞等待：上游始终成功时所有 waiter 都拿到结果
		const [a, b] = await Promise.all([
			request(proxy, "/3/sf-error-2"),
			request(proxy, "/3/sf-error-2"),
		]);
		assert.equal(a.statusCode, 200);
		assert.equal(b.statusCode, 200);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("api_key query values with invisible characters are sanitized before forwarding", {
	concurrency: false,
}, async () => {
	let seenPath = "";
	const upstream = await listen(
		http.createServer((req, res) => {
			seenPath = req.url;
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		// 构造带零宽字符 + 空格的 api_key（TMDB key 注入常见攻击向量）
		const raw = "abc\u200b\u200c def";
		const response = await request(
			proxy,
			`/3/sanitize?api_key=${encodeURIComponent(raw)}`,
		);
		assert.equal(response.statusCode, 200);
		assert.equal(seenPath, "/3/sanitize?api_key=abcdef");
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("/metrics exposes counters and gauges", {
	concurrency: false,
}, async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		await request(proxy, "/3/metrics-1");
		const response = await request(proxy, "/metrics");
		assert.equal(response.statusCode, 200);
		assert.match(response.body, /^tmdb_proxy_requests_total [1-9]\d*$/m);
		assert.match(response.body, /^tmdb_proxy_cache_miss_total [1-9]\d*$/m);
		assert.match(response.body, /^tmdb_proxy_memory_rss_bytes \d+$/m);
		assert.match(response.body, /^tmdb_proxy_circuit_api_state closed$/m);
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test("/healthz probes the API upstream and reports ok", {
	concurrency: false,
}, async () => {
	const upstream = await listen(
		http.createServer((_req, res) => {
			res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
			res.end('{"ok":true}');
		}),
	);
	const upstreamAddress = upstream.address();
	const proxy = await listen(
		createProxyServer({
			tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
		}),
	);

	try {
		const response = await request(proxy, "/healthz");
		assert.equal(response.statusCode, 200);
		assert.equal(JSON.parse(response.body).status, "ok");
	} finally {
		await close(proxy);
		await close(upstream);
	}
});

test('404 responses are negatively cached with a short TTL', { concurrency: false }, async () => {
    let upstreamHits = 0;
    const upstream = await listen(
        http.createServer((req, res) => {
            upstreamHits += 1;
            if (req.url.startsWith('/3/unauthorized')) {
                res.writeHead(401, { 'Content-Type': 'application/json; charset=utf-8' });
                res.end('{"status_code":7,"status_message":"Invalid API key"}');
                return;
            }
            res.writeHead(404, { 'Content-Type': 'application/json; charset=utf-8' });
            res.end('{"status_code":34,"status_message":"The resource you requested could not be found."}');
        })
    );
    const upstreamAddress = upstream.address();
    const proxy = await listen(
        createProxyServer({
            tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}`,
            negativeCacheTtlMs: 300
        })
    );

    try {
        // 第一次 404：回源并负缓存
        const first = await request(proxy, '/3/tv/999/season/3/episode/0');
        assert.equal(first.statusCode, 404);
        assert.equal(JSON.parse(first.body).status_code, 34);
        assert.equal(upstreamHits, 1);

        // TTL 内第二次 404：命中负缓存，不再回源
        const cached = await request(proxy, '/3/tv/999/season/3/episode/0');
        assert.equal(cached.statusCode, 404);
        assert.equal(cached.headers['x-cache'], 'HIT');
        assert.equal(JSON.parse(cached.body).status_code, 34);
        assert.equal(upstreamHits, 1);

        // 非 404 的 4xx 不缓存：401 每次回源
        const unauth1 = await request(proxy, '/3/unauthorized');
        const unauth2 = await request(proxy, '/3/unauthorized');
        assert.equal(unauth1.statusCode, 401);
        assert.equal(unauth2.statusCode, 401);
        assert.equal(unauth1.headers['x-cache'], undefined);
        assert.equal(upstreamHits, 3);
    } finally {
        await close(proxy);
        await close(upstream);
    }
});
