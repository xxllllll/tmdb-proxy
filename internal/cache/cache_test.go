package cache

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

func TestMemCacheSIEVEAndFreshness(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }

	// Budget holds roughly 2 entries (~300 bytes each).
	mc := NewMemCacheWithClock(700, clock)

	mkEntry := func(key string, payloadLen int, freshSec, staleSec int64) *Entry {
		return &Entry{
			Meta: Meta{
				Key:        key,
				Status:     200,
				StoredAt:   now.Unix(),
				ExpiresAt:  now.Unix() + freshSec,
				StaleUntil: now.Unix() + freshSec + staleSec,
			},
			Body: bytes.Repeat([]byte("a"), payloadLen),
		}
	}

	mc.Set(mkEntry("hot", 150, 60, 120))
	mc.Set(mkEntry("cold", 150, 60, 120))

	// Touch "hot" so SIEVE sets visited=true; inserting "new" should evict "cold" first.
	if e, st := mc.Get("hot"); st != StateFresh || e == nil {
		t.Fatalf("expected hot fresh hit, got st=%v", st)
	}
	mc.Set(mkEntry("new", 150, 60, 120))

	if _, st := mc.Get("hot"); st != StateFresh {
		t.Fatal("expected hot entry to survive SIEVE eviction")
	}
	if _, st := mc.Get("cold"); st != StateMiss {
		t.Fatal("expected cold entry to be evicted")
	}

	// Advance into stale window.
	now = now.Add(70 * time.Second)
	if _, st := mc.Get("hot"); st != StateStale {
		t.Fatalf("expected stale state, got %v", st)
	}

	// 304 refresh moves it back to fresh.
	if !mc.RefreshMeta("hot", now.Unix(), now.Unix()+60, now.Unix()+180) {
		t.Fatal("expected RefreshMeta to succeed")
	}
	if _, st := mc.Get("hot"); st != StateFresh {
		t.Fatalf("expected fresh after RefreshMeta, got %v", st)
	}

	// Advance past stale window -> dead.
	now = now.Add(200 * time.Second)
	if _, st := mc.Get("hot"); st != StateMiss {
		t.Fatalf("expected miss past stale window, got %v", st)
	}
}

func TestMemCacheConcurrentAccess(t *testing.T) {
	mc := NewMemCache(64 * 1024)
	now := time.Now().Unix()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				key := fmt.Sprintf("k-%d-%d", id%2, i%50)
				mc.Set(&Entry{
					Meta: Meta{
						Key:        key,
						Status:     200,
						StoredAt:   now,
						ExpiresAt:  now + 300,
						StaleUntil: now + 600,
					},
					Body: []byte("payload-bytes"),
				})
				_, _ = mc.Get(key)
				mc.RefreshMeta(key, now, now+300, now+600)
			}
		}(g)
	}
	wg.Wait()
	if _, bytesUsed := mc.Stats(); bytesUsed > 64*1024 {
		t.Fatalf("mem cache exceeded max bytes: %d", bytesUsed)
	}
}

func TestMemCacheMultiShardConcurrent(t *testing.T) {
	const budget = 2 * 1024 * 1024 // 2 MiB -> enables 32 shards
	mc := NewMemCache(budget)
	if len(mc.shards) != memNumShards {
		t.Fatalf("expected %d shards, got %d", memNumShards, len(mc.shards))
	}

	now := time.Now().Unix()
	payload := bytes.Repeat([]byte("z"), 4096)

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 150 {
				key := fmt.Sprintf("tmdb_api:/3/movie/%d?p=%d", id*1000+i, i%7)
				mc.Set(&Entry{
					Meta: Meta{
						Key:        key,
						Status:     200,
						StoredAt:   now,
						ExpiresAt:  now + 300,
						StaleUntil: now + 600,
					},
					Body: payload,
				})
				_, _ = mc.Get(key)
				mc.RefreshMeta(key, now, now+600, now+1200)
			}
		}(g)
	}
	wg.Wait()

	entries, bytesUsed := mc.Stats()
	if entries == 0 || bytesUsed > budget {
		t.Fatalf("unexpected sharded stats: entries=%d bytes=%d budget=%d", entries, bytesUsed, budget)
	}

	// Verify deterministic hit across multiple shards after concurrent load settles.
	for i := range 32 {
		key := fmt.Sprintf("verify-shard-%d", i)
		mc.Set(&Entry{
			Meta: Meta{
				Key:        key,
				Status:     200,
				StoredAt:   now,
				ExpiresAt:  now + 300,
				StaleUntil: now + 600,
			},
			Body: []byte("ok"),
		})
		if e, st := mc.Get(key); st != StateFresh || e == nil || string(e.Body) != "ok" {
			t.Fatalf("expected fresh hit for %s, got st=%v", key, st)
		}
	}
}

func TestDiskCachePersistenceStreamAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }

	dc, err := NewDiskCacheWithClock(dir, 5000, nil, clock)
	if err != nil {
		t.Fatalf("NewDiskCache: %v", err)
	}

	// Put bytes and verify reload across restart.
	e1 := &Entry{
		Meta: Meta{
			Key:         "tmdb_api:/3/movie/1",
			Status:      200,
			ContentType: "application/json",
			ETag:        `"v1"`,
			StoredAt:    now.Unix(),
			ExpiresAt:   now.Unix() + 100,
			StaleUntil:  now.Unix() + 200,
		},
		Body: []byte(`{"id":1}`),
	}
	if err := dc.PutBytes(e1, 1024*1024); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}

	// Stream write an image.
	imgMeta := Meta{
		Key:         "tmdb_image:/t/p/original/poster.jpg",
		Status:      200,
		ContentType: "image/jpeg",
		StoredAt:    now.Unix(),
		ExpiresAt:   now.Unix() + 1000,
		StaleUntil:  now.Unix() + 2000,
	}
	dw, err := dc.NewWriter(imgMeta, 4096)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	imgPayload := bytes.Repeat([]byte{0xFF, 0xD8}, 600) // 1200B
	if _, err := dw.Write(imgPayload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := dw.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	dc.Close()

	// Re-open on same dir: both entries must survive restart.
	dc2, err := NewDiskCacheWithClock(dir, 2000, nil, clock)
	if err != nil {
		t.Fatalf("reopen NewDiskCache: %v", err)
	}
	defer dc2.Close()

	got, st, err := dc2.GetBytes(e1.Meta.Key)
	if err != nil || st != StateFresh || string(got.Body) != `{"id":1}` {
		t.Fatalf("GetBytes after restart failed: got=%+v st=%v err=%v", got, st, err)
	}

	stream, st, err := dc2.Open(imgMeta.Key)
	if err != nil || st != StateFresh {
		t.Fatalf("Open image after restart failed: st=%v err=%v", st, err)
	}
	readImg, _ := io.ReadAll(stream)
	_ = stream.Close()
	if !bytes.Equal(readImg, imgPayload) {
		t.Fatalf("image body mismatch: got %d bytes, want %d", len(readImg), len(imgPayload))
	}

	// Write another 1200B entry to exceed 2000B limit and verify PruneOnce evicts oldest.
	olderPath := dc2.pathForKey(imgMeta.Key)
	oldTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(olderPath, oldTime, oldTime)

	newer := &Entry{
		Meta: Meta{
			Key:        "tmdb_image:/t/p/original/newer.jpg",
			Status:     200,
			StoredAt:   now.Unix(),
			ExpiresAt:  now.Unix() + 1000,
			StaleUntil: now.Unix() + 2000,
		},
		Body: bytes.Repeat([]byte("x"), 1200),
	}
	if err := dc2.PutBytes(newer, 4096); err != nil {
		t.Fatalf("PutBytes newer: %v", err)
	}
	dc2.PruneOnce()

	if _, bytesLeft := dc2.Stats(); bytesLeft > 2000 {
		t.Fatalf("expected disk bytes <= 2000 after prune, got %d", bytesLeft)
	}
	if _, st, _ := dc2.Open(imgMeta.Key); st != StateMiss {
		t.Fatalf("expected oldest image to be evicted, got st=%v", st)
	}
	if _, st, _ := dc2.GetBytes(newer.Meta.Key); st != StateFresh {
		t.Fatalf("expected newer image to remain, got st=%v", st)
	}
}
