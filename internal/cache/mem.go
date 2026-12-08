package cache

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	memNumShards       = 32
	memMinShardedBytes = memNumShards * 4096 // 128 KiB threshold for 32-way sharding
)

type sieveNode struct {
	key     string
	entry   *Entry
	size    int64
	visited atomic.Bool
	prev    *sieveNode
	next    *sieveNode
}

type sieveShard struct {
	mu       sync.RWMutex
	maxBytes int64
	bytes    int64
	items    map[string]*sieveNode
	head     *sieveNode
	tail     *sieveNode
	hand     *sieveNode
	now      func() time.Time
}

func (s *sieveShard) init(maxBytes int64, now func() time.Time) {
	s.maxBytes = maxBytes
	s.items = make(map[string]*sieveNode)
	s.now = now
}

func (s *sieveShard) get(key string) (*Entry, State) {
	s.mu.RLock()
	node, ok := s.items[key]
	if !ok {
		s.mu.RUnlock()
		return nil, StateMiss
	}
	entry := node.entry
	st := entry.Meta.StateAt(s.now())
	if st != StateMiss {
		node.visited.Store(true)
	}
	s.mu.RUnlock()
	if st == StateMiss {
		return nil, StateMiss
	}
	return entry, st
}

func (s *sieveShard) set(entry *Entry) {
	size := entry.SizeBytes()
	if size > s.maxBytes {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if node, ok := s.items[entry.Meta.Key]; ok {
		s.bytes += size - node.size
		node.entry = entry
		node.size = size
		node.visited.Store(true)
		for s.bytes > s.maxBytes && len(s.items) > 1 {
			s.evictOneLocked(entry.Meta.Key)
		}
		return
	}

	for s.bytes+size > s.maxBytes && len(s.items) > 0 {
		s.evictOneLocked("")
	}

	node := &sieveNode{
		key:   entry.Meta.Key,
		entry: entry,
		size:  size,
		next:  s.head,
	}
	if s.head != nil {
		s.head.prev = node
	} else {
		s.tail = node
	}
	s.head = node
	s.items[node.key] = node
	s.bytes += size
}

func (s *sieveShard) refreshMeta(key string, storedAt, expiresAt, staleUntil int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	node, ok := s.items[key]
	if !ok {
		return false
	}
	updated := &Entry{
		Meta: node.entry.Meta,
		Body: node.entry.Body,
	}
	updated.Meta.StoredAt = storedAt
	updated.Meta.ExpiresAt = expiresAt
	updated.Meta.StaleUntil = staleUntil
	node.entry = updated
	node.visited.Store(true)
	return true
}

func (s *sieveShard) del(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if node, ok := s.items[key]; ok {
		s.removeLocked(node)
	}
}

func (s *sieveShard) stats() (entries int, bytes int64) {
	s.mu.RLock()
	entries = len(s.items)
	bytes = s.bytes
	s.mu.RUnlock()
	return entries, bytes
}

func (s *sieveShard) evictOneLocked(skipKey string) {
	if len(s.items) == 0 {
		return
	}
	now := s.now()
	o := s.hand
	if o == nil {
		o = s.tail
	}
	maxSteps := len(s.items)*2 + 2
	for steps := 0; steps < maxSteps && o != nil; steps++ {
		if o.key != skipKey {
			if o.entry.Meta.StateAt(now) == StateMiss {
				s.hand = o.prev
				s.removeLocked(o)
				return
			}
			if !o.visited.Load() {
				s.hand = o.prev
				s.removeLocked(o)
				return
			}
			o.visited.Store(false)
		}
		o = o.prev
		if o == nil {
			o = s.tail
		}
	}
	victim := s.tail
	if victim != nil && victim.key == skipKey {
		victim = victim.prev
	}
	if victim != nil {
		s.hand = victim.prev
		s.removeLocked(victim)
	}
}

func (s *sieveShard) removeLocked(node *sieveNode) {
	if s.hand == node {
		s.hand = node.prev
	}
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		s.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		s.tail = node.prev
	}
	node.prev = nil
	node.next = nil
	delete(s.items, node.key)
	s.bytes -= node.size
	if s.bytes < 0 {
		s.bytes = 0
	}
}

// MemCache is a thread-safe sharded in-memory cache using the SIEVE eviction algorithm.
// Reads only take a shard RLock and set an atomic visited bit; evictions are O(1) amortized
// and naturally resist one-hit scan pollution.
type MemCache struct {
	maxBytes  int64
	shards    []sieveShard
	shardMask uint64
}

func NewMemCache(maxBytes int64) *MemCache {
	return NewMemCacheWithClock(maxBytes, time.Now)
}

func NewMemCacheWithClock(maxBytes int64, now func() time.Time) *MemCache {
	if now == nil {
		now = time.Now
	}
	if maxBytes <= 0 {
		return &MemCache{}
	}

	n := 1
	if maxBytes >= memMinShardedBytes {
		n = memNumShards
	}
	perShard := maxBytes / int64(n)
	shards := make([]sieveShard, n)
	for i := range shards {
		shards[i].init(perShard, now)
	}
	return &MemCache{
		maxBytes:  maxBytes,
		shards:    shards,
		shardMask: uint64(n - 1),
	}
}

func (c *MemCache) shardFor(key string) *sieveShard {
	if len(c.shards) == 1 {
		return &c.shards[0]
	}
	return &c.shards[hashKey(key)&c.shardMask]
}

// Get returns a fresh or stale entry if present. Dead entries return StateMiss.
func (c *MemCache) Get(key string) (*Entry, State) {
	if len(c.shards) == 0 {
		return nil, StateMiss
	}
	return c.shardFor(key).get(key)
}

// Set inserts or replaces an entry, evicting via SIEVE until within the shard byte budget.
func (c *MemCache) Set(entry *Entry) {
	if len(c.shards) == 0 || entry == nil {
		return
	}
	c.shardFor(entry.Meta.Key).set(entry)
}

// RefreshMeta updates timestamps for an existing entry (used on 304 Not Modified).
func (c *MemCache) RefreshMeta(key string, storedAt, expiresAt, staleUntil int64) bool {
	if len(c.shards) == 0 {
		return false
	}
	return c.shardFor(key).refreshMeta(key, storedAt, expiresAt, staleUntil)
}

func (c *MemCache) Delete(key string) {
	if len(c.shards) == 0 {
		return
	}
	c.shardFor(key).del(key)
}

func (c *MemCache) Stats() (entries int, bytes int64) {
	for i := range c.shards {
		e, b := c.shards[i].stats()
		entries += e
		bytes += b
	}
	return entries, bytes
}

// hashKey computes an inline zero-allocation FNV-1a 64-bit hash.
func hashKey(key string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return h
}
