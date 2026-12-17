package cache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	diskMagic      = "MPC1"
	diskHeaderSize = 8 // 4B magic + 4B uint32 meta length
	maxMetaBytes   = 64 * 1024
	touchInterval  = time.Hour
	pruneInterval  = 10 * time.Minute
)

// ErrEntryTooLarge indicates a response exceeded the configured single-entry byte cap.
var ErrEntryTooLarge = errors.New("cache entry exceeds max size")

// DiskStream provides streaming read access to a cached file's raw body.
type DiskStream struct {
	Meta     Meta
	BodySize int64
	file     *os.File
}

func (s *DiskStream) Read(p []byte) (int, error) {
	return s.file.Read(p)
}

func (s *DiskStream) Close() error {
	return s.file.Close()
}

// DiskWriter streams raw response bytes into a temp file and atomically commits on completion.
type DiskWriter struct {
	cache      *DiskCache
	key        string
	tmpPath    string
	finalPath  string
	file       *os.File
	headerSize int64
	written    int64
	maxBytes   int64
	closed     bool
}

func (w *DiskWriter) Write(p []byte) (int, error) {
	if w.maxBytes > 0 && w.written+int64(len(p)) > w.maxBytes {
		return 0, ErrEntryTooLarge
	}
	n, err := w.file.Write(p)
	w.written += int64(n)
	return n, err
}

// Commit finalizes the temp file and atomically moves it into the cache directory.
func (w *DiskWriter) Commit() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if err := w.file.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(w.finalPath), 0o755); err != nil {
		_ = os.Remove(w.tmpPath)
		return err
	}
	var oldSize int64
	var existed bool
	if info, err := os.Stat(w.finalPath); err == nil {
		oldSize = info.Size()
		existed = true
	}
	if err := os.Rename(w.tmpPath, w.finalPath); err != nil {
		_ = os.Remove(w.tmpPath)
		return err
	}
	newSize := w.headerSize + w.written
	if existed {
		w.cache.bytes.Add(newSize - oldSize)
	} else {
		w.cache.entries.Add(1)
		w.cache.bytes.Add(newSize)
	}
	w.cache.maybeTriggerPrune()
	return nil
}

// Abort closes and deletes the uncommitted temp file.
func (w *DiskWriter) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	_ = w.file.Close()
	_ = os.Remove(w.tmpPath)
}

// DiskCache is a persistent two-level hashed file cache inspired by Nginx proxy_cache.
// Files are written atomically via temp+rename and pruned in the background by expiry and mtime.
type DiskCache struct {
	dir      string
	tmpDir   string
	maxBytes int64
	now      func() time.Time
	logger   *slog.Logger

	entries atomic.Int64
	bytes   atomic.Int64

	pruneMu sync.Mutex
	pruneCh chan struct{}
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

func NewDiskCache(dir string, maxBytes int64, logger *slog.Logger) (*DiskCache, error) {
	return NewDiskCacheWithClock(dir, maxBytes, logger, time.Now)
}

func NewDiskCacheWithClock(dir string, maxBytes int64, logger *slog.Logger, now func() time.Time) (*DiskCache, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	tmpDir := filepath.Join(dir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir %s: %w", dir, err)
	}
	// Clean leftover temp files from any previous abrupt shutdown.
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			_ = os.Remove(filepath.Join(tmpDir, e.Name()))
		}
	}

	c := &DiskCache{
		dir:      dir,
		tmpDir:   tmpDir,
		maxBytes: maxBytes,
		now:      now,
		logger:   logger,
		pruneCh:  make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}

	c.wg.Add(1)
	go c.pruneLoop()
	// Run an initial scan/prune right away to populate stats accurately.
	c.triggerPrune()

	return c, nil
}

func (c *DiskCache) Close() {
	close(c.stopCh)
	c.wg.Wait()
}

func (c *DiskCache) Stats() (entries, bytes int64) {
	return c.entries.Load(), c.bytes.Load()
}

func (c *DiskCache) pathForKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(c.dir, h[:2], h[2:4], h)
}

// Open returns a streaming reader positioned at the start of the cached body.
func (c *DiskCache) Open(key string) (*DiskStream, State, error) {
	if c == nil {
		return nil, StateMiss, nil
	}
	path := c.pathForKey(key)
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, StateMiss, nil
		}
		return nil, StateMiss, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, StateMiss, err
	}

	meta, headerLen, err := readMeta(f)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, StateMiss, nil
	}
	if meta.Key != key {
		_ = f.Close()
		return nil, StateMiss, nil
	}

	now := c.now()
	st := meta.StateAt(now)
	if st == StateMiss {
		_ = f.Close()
		return nil, StateMiss, nil
	}

	// Periodically bump mtime so hot files survive LRU eviction without write amplification.
	if now.Sub(info.ModTime()) > touchInterval {
		_ = os.Chtimes(path, now, now)
	}

	bodySize := info.Size() - headerLen
	if bodySize < 0 {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, StateMiss, nil
	}

	return &DiskStream{
		Meta:     meta,
		BodySize: bodySize,
		file:     f,
	}, st, nil
}

// GetBytes reads an entire cached entry into memory (used for API responses).
func (c *DiskCache) GetBytes(key string) (*Entry, State, error) {
	stream, st, err := c.Open(key)
	if err != nil || st == StateMiss || stream == nil {
		return nil, StateMiss, err
	}
	defer stream.Close()

	body, err := io.ReadAll(stream)
	if err != nil {
		return nil, StateMiss, err
	}
	return &Entry{
		Meta: stream.Meta,
		Body: body,
	}, st, nil
}

// NewWriter opens a temp file and writes the entry header, ready to stream body bytes.
func (c *DiskCache) NewWriter(meta Meta, maxBodyBytes int64) (*DiskWriter, error) {
	if c == nil {
		return nil, errors.New("disk cache disabled")
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if len(metaJSON) > maxMetaBytes {
		return nil, fmt.Errorf("cache meta too large: %d", len(metaJSON))
	}

	f, err := os.CreateTemp(c.tmpDir, "entry-*")
	if err != nil {
		return nil, err
	}

	var hdr [diskHeaderSize]byte
	copy(hdr[:4], diskMagic)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(metaJSON)))

	if _, err := f.Write(hdr[:]); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	if _, err := f.Write(metaJSON); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}

	return &DiskWriter{
		cache:      c,
		key:        meta.Key,
		tmpPath:    f.Name(),
		finalPath:  c.pathForKey(meta.Key),
		file:       f,
		headerSize: int64(diskHeaderSize + len(metaJSON)),
		maxBytes:   maxBodyBytes,
	}, nil
}

// PutBytes atomically stores an in-memory entry to disk.
func (c *DiskCache) PutBytes(entry *Entry, maxBodyBytes int64) error {
	if c == nil || entry == nil {
		return nil
	}
	w, err := c.NewWriter(entry.Meta, maxBodyBytes)
	if err != nil {
		return err
	}
	if _, err := w.Write(entry.Body); err != nil {
		w.Abort()
		return err
	}
	return w.Commit()
}

// Delete removes a cached entry from disk if present.
func (c *DiskCache) Delete(key string) error {
	if c == nil {
		return nil
	}
	path := c.pathForKey(key)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	c.entries.Add(-1)
	c.bytes.Add(-info.Size())
	return nil
}

// RefreshMeta rewrites metadata timestamps for an existing disk entry (used on 304 Not Modified).
func (c *DiskCache) RefreshMeta(key string, storedAt, expiresAt, staleUntil int64) error {
	if c == nil {
		return nil
	}
	stream, st, err := c.Open(key)
	if err != nil || st == StateMiss || stream == nil {
		return err
	}
	meta := stream.Meta
	meta.StoredAt = storedAt
	meta.ExpiresAt = expiresAt
	meta.StaleUntil = staleUntil

	w, err := c.NewWriter(meta, 0)
	if err != nil {
		_ = stream.Close()
		return err
	}
	if _, err := io.Copy(w, stream); err != nil {
		_ = stream.Close()
		w.Abort()
		return err
	}
	_ = stream.Close()
	return w.Commit()
}

func readMeta(f *os.File) (Meta, int64, error) {
	var hdr [diskHeaderSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return Meta{}, 0, err
	}
	if string(hdr[:4]) != diskMagic {
		return Meta{}, 0, errors.New("bad cache magic")
	}
	metaLen := binary.BigEndian.Uint32(hdr[4:8])
	if metaLen == 0 || metaLen > maxMetaBytes {
		return Meta{}, 0, errors.New("bad cache meta length")
	}
	buf := make([]byte, metaLen)
	if _, err := io.ReadFull(f, buf); err != nil {
		return Meta{}, 0, err
	}
	var meta Meta
	if err := json.Unmarshal(buf, &meta); err != nil {
		return Meta{}, 0, err
	}
	return meta, int64(diskHeaderSize) + int64(metaLen), nil
}

func (c *DiskCache) maybeTriggerPrune() {
	if c.maxBytes > 0 && c.bytes.Load() > c.maxBytes {
		c.triggerPrune()
	}
}

func (c *DiskCache) triggerPrune() {
	select {
	case c.pruneCh <- struct{}{}:
	default:
	}
}

func (c *DiskCache) pruneLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-c.pruneCh:
			c.PruneOnce()
		case <-ticker.C:
			c.PruneOnce()
		}
	}
}

// PruneOnce scans the cache directory, deletes expired entries, and evicts least-recently-used
// files down to 90% of maxBytes when over capacity.
func (c *DiskCache) PruneOnce() {
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()

	type fileRec struct {
		path    string
		size    int64
		modTime time.Time
	}

	now := c.now()
	var live []fileRec
	var totalBytes int64
	var expiredRemoved int

	_ = filepath.WalkDir(c.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == c.tmpDir || strings.HasPrefix(d.Name(), ".") && path != c.dir {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		meta, _, metaErr := readMeta(f)
		_ = f.Close()

		if metaErr != nil || meta.StateAt(now) == StateMiss {
			if os.Remove(path) == nil {
				expiredRemoved++
			}
			return nil
		}

		sz := info.Size()
		totalBytes += sz
		live = append(live, fileRec{
			path:    path,
			size:    sz,
			modTime: info.ModTime(),
		})
		return nil
	})

	evicted := 0
	if c.maxBytes > 0 && totalBytes > c.maxBytes {
		target := c.maxBytes * 9 / 10
		sort.Slice(live, func(i, j int) bool {
			return live[i].modTime.Before(live[j].modTime)
		})
		kept := live[:0]
		for _, rec := range live {
			if totalBytes > target {
				err := os.Remove(rec.path)
				if err == nil || errors.Is(err, os.ErrNotExist) {
					totalBytes -= rec.size
					if err == nil {
						evicted++
					}
					continue
				}
			}
			kept = append(kept, rec)
		}
		live = kept
	}

	c.entries.Store(int64(len(live)))
	c.bytes.Store(totalBytes)

	if expiredRemoved > 0 || evicted > 0 {
		c.logger.Info("cache.disk.pruned",
			"expired_removed", expiredRemoved,
			"lru_evicted", evicted,
			"entries", len(live),
			"bytes", totalBytes,
		)
	}
}
