package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const maxAge = 7 * 24 * time.Hour

// writeDebounce coalesces a burst of Set calls (e.g. the ~7 writes a refresh
// settle triggers) into a single disk write once writes go quiet.
const writeDebounce = 400 * time.Millisecond

// defaultLockTimeout bounds how long a flush waits for a sibling session's
// lock, so a stopped process holding it can't hang the exit Flush.
const defaultLockTimeout = 2 * time.Second

type Entry struct {
	Rows    json.RawMessage `json:"rows"`
	SavedAt time.Time       `json:"savedAt"`
	// Stale marks an entry a local mutation has invalidated: the rows on disk
	// may no longer reflect reality, even though SavedAt is recent. Fresh and
	// Get both treat it as a miss, so a mutation invalidated mid-flight (quit
	// before the reconcile fetch lands) can't paint or be trusted next launch.
	Stale bool `json:"stale,omitempty"`
}

type Cache struct {
	mu       sync.Mutex
	entries  map[string]Entry
	filePath string
	dirty    bool                // unwritten changes pending a flush
	lockWait time.Duration       // overrides defaultLockTimeout when set
	touched  map[string]struct{} // keys this session changed since its last flush
	timer    *time.Timer         // debounce timer; fires flush after writes go quiet
	flushMu  sync.Mutex          // serializes flushes so an older one can't install over a newer one
}

// Key composes a cache key. schemaVer makes a changed field set a clean miss.
func Key(kind, filter string, limit int, schemaVer string) string {
	return fmt.Sprintf("%s:%s\x00%d\x00%s", kind, filter, limit, schemaVer)
}

func Open(filePath string) *Cache {
	c := &Cache{entries: map[string]Entry{}, filePath: filePath}
	if err := c.load(); err != nil {
		slog.Debug("cache load failed, starting empty", "err", err)
	}
	return c
}

// Get returns the entry for key, treating a Stale one as a miss so a caller
// painting from cache never repaints a mutation-invalidated snapshot.
func (c *Cache) Get(key string) (Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.Stale {
		return Entry{}, false
	}
	return e, true
}

// Peek returns the entry for key even when it is Stale, for callers that would
// rather show a mutation-invalidated snapshot than nothing.
func (c *Cache) Peek(key string) (Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e, ok
}

// touch records that this session changed key, so flush overlays only those
// keys onto what other sessions wrote. Caller holds the lock.
func (c *Cache) touch(key string) {
	if c.touched == nil {
		c.touched = map[string]struct{}{}
	}
	c.touched[key] = struct{}{}
}

// Fresh reports whether key has an entry saved within the last ttl and not
// marked Stale. Callers use it to skip a live reconcile fetch when the cached
// data is recent enough.
func (c *Cache) Fresh(key string, ttl time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.Stale {
		return false
	}
	return time.Since(e.SavedAt) < ttl
}

// Invalidate marks the given keys Stale, arming the same debounce Set uses so
// Flush persists it on exit. Call it when a mutation is dispatched — not on
// success — so a quit while the mutation is still in flight still leaves the
// pre-mutation snapshot unpainted and untrusted at next launch. A key with no
// entry yet is already a miss and needs no mark.
func (c *Cache) Invalidate(keys ...string) {
	c.mu.Lock()
	changed := false
	for _, key := range keys {
		e, ok := c.entries[key]
		if !ok || e.Stale {
			continue
		}
		e.Stale = true
		c.entries[key] = e
		c.touch(key)
		changed = true
	}
	if changed {
		c.dirty = true
		if c.timer == nil {
			c.timer = time.AfterFunc(writeDebounce, c.flush)
		} else {
			c.timer.Reset(writeDebounce)
		}
	}
	c.mu.Unlock()
}

// Set updates the entry in memory immediately (so reads are current) and
// schedules a debounced disk write off the caller's goroutine — the UI update
// loop no longer blocks on a full-file marshal per call.
func (c *Cache) Set(key string, rows json.RawMessage) {
	c.mu.Lock()
	c.entries[key] = Entry{Rows: rows, SavedAt: time.Now()}
	c.touch(key)
	c.dirty = true
	if c.timer == nil {
		c.timer = time.AfterFunc(writeDebounce, c.flush)
	} else {
		c.timer.Reset(writeDebounce)
	}
	c.mu.Unlock()
}

// Flush writes any pending changes synchronously. Call it on shutdown so a
// quit right after a fetch still persists the cache.
func (c *Cache) Flush() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.mu.Unlock()
	c.flush()
}

// flush writes this session's changes to disk if dirty. Concurrent prdash
// sessions share the file, so under an advisory lock it re-reads the on-disk
// map and overlays only the keys this session touched; a plain write of the
// in-memory map would revert whatever the other sessions saved.
func (c *Cache) flush() {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	c.dirty = false
	touched := c.touched
	c.touched = nil
	mine := make(map[string]Entry, len(touched))
	for k := range touched {
		if e, ok := c.entries[k]; ok {
			mine[k] = e
		}
	}
	all := maps.Clone(c.entries)
	c.mu.Unlock()

	unlock, err := c.lock()
	if err != nil {
		slog.Debug("cache lock unavailable, writing without merge", "err", err)
	}
	merged := all
	if err == nil {
		defer unlock()
		merged = c.mergeOnDisk(mine, all)
	}
	b, err := json.Marshal(merged)
	if err == nil {
		err = c.writeFile(b)
	}
	if err != nil {
		slog.Debug("cache save failed", "err", err)
		c.mu.Lock()
		for k := range touched {
			c.touch(k)
		}
		c.dirty = true // let the next Set/Flush retry
		c.mu.Unlock()
		return
	}

	c.mu.Lock()
	for k, e := range merged {
		if _, changed := c.touched[k]; !changed {
			c.entries[k] = e
		}
	}
	c.mu.Unlock()
}

// mergeOnDisk returns the on-disk map with mine overlaid. A disk entry newer
// than ours wins unless ours is a Stale mark, which must outlive a fresher
// snapshot from another session.
func (c *Cache) mergeOnDisk(mine, all map[string]Entry) map[string]Entry {
	disk, err := c.readDisk()
	if err != nil {
		slog.Debug("cache unreadable on disk, merging over this session's entries", "err", err)
		disk = maps.Clone(all)
	}
	for k, e := range mine {
		if d, ok := disk[k]; ok && d.SavedAt.After(e.SavedAt) && !e.Stale {
			continue
		}
		disk[k] = e
	}
	pruneEntries(disk)
	return disk
}

// readDisk returns the on-disk map; a missing or null file is an empty map, not
// an error.
func (c *Cache) readDisk() (map[string]Entry, error) {
	b, err := os.ReadFile(c.filePath)
	if os.IsNotExist(err) {
		return map[string]Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	var disk map[string]Entry
	if err := json.Unmarshal(b, &disk); err != nil {
		return nil, err
	}
	if disk == nil {
		disk = map[string]Entry{}
	}
	return disk, nil
}

// lock takes an exclusive flock on filePath+".lock", retrying while another
// session holds it until the lock timeout; any other flock error fails at once. The returned func releases it.
func (c *Cache) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(c.filePath), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(c.filePath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	wait := c.lockWait
	if wait == 0 {
		wait = defaultLockTimeout
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil // closing releases the flock
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = f.Close()
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *Cache) load() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := os.ReadFile(c.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var entries map[string]Entry
	if err := json.Unmarshal(b, &entries); err != nil {
		return err
	}
	if entries == nil { // a JSON `null` document unmarshals to a nil map
		entries = map[string]Entry{}
	}
	c.entries = entries
	c.prune()
	return nil
}

// prune drops entries older than maxAge. Caller holds the lock.
func (c *Cache) prune() { pruneEntries(c.entries) }

func pruneEntries(entries map[string]Entry) {
	cutoff := time.Now().Add(-maxAge)
	for k, e := range entries {
		if e.SavedAt.Before(cutoff) {
			delete(entries, k)
		}
	}
}

// writeFile atomically writes b to filePath via a temp file + rename. The
// flush lock serializes writers, so no locking is needed here.
func (c *Cache) writeFile(b []byte) error {
	dir := filepath.Dir(c.filePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, c.filePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
