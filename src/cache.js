// 进程内 TTL 缓存。
// 特性：
// - 按条目数 + 总字节数双重预算，set 前淘汰最早过期的条目
// - 过期条目保留 staleTtlMs 供 stale-while-revalidate 使用（staleTtlMs=0 时立即删除）
// - storedAt 记录存储时刻，用于输出 Age 缓存头

class TtlCache {
	/**
	 * @param {object} options
	 * @param {number} options.maxEntries 最大条目数
	 * @param {number} [options.maxBytes] 最大总字节数（Infinity 表示不限）
	 * @param {number} [options.staleTtlMs] 过期后保留为 stale 的时长，0 表示不留
	 * @param {() => number} [options.now] 时钟注入，便于测试
	 */
	constructor({
		maxEntries,
		maxBytes = Infinity,
		staleTtlMs = 0,
		now = Date.now,
	}) {
		this.map = new Map();
		this.maxEntries = maxEntries;
		this.maxBytes = maxBytes;
		this.staleTtlMs = staleTtlMs;
		this._now = now;
		this.bytes = 0;
	}

	/** 返回新鲜条目；过期条目保留在内部（stale 窗口内可供 getStale 使用），由 cleanup 清理。 */
	get(key) {
		const entry = this.map.get(key);
		if (!entry) return undefined;
		if (this._now() < entry.expiry) return entry;
		return undefined;
	}

	/** 返回新鲜条目，或仍在 stale 窗口内的过期条目；超出窗口则删除。 */
	getStale(key) {
		const entry = this.map.get(key);
		if (!entry) return undefined;
		const now = this._now();
		if (now < entry.expiry) return entry;
		if (this.staleTtlMs > 0 && now - entry.expiry <= this.staleTtlMs) {
			return entry;
		}
		this.map.delete(key);
		this.bytes -= entry.sizeBytes || 0;
		return undefined;
	}

	/**
	 * @param {string} key
	 * @param {{data: unknown, headers: object, expiry: number, sizeBytes?: number}} entry
	 */
	set(key, entry) {
		const sizeBytes = entry.sizeBytes ?? 0;
		this.ensureCapacity(sizeBytes);

		const previous = this.map.get(key);
		if (previous) this.bytes -= previous.sizeBytes || 0;

		this.map.set(key, {
			...entry,
			sizeBytes,
			storedAt: this._now(),
		});
		this.bytes += sizeBytes;
	}

	delete(key) {
		const entry = this.map.get(key);
		if (!entry) return false;
		this.map.delete(key);
		this.bytes -= entry.sizeBytes || 0;
		return true;
	}

	// 在写入新条目（将占用 additional 字节）前淘汰，直到预算满足。
	// 淘汰顺序：最早过期的优先淘汰。
	ensureCapacity(additional) {
		if (
			this.map.size < this.maxEntries &&
			this.bytes + additional <= this.maxBytes
		) {
			return;
		}
		const entries = Array.from(this.map.entries()).sort(
			(a, b) => a[1].expiry - b[1].expiry,
		);
		for (const [key, entry] of entries) {
			if (
				this.map.size < this.maxEntries &&
				this.bytes + additional <= this.maxBytes
			) {
				break;
			}
			this.map.delete(key);
			this.bytes -= entry.sizeBytes || 0;
		}
	}

	// 清理彻底死亡的条目（新鲜或仍在 stale 窗口内的保留）。
	cleanup() {
		const now = this._now();
		const keepAsStale = (entry) =>
			this.staleTtlMs > 0 && now - entry.expiry <= this.staleTtlMs;
		for (const [key, entry] of this.map) {
			if (now < entry.expiry || keepAsStale(entry)) continue;
			this.map.delete(key);
			this.bytes -= entry.sizeBytes || 0;
		}
	}

	get size() {
		return this.map.size;
	}

	get totalBytes() {
		return this.bytes;
	}
}

module.exports = { TtlCache };
