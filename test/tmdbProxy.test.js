const assert = require('node:assert/strict');
const http = require('node:http');
const https = require('node:https');
const { PassThrough } = require('node:stream');
const test = require('node:test');
const axios = require('axios');

const { createTmdbProxyHandler } = require('../src/tmdbProxy');

async function listen(server) {
    await new Promise((resolve, reject) => {
        server.once('error', reject);
        server.listen(0, '127.0.0.1', resolve);
    });
    return server;
}

async function close(server) {
    if (!server.listening) return;
    await new Promise((resolve, reject) => {
        server.close((error) => (error ? reject(error) : resolve()));
    });
}

function request(server, path) {
    const { port } = server.address();
    return new Promise((resolve, reject) => {
        const req = http.get({ hostname: '127.0.0.1', port, path }, (res) => {
            const chunks = [];
            res.on('data', (chunk) => chunks.push(chunk));
            res.on('end', () => {
                resolve({
                    statusCode: res.statusCode,
                    headers: res.headers,
                    body: Buffer.concat(chunks).toString('utf8')
                });
            });
            res.on('error', reject);
        });
        req.on('error', reject);
    });
}

function requestUntilClosed(server, path) {
    const { port } = server.address();
    return new Promise((resolve) => {
        const req = http.get({ hostname: '127.0.0.1', port, path }, (res) => {
            let settled = false;
            const finish = (event) => {
                if (settled) return;
                settled = true;
                resolve({ event, statusCode: res.statusCode });
            };
            res.resume();
            res.on('end', () => finish('end'));
            res.on('aborted', () => finish('aborted'));
            res.on('error', () => finish('error'));
        });
        req.on('error', () => resolve({ event: 'request-error' }));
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
    requestStream.once('finish', () => process.nextTick(() => onFinish(requestStream)));
    return requestStream;
}

test('API text responses preserve body and content type after a cache hit', { concurrency: false }, async () => {
    let upstreamRequests = 0;
    const upstream = await listen(
        http.createServer((_req, res) => {
            upstreamRequests += 1;
            res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' });
            res.end('plain upstream response');
        })
    );
    const upstreamAddress = upstream.address();
    const proxy = await listen(
        createProxyServer({ tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}` })
    );

    try {
        const first = await request(proxy, '/3/text');
        const cached = await request(proxy, '/3/text');

        assert.equal(first.statusCode, 200);
        assert.equal(first.headers['content-type'], 'text/plain; charset=utf-8');
        assert.equal(first.body, 'plain upstream response');
        assert.equal(cached.statusCode, 200);
        assert.equal(cached.headers['content-type'], 'text/plain; charset=utf-8');
        assert.equal(cached.body, 'plain upstream response');
        assert.equal(upstreamRequests, 1);
    } finally {
        await close(proxy);
        await close(upstream);
    }
});

test('API JSON null responses are not converted to empty bodies', { concurrency: false }, async () => {
    const upstream = await listen(
        http.createServer((_req, res) => {
            res.writeHead(200, { 'Content-Type': 'application/json; charset=utf-8' });
            res.end('null');
        })
    );
    const upstreamAddress = upstream.address();
    const proxy = await listen(
        createProxyServer({ tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}` })
    );

    try {
        const response = await request(proxy, '/3/null');
        assert.equal(response.statusCode, 200);
        assert.equal(response.headers['content-type'], 'application/json; charset=utf-8');
        assert.equal(response.body, 'null');
    } finally {
        await close(proxy);
        await close(upstream);
    }
});

test('concurrent API cache misses use singleflight by default', { concurrency: false }, async () => {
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
                    res.writeHead(200, { 'Content-Type': 'application/json; charset=utf-8' });
                    res.end('{"ok":true}');
                }, 25);
            })
        );
        const upstreamAddress = upstream.address();
        proxy = await listen(
            createProxyServer({ tmdbApiBaseUrl: `http://127.0.0.1:${upstreamAddress.port}` })
        );

        const [first, second] = await Promise.all([
            request(proxy, '/3/concurrent'),
            request(proxy, '/3/concurrent')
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

test('API GET retries once after ETIMEDOUT', { concurrency: false }, async () => {
    const originalRequest = axios.request;
    let attempts = 0;
    axios.request = async () => {
        attempts += 1;
        if (attempts === 1) {
            const error = new Error('connection timed out');
            error.code = 'ETIMEDOUT';
            throw error;
        }
        return {
            status: 200,
            headers: { 'content-type': 'application/json; charset=utf-8' },
            data: { ok: true }
        };
    };

    const proxy = await listen(createProxyServer({ cacheMissSingleflight: false }));
    try {
        const response = await request(proxy, '/3/timeout');
        assert.equal(response.statusCode, 200);
        assert.deepEqual(JSON.parse(response.body), { ok: true });
        assert.equal(attempts, 2);
    } finally {
        axios.request = originalRequest;
        await close(proxy);
    }
});

test('image GET retries once after ECONNRESET', { concurrency: false }, async () => {
    const originalRequest = https.request;
    let attempts = 0;
    https.request = (_options, onResponse) =>
        createFakeRequest((upstreamReq) => {
            attempts += 1;
            if (attempts === 1) {
                const error = new Error('socket reset');
                error.code = 'ECONNRESET';
                upstreamReq.emit('error', error);
                return;
            }

            const upstreamRes = new PassThrough();
            upstreamRes.statusCode = 200;
            upstreamRes.headers = { 'content-type': 'image/jpeg' };
            onResponse(upstreamRes);
            upstreamRes.end('image');
        });

    const proxy = await listen(createProxyServer());
    try {
        const response = await request(proxy, '/t/p/w300/example.jpg');
        assert.equal(response.statusCode, 200);
        assert.equal(response.headers['content-type'], 'image/jpeg');
        assert.equal(response.body, 'image');
        assert.equal(attempts, 2);
    } finally {
        https.request = originalRequest;
        await close(proxy);
    }
});

test('image stream errors close a started response without crashing the server', { concurrency: false }, async () => {
    const originalRequest = https.request;
    https.request = (_options, onResponse) =>
        createFakeRequest(() => {
            const upstreamRes = new PassThrough();
            upstreamRes.statusCode = 200;
            upstreamRes.headers = {
                'content-type': 'image/jpeg',
                'content-length': '100'
            };
            onResponse(upstreamRes);
            upstreamRes.write('partial');
            process.nextTick(() => upstreamRes.destroy(new Error('stream reset')));
        });

    const proxy = await listen(createProxyServer());
    try {
        const interrupted = await requestUntilClosed(proxy, '/t/p/w300/example.jpg');
        assert.equal(interrupted.statusCode, 200);
        assert.notEqual(interrupted.event, 'end');

        const health = await request(proxy, '/');
        assert.equal(health.statusCode, 200);
        assert.equal(JSON.parse(health.body).status, 'ok');
    } finally {
        https.request = originalRequest;
        await close(proxy);
    }
});
