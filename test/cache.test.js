const assert = require("node:assert/strict");
const test = require("node:test");

const { TtlCache } = require("../src/cache");

function makeCache(options) {
	let now = 1000;
	const cache = new TtlCache({
		maxEntries: 100,
		staleTtlMs: 0,
		now: () => now,
		...options,
	});
	return {
		cache,
		tick: (ms) => {
			now += ms;
		},
	};
}

test("get returns fresh entries and undefined after expiry", () => {
	const { cache, tick } = makeCache();
	cache.set("k", { data: "v", headers: {}, expiry: 2000, sizeBytes: 1 });

	assert.equal(cache.get("k").data, "v");
	tick(1001); // now = 2001 > expiry 2000
	assert.equal(cache.get("k"), undefined);
});

test("getStale serves expired entries inside the stale window", () => {
	const { cache, tick } = makeCache({ staleTtlMs: 5000 });
	cache.set("k", { data: "v", headers: {}, expiry: 2000, sizeBytes: 1 });

	tick(1001); // 过期 1ms，仍在 stale 窗口
	assert.equal(cache.get("k"), undefined);
	assert.equal(cache.getStale("k").data, "v");

	tick(5000); // 超过 stale 窗口
	assert.equal(cache.getStale("k"), undefined);
});

test("byte budget evicts oldest-expiry entries before insert", () => {
	const { cache } = makeCache({ maxBytes: 100 });
	cache.set("a", { data: "a", headers: {}, expiry: 3000, sizeBytes: 60 });
	cache.set("b", { data: "b", headers: {}, expiry: 2000, sizeBytes: 40 });
	// 已用 100 字节；再插入 10 字节需淘汰最早过期的 b
	cache.set("c", { data: "c", headers: {}, expiry: 4000, sizeBytes: 10 });

	assert.equal(cache.get("a").data, "a");
	assert.equal(cache.get("b"), undefined);
	assert.equal(cache.get("c").data, "c");
	assert.equal(cache.totalBytes, 70);
});

test("entry count budget evicts beyond maxEntries", () => {
	const { cache } = makeCache({ maxEntries: 2 });
	cache.set("a", { data: "a", headers: {}, expiry: 3000, sizeBytes: 1 });
	cache.set("b", { data: "b", headers: {}, expiry: 2000, sizeBytes: 1 });
	cache.set("c", { data: "c", headers: {}, expiry: 4000, sizeBytes: 1 });

	assert.equal(cache.size, 2);
	assert.equal(cache.get("a").data, "a");
	assert.equal(cache.get("b"), undefined);
	assert.equal(cache.get("c").data, "c");
});

test("replacing an entry updates byte accounting", () => {
	const { cache } = makeCache({ maxBytes: 100 });
	cache.set("k", { data: "a", headers: {}, expiry: 2000, sizeBytes: 40 });
	cache.set("k", { data: "bb", headers: {}, expiry: 2000, sizeBytes: 60 });

	assert.equal(cache.totalBytes, 60);
	assert.equal(cache.get("k").data, "bb");
});

test("cleanup removes dead entries but keeps stale-window entries", () => {
	const { cache, tick } = makeCache({ staleTtlMs: 5000 });
	cache.set("fresh", { data: "f", headers: {}, expiry: 10000, sizeBytes: 1 });
	cache.set("stale", { data: "s", headers: {}, expiry: 4500, sizeBytes: 1 });
	cache.set("dead", { data: "d", headers: {}, expiry: 1500, sizeBytes: 1 });

	tick(6000); // now = 7000：fresh 未过期；stale 过期 2.5s（窗口内）；dead 过期 5.5s（窗口外）
	cache.cleanup();

	assert.equal(cache.get("fresh").data, "f");
	assert.equal(cache.getStale("stale").data, "s");
	assert.equal(cache.getStale("dead"), undefined);
	assert.equal(cache.size, 2);
});
