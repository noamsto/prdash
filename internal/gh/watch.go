package gh

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"
)

// Watch event types beyond the forged event names. WatchUp and WatchDown carry
// a zero Ref and report the aggregate stream health.
const (
	WatchUp   = "watch.up"
	WatchDown = "watch.down"
	// WatchResync means the ref's stream had a gap or reconnected: re-read it.
	WatchResync = "resync"
	// WatchUncovered means the daemon would not stream this ref, so nothing
	// will announce its changes.
	WatchUncovered = "uncovered"
)

// WatchEvent is one change on a watched PR, or a health signal (Ref zero).
type WatchEvent struct {
	Ref  PRRef
	Type string
}

const (
	watchBuffer     = 64
	watchMinBackoff = time.Second
	watchMaxBackoff = 30 * time.Second
)

var watchTypes = []forge.EventType{
	forge.EventChecksStarted, forge.EventChecksCompleted, forge.EventStateChanged,
	forge.EventHeadChanged, forge.EventMergeableChanged, forge.EventReviewDecisionChanged,
}

var _ WatchSource = (*ForgedWatcher)(nil)

// ForgedWatcher streams change events for a set of PRs from the forged daemon,
// one subscription per PR so the daemon only keeps on-screen PRs leased. The
// aggregate health starts down: the first successful subscribe reports WatchUp.
type ForgedWatcher struct {
	fc     *client.Client
	ctx    context.Context
	cancel context.CancelFunc
	out    chan WatchEvent

	minBackoff, maxBackoff time.Duration

	mu      sync.Mutex
	streams map[PRRef]context.CancelFunc

	healthMu sync.Mutex
	up       bool
}

func NewForgedWatcher(fc *client.Client) *ForgedWatcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &ForgedWatcher{
		fc:         fc,
		ctx:        ctx,
		cancel:     cancel,
		out:        make(chan WatchEvent, watchBuffer),
		minBackoff: watchMinBackoff,
		maxBackoff: watchMaxBackoff,
		streams:    map[PRRef]context.CancelFunc{},
	}
}

func (w *ForgedWatcher) Events() <-chan WatchEvent { return w.out }

// SetRefs makes refs the watched set: new refs get a stream, dropped ones lose
// theirs.
func (w *ForgedWatcher) SetRefs(refs []PRRef) {
	want := make(map[PRRef]bool, len(refs))
	for _, r := range refs {
		want[r] = true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return
	}
	for r, cancel := range w.streams {
		if !want[r] {
			cancel()
			delete(w.streams, r)
		}
	}
	for r := range want {
		if _, ok := w.streams[r]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(w.ctx) //nolint:gosec // G118: cancel is kept in w.streams and called on drop or Close
		w.streams[r] = cancel
		go w.run(ctx, r)
	}
}

// Close stops every stream; the Events channel is left open.
func (w *ForgedWatcher) Close() { w.cancel() }

// emit reports false when ctx ended before the event was delivered.
func (w *ForgedWatcher) emit(ctx context.Context, ev WatchEvent) bool {
	select {
	case w.out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// setHealth reports a health change on the watcher's own lifetime, not the
// calling stream's, so dropping that stream's ref cannot lose the transition.
func (w *ForgedWatcher) setHealth(up bool) {
	w.healthMu.Lock()
	defer w.healthMu.Unlock()
	if w.up == up {
		return
	}
	typ := WatchDown
	if up {
		typ = WatchUp
	}
	if w.emit(w.ctx, WatchEvent{Type: typ}) {
		w.up = up
	}
}

// run keeps one PR's stream open until ctx ends. Every connect reports a
// resync, since events may have been missed while no stream was open; a
// reconnect resumes from the last seen seq.
func (w *ForgedWatcher) run(ctx context.Context, ref PRRef) {
	repo, err := forge.ParseRepo(ref.Repo)
	if err != nil {
		w.emit(ctx, WatchEvent{ref, WatchUncovered})
		return
	}
	var (
		last      uint64
		seen      bool
		resync    = true
		uncovered bool
		backoff   = w.minBackoff
	)
	for {
		opts := client.SubscribeOptions{Repo: repo, Number: ref.Number, Types: watchTypes}
		if seen {
			opts.Since = &last
		}
		ch, err := w.fc.Subscribe(ctx, opts)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			resync = true
			if errors.Is(err, client.ErrUnavailable) {
				w.setHealth(false)
			} else if !uncovered {
				uncovered = true
				if !w.emit(ctx, WatchEvent{ref, WatchUncovered}) {
					return
				}
			}
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, w.maxBackoff)
			continue
		}
		backoff, uncovered = w.minBackoff, false
		w.setHealth(true)
		if resync && !w.emit(ctx, WatchEvent{ref, WatchResync}) {
			return
		}
		for ev := range ch {
			last, seen = max(last, ev.Seq), true
			if !w.emit(ctx, WatchEvent{ref, string(ev.Type)}) {
				return
			}
		}
		resync = true
		if !sleepCtx(ctx, backoff) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
