package gh

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"
)

const watchWait = 2 * time.Second

// watchFeed is a fake /v1/watch: per-PR event queues, per-PR stream ends and
// forced HTTP failures. active counts streams the handler still holds open.
type watchFeed struct {
	mu     sync.Mutex
	events map[int]chan forge.ChangeEvent
	ends   map[int]chan struct{}
	fail   map[int]int
	active atomic.Int32
}

func newWatchFeed() *watchFeed {
	return &watchFeed{
		events: map[int]chan forge.ChangeEvent{},
		ends:   map[int]chan struct{}{},
		fail:   map[int]int{},
	}
}

func (f *watchFeed) queue(n int) chan forge.ChangeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events[n] == nil {
		f.events[n] = make(chan forge.ChangeEvent, 16)
	}
	return f.events[n]
}

func (f *watchFeed) end(n int) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ends[n] == nil {
		f.ends[n] = make(chan struct{}, 1)
	}
	return f.ends[n]
}

func (f *watchFeed) send(n int, ev forge.ChangeEvent) { f.queue(n) <- ev }

// closeStream makes the daemon end PR n's open stream.
func (f *watchFeed) closeStream(n int) { f.end(n) <- struct{}{} }

func (f *watchFeed) failWith(n, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[n] = status
}

func (f *watchFeed) handle(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("number"))
	f.mu.Lock()
	status := f.fail[n]
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, `{"error":"x"}`, status)
		return
	}
	f.active.Add(1)
	defer f.active.Add(-1)
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	enc := json.NewEncoder(w)
	for {
		select {
		case ev := <-f.queue(n):
			_ = enc.Encode(ev)
			w.(http.Flusher).Flush()
		case <-f.end(n):
			return
		case <-r.Context().Done():
			return
		}
	}
}

func changeEvent(typ forge.EventType, n int, seq uint64) forge.ChangeEvent {
	repo, _ := forge.ParseRepo("a/x")
	return forge.ChangeEvent{Seq: seq, Type: typ, Repo: repo, Number: n}
}

func newTestWatcher(fc *client.Client) *ForgedWatcher {
	w := NewForgedWatcher(fc)
	w.minBackoff, w.maxBackoff = time.Millisecond, 4*time.Millisecond
	return w
}

func nextWatch(t *testing.T, w *ForgedWatcher) WatchEvent {
	t.Helper()
	select {
	case ev := <-w.Events():
		return ev
	case <-time.After(watchWait):
		t.Fatal("no watch event")
		return WatchEvent{}
	}
}

func expectWatch(t *testing.T, w *ForgedWatcher, want WatchEvent) {
	t.Helper()
	if got := nextWatch(t, w); got != want {
		t.Fatalf("watch event = %+v, want %+v", got, want)
	}
}

func expectNoWatch(t *testing.T, w *ForgedWatcher) {
	t.Helper()
	select {
	case ev := <-w.Events():
		t.Fatalf("unexpected watch event %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(watchWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

var (
	ref7 = PRRef{"a/x", 7}
	ref8 = PRRef{"a/x", 8}
)

func TestWatcherEventSurfacesForItsRef(t *testing.T) {
	feed := newWatchFeed()
	fc, dl := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})

	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	feed.send(7, changeEvent(forge.EventChecksCompleted, 7, 1))
	expectWatch(t, w, WatchEvent{ref7, "checks.completed"})

	q := dl.calls("/v1/watch")[0].Query
	if q.Get("repo") != "github.com/a/x" || q.Get("number") != "7" {
		t.Errorf("watch query = %v, want repo github.com/a/x number 7", q)
	}
	types := strings.Split(q.Get("types"), ",")
	for _, want := range []string{"checks.started", "checks.completed", "state.changed", "head.changed", "mergeable.changed", "review_decision.changed"} {
		if !slices.Contains(types, want) {
			t.Errorf("types %v missing %s", types, want)
		}
	}
}

func TestWatcherEveryConnectResyncsAndReconnectResumes(t *testing.T) {
	feed := newWatchFeed()
	fc, dl := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})

	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	feed.send(7, changeEvent(forge.EventHeadChanged, 7, 5))
	expectWatch(t, w, WatchEvent{ref7, "head.changed"})

	feed.closeStream(7)
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	expectNoWatch(t, w)

	calls := dl.calls("/v1/watch")
	if len(calls) != 2 {
		t.Fatalf("watch connects = %d, want 2", len(calls))
	}
	if calls[0].Query.Has("since") {
		t.Errorf("first connect since = %q, want none", calls[0].Query.Get("since"))
	}
	if got := calls[1].Query.Get("since"); got != "5" {
		t.Errorf("reconnect since = %q, want 5", got)
	}
}

func TestWatcherReconnectWithoutEventsSendsNoSince(t *testing.T) {
	feed := newWatchFeed()
	fc, dl := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})

	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	feed.closeStream(7)
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	if dl.calls("/v1/watch")[1].Query.Has("since") {
		t.Error("reconnect before any event must not send since")
	}
}

func TestWatcherForgedResyncMapsToStreamRef(t *testing.T) {
	feed := newWatchFeed()
	fc, _ := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})

	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	feed.send(7, forge.ChangeEvent{Seq: 2, Type: forge.EventResync})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
}

func TestWatcherHealthFollowsDaemon(t *testing.T) {
	feed := newWatchFeed()
	fc, _, ctl := restartableDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})

	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	ctl.stop()
	expectWatch(t, w, WatchEvent{Type: WatchDown})
	expectNoWatch(t, w)

	ctl.start()
	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
}

func TestWatcherUnreachableBeforeFirstConnectStaysSilent(t *testing.T) {
	w := newTestWatcher(deadClient(t))
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7})
	expectNoWatch(t, w)
}

func TestWatcherPerRefErrorIsUncoveredNotDown(t *testing.T) {
	feed := newWatchFeed()
	feed.failWith(8, http.StatusNotFound)
	fc, _ := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)
	w.SetRefs([]PRRef{ref7, ref8})

	got := map[WatchEvent]bool{}
	for len(got) < 3 {
		got[nextWatch(t, w)] = true
	}
	if !got[WatchEvent{Type: WatchUp}] || !got[WatchEvent{ref8, "uncovered"}] || !got[WatchEvent{ref7, "resync"}] {
		t.Fatalf("events = %v, want Up, ref7 resync and ref8 uncovered", got)
	}
	expectNoWatch(t, w)

	feed.send(7, changeEvent(forge.EventStateChanged, 7, 1))
	expectWatch(t, w, WatchEvent{ref7, "state.changed"})
}

func TestWatcherSetRefsDiffsStreams(t *testing.T) {
	feed := newWatchFeed()
	fc, dl := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	t.Cleanup(w.Close)

	w.SetRefs([]PRRef{ref7})
	w.SetRefs([]PRRef{ref7})
	expectWatch(t, w, WatchEvent{Type: WatchUp})
	expectWatch(t, w, WatchEvent{ref7, "resync"})
	waitUntil(t, "stream open", func() bool { return feed.active.Load() == 1 })
	if n := len(dl.calls("/v1/watch")); n != 1 {
		t.Errorf("connects after repeated SetRefs = %d, want 1", n)
	}

	w.SetRefs([]PRRef{ref8})
	waitUntil(t, "swap to ref8", func() bool { return feed.active.Load() == 1 && len(dl.calls("/v1/watch")) == 2 })
	expectWatch(t, w, WatchEvent{ref8, "resync"})
	if got := dl.calls("/v1/watch")[1].Query.Get("number"); got != "8" {
		t.Errorf("second stream number = %q, want 8", got)
	}

	w.SetRefs(nil)
	waitUntil(t, "streams cancelled", func() bool { return feed.active.Load() == 0 })
	expectNoWatch(t, w)
}

func TestWatcherCloseCancelsStreams(t *testing.T) {
	feed := newWatchFeed()
	fc, _ := fakeDaemon(t, fakeHandlers{watch: feed.handle})
	w := newTestWatcher(fc)
	w.SetRefs([]PRRef{ref7})
	expectWatch(t, w, WatchEvent{Type: WatchUp})

	w.Close()
	waitUntil(t, "streams cancelled", func() bool { return feed.active.Load() == 0 })
}

func TestWatcherDownWaitsForRoomRatherThanBeingLost(t *testing.T) {
	w := newTestWatcher(deadClient(t))
	t.Cleanup(w.Close)
	w.out = make(chan WatchEvent, 1)
	w.out <- WatchEvent{ref8, "filler"}
	w.up = true

	done := make(chan struct{})
	go func() {
		w.setHealth(false)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)

	expectWatch(t, w, WatchEvent{ref8, "filler"})
	expectWatch(t, w, WatchEvent{Type: WatchDown})
	<-done
}
