package sync

import (
	"cmp"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultHashCacheMaxEntries = 100_000
	defaultHashCacheRacyWindow = 2 * time.Second
)

type fileFingerprint struct {
	size        int64
	modTimeNano int64
	hasUnixID   bool
	dev         uint64
	ino         uint64
	ctimeNano   int64
}

type hashCacheEntry struct {
	fp         fileFingerprint
	sha256     string
	lastAccess uint64
}

// HashCacheStats reports cache hit/miss counters and live size for diagnostics and tests.
type HashCacheStats struct {
	Hits    uint64
	Misses  uint64
	Entries int
}

// HashCache caches file SHA-256 digests keyed by cleaned path and file stat metadata
// (size, mtime, and on Unix: device, inode, and ctime) with a racy-mtime safety window.
type HashCache struct {
	mu         sync.RWMutex
	entries    map[string]hashCacheEntry
	maxEntries int
	racyWindow time.Duration
	nowFn      func() time.Time
	hashFn     func(string) (string, error)

	seq    atomic.Uint64
	hits   atomic.Uint64
	misses atomic.Uint64
}

var defaultHashCache = newHashCache(defaultHashCacheMaxEntries, defaultHashCacheRacyWindow)

func newHashCache(maxEntries int, racyWindow time.Duration) *HashCache {
	if maxEntries <= 0 {
		maxEntries = defaultHashCacheMaxEntries
	}
	return &HashCache{
		entries:    make(map[string]hashCacheEntry),
		maxEntries: maxEntries,
		racyWindow: racyWindow,
		nowFn:      time.Now,
		hashFn:     HashFile,
	}
}

func makeFingerprint(info fs.FileInfo) fileFingerprint {
	fp := fileFingerprint{
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
	}
	if dev, ino, ctimeNano, ok := unixFileIdentity(info); ok {
		fp.hasUnixID = true
		fp.dev = dev
		fp.ino = ino
		fp.ctimeNano = ctimeNano
	}
	return fp
}

// HashFile returns the SHA-256 digest for fullPath using info to serve cached digests
// when the file is unchanged and outside the racy-mtime window.
func (c *HashCache) HashFile(fullPath string, info fs.FileInfo) (string, error) {
	key := filepath.Clean(fullPath)
	fp := makeFingerprint(info)
	now := c.nowFn()
	cacheable := c.racyWindow <= 0 || now.Sub(info.ModTime()) >= c.racyWindow

	if cacheable {
		c.mu.RLock()
		ent, ok := c.entries[key]
		c.mu.RUnlock()
		if ok && ent.fp == fp {
			c.hits.Add(1)
			return ent.sha256, nil
		}
	}

	c.misses.Add(1)
	sum, err := c.hashFn(fullPath)
	if err != nil {
		return "", err
	}

	if cacheable {
		seq := c.seq.Add(1)
		c.mu.Lock()
		if len(c.entries) >= c.maxEntries {
			if _, exists := c.entries[key]; !exists {
				c.evictLocked()
			}
		}
		c.entries[key] = hashCacheEntry{
			fp:         fp,
			sha256:     sum,
			lastAccess: seq,
		}
		c.mu.Unlock()
	}
	return sum, nil
}

// Delete removes any cached hash for fullPath.
func (c *HashCache) Delete(fullPath string) {
	key := filepath.Clean(fullPath)
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

// Reset clears all cached entries and counters.
func (c *HashCache) Reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
	c.hits.Store(0)
	c.misses.Store(0)
}

// Stats returns a snapshot of cache hit/miss counters and current entry count.
func (c *HashCache) Stats() HashCacheStats {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return HashCacheStats{
		Hits:    c.hits.Load(),
		Misses:  c.misses.Load(),
		Entries: n,
	}
}

// evictLocked removes the oldest half of cached entries. Caller must hold c.mu.
func (c *HashCache) evictLocked() {
	type item struct {
		key string
		seq uint64
	}
	items := make([]item, 0, len(c.entries))
	for k, v := range c.entries {
		items = append(items, item{key: k, seq: v.lastAccess})
	}
	slices.SortFunc(items, func(a, b item) int {
		return cmp.Compare(a.seq, b.seq)
	})
	drop := max(len(items)/2, 1)
	for i := range drop {
		delete(c.entries, items[i].key)
	}
}
