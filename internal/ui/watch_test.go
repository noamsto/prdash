package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/noamsto/prdash/internal/gh"
)

type watchRig struct {
	m  Model
	fw *fakeWatch
	fc *fakeChecksSource
	fr *fakeRefresher
}

func newWatchRig(t *testing.T, prs ...gh.PR) *watchRig {
	t.Helper()
	r := &watchRig{fw: newFakeWatch(), fc: &fakeChecksSource{}, fr: &fakeRefresher{prs: map[gh.PRRef]gh.PR{}}}
	r.m = pollModel(t, r.fc, prs)
	r.m.polling = false
	r.m.SetWatchSource(r.fw)
	r.m.SetPRRefresher(r.fr)
	return r
}

// send delivers msg and returns every message the resulting command tree
// produced (slow ticks and the blocking event reader are skipped).
func (r *watchRig) send(t *testing.T, msg tea.Msg) []tea.Msg {
	t.Helper()
	u, cmd := r.m.Update(msg)
	r.m = u.(Model)
	return collectMsgs(t, cmd)
}

// feed delivers every message in msgs back to the model, in order.
func (r *watchRig) feed(t *testing.T, msgs []tea.Msg) {
	t.Helper()
	for _, msg := range msgs {
		switch msg.(type) {
		case watchChecksMsg, prRefreshedMsg, watchStateDoneMsg:
			r.send(t, msg)
		}
	}
}

func (r *watchRig) event(t *testing.T, ref gh.PRRef, typ string) []tea.Msg {
	t.Helper()
	return r.send(t, watchEventMsg{ev: gh.WatchEvent{Ref: ref, Type: typ}})
}

func (r *watchRig) live(t *testing.T) {
	t.Helper()
	r.send(t, watchEventMsg{ev: gh.WatchEvent{Type: gh.WatchUp}})
}

func twoRunning() []gh.PR {
	return []gh.PR{
		{Number: 1, Author: author("me"), StatusCheckRollup: pending()},
		{Number: 2, Author: author("me"), StatusCheckRollup: pending()},
	}
}

func TestWatchEventRefreshesOnlyThatPR(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a, b := r.m.launchRef(1), r.m.launchRef(2)
	r.fc.ret = map[gh.PRRef][]gh.Check{a: passing()}

	msgs := r.event(t, a, "checks.completed")

	if len(r.fc.got) != 1 || len(r.fc.got[0]) != 1 || r.fc.got[0][0] != a {
		t.Fatalf("FetchChecks calls = %v, want exactly one for [%v] and none for %v", r.fc.got, a, b)
	}
	r.feed(t, msgs)
	ps := r.m.section.(*PRSection)
	if got := ps.prAt(rowIndexOf(t, ps, 1)).CIState(); got != "pass" {
		t.Errorf("#1 CIState = %q, want pass", got)
	}
	if got := ps.prAt(rowIndexOf(t, ps, 2)).CIState(); got != "pending" {
		t.Errorf("#2 CIState = %q, want it untouched (pending)", got)
	}
}

func TestWatchEventForOffBoardRefIsDropped(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	r.event(t, gh.PRRef{Repo: "owner/repo", Number: 99}, "checks.completed")
	if len(r.fc.got) != 0 {
		t.Errorf("an event for a PR not on screen read %v", r.fc.got)
	}
}

func TestWatchBurstCoalesces(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	r.fc.ret = map[gh.PRRef][]gh.Check{a: pending()}

	first := r.event(t, a, "checks.started")
	r.event(t, a, "checks.completed")
	r.event(t, a, "checks.completed")
	if len(r.fc.got) != 1 {
		t.Fatalf("reads while one is in flight = %d, want 1", len(r.fc.got))
	}
	r.feed(t, first) // the in-flight read lands; the queued one runs
	if len(r.fc.got) != 2 {
		t.Errorf("reads after the burst = %d, want exactly 2", len(r.fc.got))
	}
}

func TestWatchHeadChangeRefreshesRowInPlace(t *testing.T) {
	r := newWatchRig(t,
		gh.PR{Number: 1, Title: "one", Author: author("me"), StatusCheckRollup: passing()},
		gh.PR{Number: 2, Title: "two", Author: author("me"), StatusCheckRollup: passing()},
	)
	a := r.m.launchRef(1)
	updated := gh.PR{Repo: "owner/repo", Number: 1, Title: "one v2", Author: author("me"), StatusCheckRollup: failing()}
	r.fr.prs[a] = updated
	ps := r.m.section.(*PRSection)
	before := []int{ps.prAt(0).Number, ps.prAt(1).Number}

	msgs := r.event(t, a, "head.changed")
	if r.fr.calls() != 1 || r.fr.got[0] != a || len(r.fc.got) != 0 {
		t.Fatalf("head.changed should RefreshPR exactly #1: refresher %v checks %v", r.fr.got, r.fc.got)
	}
	r.feed(t, msgs)

	ps = r.m.section.(*PRSection)
	if ps.prAt(0).Number != before[0] || ps.prAt(1).Number != before[1] {
		t.Errorf("rows reordered: %d,%d, was %v", ps.prAt(0).Number, ps.prAt(1).Number, before)
	}
	if got := ps.prAt(rowIndexOf(t, ps, 1)).Title; got != "one v2" {
		t.Errorf("row not replaced: title %q", got)
	}
}

func failing() []gh.Check { return []gh.Check{{State: "FAILURE"}} }

func TestWatchRefreshErrorKeepsRow(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, Title: "one", Author: author("me")})
	r.fr.err = errors.New("daemon down")
	r.feed(t, r.event(t, r.m.launchRef(1), "head.changed"))
	ps := r.m.section.(*PRSection)
	if ps.Len() != 1 || ps.prAt(0).Title != "one" {
		t.Error("a failed read must leave the row alone")
	}
	if len(r.m.watchInflight) != 0 {
		t.Error("a failed read must free its slot")
	}
	if st := r.m.actionStatus; st == nil || !strings.Contains(st.fail, "daemon down") {
		t.Errorf("a failed read must surface a hint, got %+v", st)
	}
}

func TestWatchChecksErrorSurfacesHint(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	r.send(t, watchChecksMsg{ref: a, err: errors.New("rate limited")})
	if st := r.m.actionStatus; st == nil || st.fail != "Checks: rate limited" {
		t.Errorf("hint = %+v, want \"Checks: rate limited\"", st)
	}
}

func TestWatchRetryRerunsTheRead(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	r.send(t, watchRetryMsg{ref: a, kind: readPR})
	if r.fr.calls() != 1 || r.fr.got[0] != a {
		t.Errorf("retry refreshed %v, want one read of #1", r.fr.got)
	}
	r.send(t, watchRetryMsg{ref: gh.PRRef{Repo: "owner/repo", Number: 99}, kind: readPR})
	if r.fr.calls() != 1 {
		t.Error("a retry for a PR no longer on the board must not read")
	}
}

func TestWatchReadGivesUpAfterBoundedFailures(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	r.m.viewerLogin = "me"
	r.live(t)
	a := r.m.launchRef(1)
	boom := errors.New("boom")

	for i := 1; i < watchMaxFails; i++ {
		r.send(t, prRefreshedMsg{ref: a, err: boom})
		if r.m.uncovered[a] || r.m.watchFails[a] != i {
			t.Fatalf("after %d failures: uncovered=%v fails=%d, want still retrying", i, r.m.uncovered[a], r.m.watchFails[a])
		}
	}
	if got := r.m.checksPollDelay(); got != watchBackstop {
		t.Fatalf("delay before giving up = %v, want %v", got, watchBackstop)
	}
	r.send(t, prRefreshedMsg{ref: a, err: boom})
	if !r.m.uncovered[a] {
		t.Fatal("the last allowed failure must leave the ref to the timer")
	}
	if got := r.m.checksPollDelay(); got != pollIntervalHot {
		t.Errorf("delay after giving up = %v, want %v", got, pollIntervalHot)
	}
}

func TestWatchReadSuccessResetsFailures(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	r.send(t, watchChecksMsg{ref: a, err: errors.New("boom")})
	r.send(t, watchChecksMsg{ref: a, checks: map[gh.PRRef][]gh.Check{a: passing()}})
	if r.m.watchFails[a] != 0 {
		t.Errorf("fails after a success = %d, want 0", r.m.watchFails[a])
	}
}

func TestWatchPRRefreshOverlaysMergeStateOnCachedDetail(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), State: "OPEN"})
	a := r.m.launchRef(1)
	r.m.detail[a] = gh.PRDetail{Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"}
	r.fr.prs[a] = gh.PR{Repo: "owner/repo", Number: 1, Author: author("me"), State: "OPEN", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"}

	r.feed(t, r.event(t, a, "mergeable.changed"))

	ps := r.m.section.(*PRSection)
	p := ps.prAt(rowIndexOf(t, ps, 1))
	d, ok := r.m.detail[a]
	mergeable, mss := mergeState(p, d, ok)
	if mergeable != "CONFLICTING" || mss != "DIRTY" {
		t.Errorf("resolved merge state = %s/%s, want CONFLICTING/DIRTY", mergeable, mss)
	}
}

func TestStateChangedRefreshesThePR(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), State: "OPEN"})
	a := r.m.launchRef(1)
	r.fr.prs[a] = gh.PR{Repo: "owner/repo", Number: 1, Author: author("me"), State: "MERGED"}
	r.m.SetPRSource(stubSource{}) // the list refresh also runs; its result is not fed back

	msgs := r.event(t, a, "state.changed")
	if r.fr.calls() != 1 || r.fr.got[0] != a {
		t.Fatalf("state.changed RefreshPR calls = %v, want exactly #1", r.fr.got)
	}
	r.feed(t, msgs)
	ps := r.m.section.(*PRSection)
	if got := ps.prAt(rowIndexOf(t, ps, 1)).State; got != "MERGED" {
		t.Errorf("state = %q, want MERGED", got)
	}
}

func TestSetRefsAppliedInOrderWhenCommandsRunReversed(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, StatusCheckRollup: passing()})
	first := r.m.syncWatchCmd() // arms the reader too, so it is a batch
	batch, ok := first().(tea.BatchMsg)
	if !ok {
		t.Fatalf("first sync = %T, want a batch of SetRefs and the reader", first())
	}
	r.m.setPRs([]gh.PR{{Number: 1, StatusCheckRollup: passing()}, {Number: 3, StatusCheckRollup: passing()}})
	second := r.m.syncWatchCmd()

	second() // the newer set lands first
	batch[0]()
	if got := r.fw.last(); len(got) != 2 {
		t.Errorf("last applied set = %v, want the newer two-row set", got)
	}
	if r.fw.calls() != 1 {
		t.Errorf("SetRefs calls = %d, want the stale one dropped", r.fw.calls())
	}
}
func TestWatchChecksSettleRefetchesDetail(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), StatusCheckRollup: pending()})
	a := r.m.launchRef(1)
	r.m.SetDetailSource(&sequencedDetailSource{readings: []gh.PRDetail{{}}})
	r.fc.ret = map[gh.PRRef][]gh.Check{a: passing()}
	msgs := r.event(t, a, "checks.completed")
	r.feed(t, msgs)
	if !r.m.settling[a] {
		t.Error("a check settling through an event must mark the PR settling like a poll beat does")
	}
}

func TestNoTimerRefreshWhileEventsFlow(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	r.m.viewerLogin = "me"
	r.live(t)
	if got := r.m.checksPollDelay(); got != watchBackstop {
		t.Fatalf("live poll delay = %v, want the %v backstop", got, watchBackstop)
	}
	if !r.m.polling {
		t.Fatal("the backstop loop should be armed while checks run")
	}
	stale := checksPollMsg{gen: r.m.pollGen - 1}
	if msgs := r.send(t, stale); len(msgs) != 0 || len(r.fc.got) != 0 {
		t.Errorf("a retired loop's tick fetched: msgs %v calls %v", msgs, r.fc.got)
	}
}

func TestWatchDownFallsBackToTimer(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	r.m.viewerLogin = "me"
	r.live(t)
	r.send(t, watchEventMsg{ev: gh.WatchEvent{Type: gh.WatchDown}})

	if r.m.watchLive {
		t.Fatal("WatchDown must end live mode")
	}
	if got := r.m.checksPollDelay(); got != pollIntervalHot {
		t.Errorf("down poll delay = %v, want %v", got, pollIntervalHot)
	}
	if !r.m.polling {
		t.Fatal("the fast loop must restart on WatchDown")
	}
	r.send(t, checksPollMsg{gen: r.m.pollGen})
	if len(r.fc.got) != 1 {
		t.Errorf("the restarted loop's tick fetched %d times, want 1", len(r.fc.got))
	}
	r.send(t, checksPollMsg{gen: r.m.pollGen - 1})
	if len(r.fc.got) != 1 {
		t.Error("the loop live mode retired must stay retired")
	}
}

func TestUncoveredRunningRowKeepsTheTimerWhileLive(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	r.m.viewerLogin = "me"
	r.live(t)
	r.event(t, r.m.launchRef(1), gh.WatchUncovered)
	if got := r.m.checksPollDelay(); got != pollIntervalHot {
		t.Errorf("delay with an uncovered running row = %v, want %v", got, pollIntervalHot)
	}
	r.event(t, r.m.launchRef(1), gh.WatchResync)
	if got := r.m.checksPollDelay(); got != watchBackstop {
		t.Errorf("a reconnect should end the uncovered state: delay %v", got)
	}
}

func TestResyncRereadsFresh(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	r.fc.ret = map[gh.PRRef][]gh.Check{a: passing()}
	r.event(t, a, gh.WatchResync)
	if len(r.fc.got) != 1 || r.fc.got[0][0] != a {
		t.Errorf("resync read %v, want one read of #1", r.fc.got)
	}
}

func TestStateChangedBackgroundRefresh(t *testing.T) {
	r := newWatchRig(t, twoRunning()...)
	a := r.m.launchRef(1)
	u, cmd := r.m.Update(watchEventMsg{ev: gh.WatchEvent{Ref: a, Type: "state.changed"}})
	r.m = u.(Model)
	if cmd == nil || !r.m.refreshing {
		t.Fatal("state.changed must start a list refresh")
	}
	r.m.refreshing = false
	u, _ = r.m.Update(watchEventMsg{ev: gh.WatchEvent{Ref: a, Type: "state.changed"}})
	r.m = u.(Model)
	if r.m.refreshing {
		t.Fatal("a second state.changed inside the window must not refresh again")
	}
	u, cmd = r.m.Update(watchStateDoneMsg{})
	r.m = u.(Model)
	if cmd == nil || !r.m.refreshing {
		t.Error("the window closing with a queued event must run one more refresh")
	}
}

func TestSetRefsOnBoardWithoutRunningChecks(t *testing.T) {
	r := newWatchRig(t,
		gh.PR{Number: 1, StatusCheckRollup: passing()},
		gh.PR{Number: 2, StatusCheckRollup: passing()},
	)
	collectMsgs(t, r.m.maybeStartPoll())
	got := r.fw.last()
	if len(got) != 2 {
		t.Fatalf("SetRefs got %v, want both on-screen PRs", got)
	}
	if cmd := r.m.maybeStartPoll(); cmd != nil {
		t.Error("an unchanged set with the reader armed needs no command")
	}
}

func TestSetRefsFollowsBoardChanges(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, StatusCheckRollup: passing()})
	r.live(t)
	collectMsgs(t, r.m.maybeStartPoll())
	r.m.setPRs([]gh.PR{{Number: 1, StatusCheckRollup: passing()}, {Number: 3, StatusCheckRollup: passing()}})
	collectMsgs(t, r.m.maybeStartPoll())
	if got := r.fw.last(); len(got) != 2 {
		t.Errorf("SetRefs after a PR was added = %v, want both rows", got)
	}
}

func TestWatchReaderIsSingleAndRearmedByEvents(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, StatusCheckRollup: passing()})
	cmd := r.m.syncWatchCmd()
	if cmd == nil {
		t.Fatal("the first sync must arm the reader")
	}
	if again := r.m.syncWatchCmd(); again != nil {
		t.Error("a second reader must not be armed while one is outstanding")
	}
	r.fw.ch <- gh.WatchEvent{Type: gh.WatchUp}
	msgs := collectMsgs(t, cmd)
	if len(msgsOfType[watchEventMsg](msgs)) != 1 {
		t.Fatalf("reader delivered %v, want one watchEventMsg", msgs)
	}
	u, next := r.m.Update(msgsOfType[watchEventMsg](msgs)[0])
	r.m = u.(Model)
	if next == nil || !r.m.watchReading {
		t.Error("handling an event must re-arm the reader")
	}
}

func TestDelayedRefreshWhileLiveWaitsOutTheWindow(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, StatusCheckRollup: passing()})
	if d, msg := r.m.delayedRefresh(); d != ciRerunRecheck || msg != (delayedRefreshMsg{}) {
		t.Errorf("not live = %v %T, want the %v recheck", d, msg, ciRerunRecheck)
	}
	r.live(t)
	if d, msg := r.m.delayedRefresh(); d != ciRerunWindow || msg != (ciRerunSweepMsg{}) {
		t.Errorf("live = %v %T, want one sweep at the %v window", d, msg, ciRerunWindow)
	}
}

func startedAfter(stamp time.Time) []gh.Check {
	return []gh.Check{{State: "IN_PROGRESS", StartedAt: stamp.Add(time.Second).UTC().Format(time.RFC3339)}}
}

func TestWatchRerunOverlay(t *testing.T) {
	t.Run("a head change with the stale rollup keeps the in-progress paint", func(t *testing.T) {
		r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), StatusCheckRollup: passing()})
		a := r.m.launchRef(1)
		r.m.ciRerun[a] = time.Now()
		r.fr.prs[a] = gh.PR{Repo: "owner/repo", Number: 1, Author: author("me"), StatusCheckRollup: passing()}
		r.feed(t, r.event(t, a, "head.changed"))
		ps := r.m.section.(*PRSection)
		if got := ps.prAt(0).CIState(); got != "pending" {
			t.Errorf("CIState = %q, want the optimistic pending", got)
		}
		if _, ok := r.m.ciRerun[a]; !ok {
			t.Error("the stamp must survive until a check starts")
		}
	})
	t.Run("checks.started clears the stamp", func(t *testing.T) {
		r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), StatusCheckRollup: passing()})
		a := r.m.launchRef(1)
		stamp := time.Now()
		r.m.ciRerun[a] = stamp
		r.fc.ret = map[gh.PRRef][]gh.Check{a: startedAfter(stamp)}
		r.feed(t, r.event(t, a, "checks.started"))
		if _, ok := r.m.ciRerun[a]; ok {
			t.Error("a check that started after the stamp must clear it")
		}
	})
	t.Run("checks.completed on a stamped row with no new run keeps the paint", func(t *testing.T) {
		r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), StatusCheckRollup: passing()})
		a := r.m.launchRef(1)
		r.m.ciRerun[a] = time.Now()
		r.fc.ret = map[gh.PRRef][]gh.Check{a: passing()}
		r.feed(t, r.event(t, a, "checks.completed"))
		if got := r.m.section.(*PRSection).prAt(0).CIState(); got != "pending" {
			t.Errorf("CIState = %q, want pending until a new run shows", got)
		}
	})
	t.Run("the sweep reads the board and the expired stamp drops", func(t *testing.T) {
		r := newWatchRig(t, gh.PR{Number: 1, Author: author("me"), StatusCheckRollup: passing()})
		a := r.m.launchRef(1)
		r.m.ciRerun[a] = time.Now().Add(-ciRerunWindow - time.Second)
		u, cmd := r.m.Update(ciRerunSweepMsg{})
		r.m = u.(Model)
		if cmd == nil || !r.m.refreshing {
			t.Fatal("the sweep must start a board read")
		}
		r.m.setPRs([]gh.PR{{Number: 1, Author: author("me"), StatusCheckRollup: passing()}})
		if got := r.m.section.(*PRSection).prAt(0).CIState(); got != "pass" {
			t.Errorf("CIState = %q, want the fetched pass", got)
		}
	})
}

func TestWatchEventsRepaintTheRow(t *testing.T) {
	r := newWatchRig(t, gh.PR{Number: 1, Title: "one", Author: author("me"), StatusCheckRollup: pending()})
	r.send(t, tea.WindowSizeMsg{Width: 120, Height: 40})
	a := r.m.launchRef(1)
	ps := r.m.section.(*PRSection)
	i := rowIndexOf(t, ps, 1)
	r.m.renderList()
	before := r.m.rowText[i]

	r.fc.ret = map[gh.PRRef][]gh.Check{a: failing()}
	r.feed(t, r.event(t, a, "checks.completed"))
	afterChecks := r.m.rowText[i]
	if afterChecks == before {
		t.Error("a checks event must repaint the row: text unchanged")
	}

	r.fr.prs[a] = gh.PR{Repo: "owner/repo", Number: 1, Title: "retitled", Author: author("me"), StatusCheckRollup: failing()}
	r.feed(t, r.event(t, a, "head.changed"))
	if r.m.rowText[i] == afterChecks {
		t.Error("a PR refresh must repaint the row: text unchanged")
	}
}
