package cache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func newTestCache(t *testing.T) *Cache {
	t.Helper()
	return &Cache{
		entries:  map[string]Entry{},
		filePath: filepath.Join(t.TempDir(), "results-cache.json"),
	}
}

func TestRoundTrip(t *testing.T) {
	c := newTestCache(t)
	rows := json.RawMessage(`[{"number":1}]`)
	c.Set("pr:is:open\x0020\x00v1", rows)
	got, ok := c.Get("pr:is:open\x0020\x00v1")
	if !ok || string(got.Rows) != string(rows) {
		t.Fatalf("got=%q ok=%v", got.Rows, ok)
	}
}

func TestPersistsAcrossLoad(t *testing.T) {
	c := newTestCache(t)
	c.Set("k", json.RawMessage(`[]`))
	c.Flush() // writes are debounced; Flush persists synchronously (as on shutdown)
	reloaded := &Cache{entries: map[string]Entry{}, filePath: c.filePath}
	if err := reloaded.load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, ok := reloaded.Get("k"); !ok {
		t.Fatal("expected hit after reload")
	}
}

// A cache file holding a JSON `null` (a truncated or hand-edited write)
// unmarshals to a nil map; the next Set must not panic on a nil-map write.
func TestOpenNullFileStaysWritable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Open(path)
	c.Set("k", json.RawMessage(`[]`))
	if _, ok := c.Get("k"); !ok {
		t.Fatal("Set after loading a null cache did not store the entry")
	}
}

// TestSetCoalescesWrites: a burst of Sets writes at most once until Flush, and
// Flush persists the final state.
func TestSetCoalescesWrites(t *testing.T) {
	c := newTestCache(t)
	for range 5 {
		c.Set("k", json.RawMessage(`[]`))
	}
	// Before the debounce fires, nothing is on disk yet.
	if _, err := os.Stat(c.filePath); !os.IsNotExist(err) {
		t.Fatalf("expected no file before flush, stat err=%v", err)
	}
	c.Flush()
	if _, err := os.Stat(c.filePath); err != nil {
		t.Fatalf("expected file after flush: %v", err)
	}
}

func TestPrunesOld(t *testing.T) {
	c := newTestCache(t)
	c.entries["fresh"] = Entry{SavedAt: time.Now()}
	c.entries["stale"] = Entry{SavedAt: time.Now().Add(-maxAge - time.Hour)}
	c.prune()
	if _, ok := c.entries["stale"]; ok {
		t.Error("stale should be pruned")
	}
	if _, ok := c.entries["fresh"]; !ok {
		t.Error("fresh should survive")
	}
}

func TestFresh(t *testing.T) {
	c := newTestCache(t)
	c.entries["recent"] = Entry{SavedAt: time.Now().Add(-10 * time.Second)}
	c.entries["old"] = Entry{SavedAt: time.Now().Add(-10 * time.Minute)}
	if !c.Fresh("recent", time.Minute) {
		t.Error("entry within ttl should be fresh")
	}
	if c.Fresh("old", time.Minute) {
		t.Error("entry older than ttl should be stale")
	}
	if c.Fresh("missing", time.Minute) {
		t.Error("missing key should be stale")
	}
}

// TestInvalidatePersistsAcrossLoad: the Stale mark survives a Flush/reload
// cycle, so a mutation invalidated right before quitting stays invalidated at
// next launch.
func TestInvalidatePersistsAcrossLoad(t *testing.T) {
	c := newTestCache(t)
	c.Set("k", json.RawMessage(`[{"number":1}]`))
	c.Invalidate("k")
	c.Flush()

	reloaded := &Cache{entries: map[string]Entry{}, filePath: c.filePath}
	if err := reloaded.load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, ok := reloaded.Get("k"); ok {
		t.Fatal("Get should treat a reloaded Stale entry as a miss")
	}
	if reloaded.Fresh("k", time.Hour) {
		t.Fatal("Fresh should be false for a reloaded Stale entry, regardless of ttl")
	}
}

func TestInvalidateHidesEntryImmediately(t *testing.T) {
	c := newTestCache(t)
	c.Set("k", json.RawMessage(`[]`))
	if !c.Fresh("k", time.Minute) {
		t.Fatal("entry should be fresh before Invalidate")
	}
	c.Invalidate("k")
	if _, ok := c.Get("k"); ok {
		t.Error("Get should miss immediately after Invalidate")
	}
	if c.Fresh("k", time.Hour) {
		t.Error("Fresh should be false immediately after Invalidate")
	}
}

func TestInvalidateMissingKeyIsNoop(t *testing.T) {
	c := newTestCache(t)
	c.Invalidate("missing") // must not panic or mark the cache dirty
	if c.dirty {
		t.Error("invalidating a key with no entry should not dirty the cache")
	}
}

func TestKey(t *testing.T) {
	k := Key("pr", "is:open author:@me", 20, "abc123")
	want := "pr:is:open author:@me\x0020\x00abc123"
	if k != want {
		t.Errorf("Key = %q, want %q", k, want)
	}
}

func TestTwoWritersKeepEachOthersKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	a, b := Open(path), Open(path)
	a.Set("k1", json.RawMessage(`[1]`))
	b.Set("k2", json.RawMessage(`[2]`))
	a.Flush()
	b.Flush()

	got := Open(path)
	for _, k := range []string{"k1", "k2"} {
		if _, ok := got.Get(k); !ok {
			t.Errorf("key %q missing after both sessions flushed", k)
		}
	}
}

func TestStaleSnapshotDoesNotRevertNewerKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	a := Open(path)
	b := Open(path)
	b.Set("newer", json.RawMessage(`[1]`))
	b.Flush()
	a.Set("other", json.RawMessage(`[2]`))
	a.Flush()

	got := Open(path)
	if _, ok := got.Get("newer"); !ok {
		t.Error("key written by another session was reverted by a stale snapshot")
	}
	if _, ok := got.Get("other"); !ok {
		t.Error("flushing session's own key missing")
	}
}

func TestPeekIgnoresStale(t *testing.T) {
	c := newTestCache(t)
	c.Set("k", json.RawMessage(`[1]`))
	c.Invalidate("k")
	if _, ok := c.Get("k"); ok {
		t.Fatal("Get should miss a Stale entry")
	}
	e, ok := c.Peek("k")
	if !ok || !e.Stale || string(e.Rows) != `[1]` {
		t.Fatalf("Peek = %+v ok=%v, want the stale entry", e, ok)
	}
	if _, ok := c.Peek("missing"); ok {
		t.Fatal("Peek of an absent key should miss")
	}
}

// A Stale mark must outlive a fresher entry another session already saved.
func TestStaleMarkMergesOverNewerDiskEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	a, b := Open(path), Open(path)
	a.Set("k", json.RawMessage(`[1]`))
	b.Set("k", json.RawMessage(`[2]`))
	b.Flush()
	a.Invalidate("k")
	a.Flush()

	if _, ok := Open(path).Get("k"); ok {
		t.Fatal("Stale mark lost to a newer entry on disk")
	}
}

func TestFlushWritesWhenLockHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	holder, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	c := Open(path)
	c.lockWait = 100 * time.Millisecond
	c.Set("k", json.RawMessage(`[1]`))
	done := make(chan struct{})
	go func() { c.Flush(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush hung on a held lock")
	}
	if _, ok := Open(path).Get("k"); !ok {
		t.Fatal("Flush did not write after the lock timed out")
	}
}

func TestFailedWriteKeepsKeysPending(t *testing.T) {
	dir := t.TempDir()
	c := Open(filepath.Join(dir, "sub", "results-cache.json"))
	c.Set("k", json.RawMessage(`[1]`))
	if err := os.WriteFile(filepath.Join(dir, "sub"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.Flush()
	if !c.dirty {
		t.Fatal("failed write should leave the cache dirty")
	}
	if _, ok := c.touched["k"]; !ok {
		t.Fatal("failed write should keep the key pending")
	}
}

// An entry loaded from disk and invalidated without a Set in this session
// must still persist its Stale mark: flush overlays only touched keys.
func TestInvalidateOfLoadedEntryPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	seed := Open(path)
	seed.Set("k", json.RawMessage(`[{"number":1}]`))
	seed.Flush()

	c := Open(path)
	c.Invalidate("k")
	c.Flush()

	if _, ok := Open(path).Get("k"); ok {
		t.Fatal("a Stale mark on a loaded entry was dropped by the merge flush")
	}
}

func TestFlushKeepsLoadedEntriesWhenDiskIsUnreadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	seed := Open(path)
	seed.Set("a", json.RawMessage(`[1]`))
	seed.Set("b", json.RawMessage(`[2]`))
	seed.Flush()

	c := Open(path)
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.Set("c", json.RawMessage(`[3]`))
	c.Flush()

	got := Open(path)
	for _, k := range []string{"a", "b", "c"} {
		if _, ok := got.Get(k); !ok {
			t.Errorf("key %q missing after flushing over an unreadable file", k)
		}
	}
}

func holdLock(t *testing.T, path string) (release func()) {
	t.Helper()
	holder, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { _ = holder.Close() }
}

func TestFlushMergesDiskWhenLockHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	c1 := Open(path)
	c2 := Open(path)
	c2.Set("other", json.RawMessage(`[2]`))
	c2.Flush()

	release := holdLock(t, path)
	defer release()
	c1.lockWait = 50 * time.Millisecond
	c1.Set("k", json.RawMessage(`[1]`))
	c1.Flush()

	got := Open(path)
	for _, k := range []string{"other", "k"} {
		if _, ok := got.Get(k); !ok {
			t.Errorf("key %q missing: a flush without the lock must still merge the disk map", k)
		}
	}
}

func TestFlushWaitsForInFlightTimerFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	release := holdLock(t, path)
	defer release()

	c := Open(path)
	c.lockWait = 3 * time.Second
	c.Set("k", json.RawMessage(`[1]`))
	// The debounce flush has taken the dirty set once it is blocked in lock().
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		taken := !c.dirty
		c.mu.Unlock()
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timer flush never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	done := make(chan struct{})
	go func() { c.Flush(); close(done) }()
	select {
	case <-done:
		t.Fatal("Flush returned while an earlier flush still held the lock: it can't promise the key is on disk")
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush never returned after the lock was released")
	}
	if _, ok := Open(path).Get("k"); !ok {
		t.Fatal("key missing from disk after Flush returned")
	}
}

func TestConcurrentSetAndFlushKeepEveryKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	c := Open(path)
	const workers, perWorker = 6, 20
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				c.Set(fmt.Sprintf("k-%d-%d", w, i), json.RawMessage(`[1]`))
				if i%3 == 0 {
					c.Flush()
				}
			}
		})
	}
	wg.Wait()
	c.Flush()

	got := Open(path)
	for w := range workers {
		for i := range perWorker {
			if _, ok := got.Get(fmt.Sprintf("k-%d-%d", w, i)); !ok {
				t.Errorf("key k-%d-%d missing from the final file", w, i)
			}
		}
	}
}
