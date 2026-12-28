package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHashCacheHitAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "session.jsonl")
	writeTestFile(t, p, "first-content-1234")

	oldTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(p, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	var hashCalls atomic.Int64
	cache := newHashCache(16, 2*time.Second)
	cache.hashFn = func(path string) (string, error) {
		hashCalls.Add(1)
		return HashFile(path)
	}

	info1, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	sum1, err := cache.HashFile(p, info1)
	if err != nil {
		t.Fatal(err)
	}
	if hashCalls.Load() != 1 {
		t.Fatalf("first call hashCalls = %d, want 1", hashCalls.Load())
	}

	// Repeated scan of unchanged file must hit cache with zero disk reads.
	info2, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	sum2, err := cache.HashFile(p, info2)
	if err != nil {
		t.Fatal(err)
	}
	if sum2 != sum1 || hashCalls.Load() != 1 {
		t.Fatalf("expected cache hit (sum match=%v, hashCalls=%d)", sum2 == sum1, hashCalls.Load())
	}
	st := cache.Stats()
	if st.Hits != 1 || st.Misses != 1 || st.Entries != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	// Overwrite with different content & new mtime -> must miss and recompute.
	writeTestFile(t, p, "updated-content-99999")
	newTime := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(p, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	info3, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	sum3, err := cache.HashFile(p, info3)
	if err != nil {
		t.Fatal(err)
	}
	if sum3 == sum1 || hashCalls.Load() != 2 {
		t.Fatalf("expected cache invalidation on rewrite (sumChanged=%v, hashCalls=%d)", sum3 != sum1, hashCalls.Load())
	}

	// Atomic rename with IDENTICAL byte length and preserved mtime -> Unix inode+ctime must invalidate.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		tmp := filepath.Join(dir, "replacement.tmp")
		writeTestFile(t, tmp, "DIFFERENT-BYTES-99999") // exact same length (21 bytes)
		if err := os.Chtimes(tmp, newTime, newTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, p); err != nil {
			t.Fatal(err)
		}
		info4, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		sum4, err := cache.HashFile(p, info4)
		if err != nil {
			t.Fatal(err)
		}
		if sum4 == sum3 || hashCalls.Load() != 3 {
			t.Fatalf("expected inode/ctime invalidation on atomic rename (sumChanged=%v, hashCalls=%d)", sum4 != sum3, hashCalls.Load())
		}
	}
}

func TestHashCacheRacyMtimeGuard(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "active.jsonl")
	writeTestFile(t, p, "aaaa")

	now := time.Now()
	// Freeze file mtime within the 2s racy window.
	racyMtime := now.Add(-500 * time.Millisecond)
	if err := os.Chtimes(p, racyMtime, racyMtime); err != nil {
		t.Fatal(err)
	}

	var hashCalls atomic.Int64
	cache := newHashCache(16, 2*time.Second)
	cache.nowFn = func() time.Time { return now }
	cache.hashFn = func(path string) (string, error) {
		hashCalls.Add(1)
		return HashFile(path)
	}

	info1, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	sum1, err := cache.HashFile(p, info1)
	if err != nil {
		t.Fatal(err)
	}

	// Same-length in-place overwrite with identical mtime inside the racy window must NOT return stale hash.
	writeTestFile(t, p, "bbbb")
	if err := os.Chtimes(p, racyMtime, racyMtime); err != nil {
		t.Fatal(err)
	}
	info2, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	sum2, err := cache.HashFile(p, info2)
	if err != nil {
		t.Fatal(err)
	}
	if sum2 == sum1 || hashCalls.Load() != 2 {
		t.Fatalf("racy file should bypass cache (sumChanged=%v, hashCalls=%d)", sum2 != sum1, hashCalls.Load())
	}
	if cache.Stats().Entries != 0 {
		t.Fatalf("racy file should not populate cache, got entries=%d", cache.Stats().Entries)
	}
}

func TestHashCacheEvictionAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	oldTime := time.Now().Add(-30 * time.Second).Truncate(time.Second)

	cache := newHashCache(4, 2*time.Second)
	paths := make([]string, 8)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("f-%d.txt", i))
		writeTestFile(t, p, fmt.Sprintf("payload-%d", i))
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cache.HashFile(p, info); err != nil {
			t.Fatal(err)
		}
	}
	if got := cache.Stats().Entries; got > 4 {
		t.Fatalf("cache entries = %d, want <= 4", got)
	}

	// Concurrent reads/writes/deletes must be race-free.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 20 {
				p := paths[(id+iter)%len(paths)]
				info, err := os.Lstat(p)
				if err != nil {
					t.Errorf("lstat %s: %v", p, err)
					return
				}
				if _, err := cache.HashFile(p, info); err != nil {
					t.Errorf("HashFile %s: %v", p, err)
					return
				}
				if iter%7 == 0 {
					cache.Delete(p)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestScanUsesDefaultHashCache(t *testing.T) {
	defaultHashCache.Reset()

	dir := t.TempDir()
	oldTime := time.Now().Add(-15 * time.Second).Truncate(time.Second)
	for _, name := range []string{"a.jsonl", "sub/b.jsonl"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		writeTestFile(t, p, "transcript-"+name)
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	m1, err := Scan(dir, "transcript:test", Options{SafeSQLite: true})
	if err != nil {
		t.Fatal(err)
	}
	s1 := defaultHashCache.Stats()
	if len(m1.Files) != 2 || s1.Misses != 2 || s1.Hits != 0 {
		t.Fatalf("first Scan stats = %+v, files = %d", s1, len(m1.Files))
	}

	m2, err := Scan(dir, "transcript:test", Options{SafeSQLite: true})
	if err != nil {
		t.Fatal(err)
	}
	s2 := defaultHashCache.Stats()
	if len(m2.Files) != 2 || s2.Hits != 2 || s2.Misses != 2 {
		t.Fatalf("second Scan should hit cache for both files: stats = %+v", s2)
	}
	for i := range m1.Files {
		if m1.Files[i].SHA256 != m2.Files[i].SHA256 {
			t.Fatalf("hash mismatch for %s: %s vs %s", m1.Files[i].Path, m1.Files[i].SHA256, m2.Files[i].SHA256)
		}
	}

	// ScanSingleFile also hits the same cache.
	e, err := ScanSingleFile(dir, "a.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if e.SHA256 != m1.Files[0].SHA256 || defaultHashCache.Stats().Hits != 3 {
		t.Fatalf("expected ScanSingleFile cache hit, stats=%+v", defaultHashCache.Stats())
	}
}
