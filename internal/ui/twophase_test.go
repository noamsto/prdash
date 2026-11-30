package ui

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"

	"github.com/noamsto/prdash/internal/gh"
)

func forgedChange(repo string, number int, author string) forge.Change {
	r, _ := forge.ParseRepo(repo)
	return forge.Change{
		ID: fmt.Sprintf("PR_%s_%d", repo, number), Repo: r, Number: number,
		Title: "t", State: forge.StateOpen, Author: forge.Actor{Login: author},
		URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, number), UpdatedAt: time.Now(),
	}
}

// twoPhaseBoard is a sized default board on o/r backed by src, painted with
// prs as the viewer's own rows.
func twoPhaseBoard(t *testing.T, src gh.ForgedSource, prs ...gh.PR) Model {
	t.Helper()
	m := staleModel(nil)
	m.SetPRSource(src)
	m.SetCrossRepoSource(src)
	m.paintSections(nil, nil, prs, nil, "me", true, false)
	m.loaded = true
	return m
}

func cachedOpen(seq int, prs ...gh.PR) sectionsFetchedMsg {
	return sectionsFetchedMsg{state: "open", open: prs, cached: true, seq: seq}
}

func freshOpen(seq int, prs ...gh.PR) sectionsFetchedMsg {
	return sectionsFetchedMsg{state: "open", open: prs, replace: true, seq: seq}
}

func msgsOfType[T any](msgs []tea.Msg) []T {
	var out []T
	for _, msg := range msgs {
		if got, ok := msg.(T); ok {
			out = append(out, got)
		}
	}
	return out
}

func TestByNameRefreshBatchesCachedAndFreshRead(t *testing.T) {
	src, log := forgedSourceServing(t, "o/r", forgedChange("o/r", 1, "me"))
	m := twoPhaseBoard(t, src)

	m, cmd := update(m, keyMsg("ctrl+r"))
	got := msgsOfType[sectionsFetchedMsg](collectMsgs(t, cmd))

	if len(got) != 2 {
		t.Fatalf("sections msgs = %d, want cached then fresh", len(got))
	}
	cached, fresh := got[0], got[1]
	if !cached.cached || cached.replace || cached.seq != m.cachedSeq || cached.seq == 0 {
		t.Errorf("cached = {cached:%v replace:%v seq:%d}, want a non-replace result with seq %d", cached.cached, cached.replace, cached.seq, m.cachedSeq)
	}
	if cached.reviewRaw != nil || cached.openRaw != nil || cached.crossRaw != nil {
		t.Error("a cached result carries raw bytes and would write the disk cache")
	}
	if fresh.cached || !fresh.replace || fresh.seq != cached.seq {
		t.Errorf("fresh = {cached:%v replace:%v seq:%d}, want a replace result with seq %d", fresh.cached, fresh.replace, fresh.seq, cached.seq)
	}
	ages := log.snapshot()
	slices.Sort(ages)
	if want := []string{"", "", "", "", "", "0s", "0s", "0s", "0s", "0s"}; !slices.Equal(ages, want) {
		t.Errorf("max_age values = %v, want %v", ages, want)
	}
}

func TestFlatBoardRefreshBatchesCachedAndFreshRead(t *testing.T) {
	src, log := forgedSourceServing(t, "o/r", forgedChange("o/r", 1, "me"))
	m := NewModel("/repo", "is:merged", nil)
	m.SetRepo("o/r")
	m.SetPRSource(src)

	m, cmd := update(m, keyMsg("ctrl+r"))
	got := msgsOfType[prsFetchedMsg](collectMsgs(t, cmd))

	if len(got) != 2 || !got[0].cached || got[0].raw != nil || got[1].cached || !got[1].replace {
		t.Fatalf("flat msgs = %+v, want a raw-less cached result then a fresh replace", got)
	}
	if got[0].seq == 0 || got[0].seq != got[1].seq || got[0].seq != m.cachedSeq {
		t.Errorf("seqs = %d/%d, cachedSeq = %d, want one shared nonzero seq", got[0].seq, got[1].seq, m.cachedSeq)
	}
	if ages := log.snapshot(); !slices.Equal(ages, []string{"", "0s"}) && !slices.Equal(ages, []string{"0s", ""}) {
		t.Errorf("max_age values = %v, want one cached and one fresh", ages)
	}
}

func TestCachedPaintThenFreshReplacesAndClearsHeld(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	p1, p2, p3 := mePR("o/r", 1), mePR("o/r", 2), mePR("o/r", 3)
	m := twoPhaseBoard(t, src, p1, p2)
	m.paintSections(nil, nil, []gh.PR{p1}, nil, "me", false, false)
	m.fetchErr, m.rateUntil = errors.New("old"), time.Now().Add(time.Hour)
	fetchErr, rateUntil := m.fetchErr, m.rateUntil
	m.refreshCmd(true)
	seq := m.cachedSeq
	if _, held := m.held[gh.PRRef{Repo: "o/r", Number: 2}]; !held {
		t.Fatalf("setup: #2 not held: %v", m.held)
	}

	m, _ = update(m, cachedOpen(seq, p1, p3))

	if got := shownNumbers(m); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("shown after cached = %v, want [1 2 3] with #2 held", got)
	}
	if !m.refreshing {
		t.Error("a cached paint released the spinner")
	}
	if m.fetchErr != fetchErr || !m.rateUntil.Equal(rateUntil) {
		t.Errorf("fetchErr/rateUntil = %v/%v, want untouched", m.fetchErr, m.rateUntil)
	}

	m, _ = update(m, freshOpen(seq, p3))

	if got := shownNumbers(m); !slices.Equal(got, []int{3}) {
		t.Errorf("shown after fresh = %v, want [3]", got)
	}
	if len(m.held) != 0 || m.refreshing || m.cachedSeq != 0 || m.fetchErr != nil {
		t.Errorf("held=%v refreshing=%v cachedSeq=%d fetchErr=%v, want all cleared", m.held, m.refreshing, m.cachedSeq, m.fetchErr)
	}
}

func TestFreshFirstDropsLateCached(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	p1, p2, p3 := mePR("o/r", 1), mePR("o/r", 2), mePR("o/r", 3)
	m := twoPhaseBoard(t, src, p1, p2)
	m.refreshCmd(true)
	seq := m.cachedSeq

	m, _ = update(m, freshOpen(seq, p3))
	layout, held := boardLayout(m), maps.Clone(m.held)
	m, _ = update(m, cachedOpen(seq, p1, p2))

	if got := boardLayout(m); !slices.Equal(got, layout) {
		t.Errorf("layout = %v, want %v unchanged by the late cached result", got, layout)
	}
	if !maps.Equal(m.held, held) {
		t.Errorf("held = %v, want %v", m.held, held)
	}
}

func TestFreshFailureKeepsCachedPaintWithErrorHint(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	p1, p2 := mePR("o/r", 1), mePR("o/r", 2)
	m := twoPhaseBoard(t, src, p1)
	m.refreshCmd(true)
	seq := m.cachedSeq

	m, _ = update(m, cachedOpen(seq, p1, p2))
	m, _ = update(m, fetchFailedMsg{err: errors.New("search down"), mode: "pr", filter: m.filter, replace: true, seq: seq})

	if got := shownNumbers(m); !slices.Equal(got, []int{1, 2}) {
		t.Errorf("shown = %v, want the cached rows kept", got)
	}
	if v := viewText(m); !strings.Contains(v, "stale") || !strings.Contains(v, "search down") {
		t.Errorf("view lacks the stale hint:\n%s", v)
	}
	if m.refreshing {
		t.Error("refreshing still set after the fresh failure")
	}
}

func TestCachedPaintSupersedesBoardErrorOnEmptyBoard(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	m := twoPhaseBoard(t, src)
	m.err = errors.New("boom")
	m.refreshCmd(true)

	m, _ = update(m, cachedOpen(m.cachedSeq, mePR("o/r", 1)))

	if m.err != nil {
		t.Errorf("err = %v, want cleared by the cached rows", m.err)
	}
	if got := shownNumbers(m); !slices.Equal(got, []int{1}) {
		t.Errorf("shown = %v, want [1]", got)
	}
}

func TestSwitchToFilterDropsLateCached(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	m := twoPhaseBoard(t, src)
	m.refreshCmd(true)
	seq := m.cachedSeq

	m.switchToFilter()
	if m.cachedSeq != 0 {
		t.Fatalf("cachedSeq = %d after a switch, want 0", m.cachedSeq)
	}
	m, _ = update(m, cachedOpen(seq, mePR("o/r", 1)))

	if n := m.section.Len(); n != 0 {
		t.Errorf("rows = %d, want the late cached result dropped", n)
	}
}

func TestNonForgedSourceMakesNoExtraRead(t *testing.T) {
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
	m, src := repoRefreshBoard(t, cross)

	m, cmd := update(m, keyMsg("ctrl+r"))
	got := msgsOfType[sectionsFetchedMsg](collectMsgs(t, cmd))

	if len(got) != 1 || got[0].cached || got[0].seq != 0 {
		t.Fatalf("sections msgs = %+v, want only the fresh one", got)
	}
	if src.calls != 3 || cross.callCount() != 1 {
		t.Errorf("launch fetches = %d, cross = %d, want 3 and 1", src.calls, cross.callCount())
	}
	if m.cachedSeq != 0 || m.refreshSeq != 0 {
		t.Errorf("seqs = %d/%d, want untouched", m.cachedSeq, m.refreshSeq)
	}
}

// forgedRepoBoard is repoRefreshBoard over a forged source: the launch repo
// plus a/b and c/d rows the viewer authored, with a/b#5 and c/d#8 held.
func forgedRepoBoard(t *testing.T, src gh.ForgedSource) Model {
	t.Helper()
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.width, m.height = 100, 40
	m.viewerLogin = "me"
	m.SetPRSource(src)
	m.SetCrossRepoSource(src)
	review, open, _ := repoGroupFixture()
	all := []gh.PR{mePR("a/b", 5), mePR("c/d", 9), mePR("c/d", 8)}
	m.paintSections(review, nil, open, all, "me", true, false)
	m.crossPRs = []gh.PR{mePR("c/d", 9)}
	m.paintSections(review, nil, open, m.crossPRs, "me", false, false)
	m.loaded = true
	return m
}

func TestHeaderRTwoPhase(t *testing.T) {
	cases := []struct {
		name      string
		repo      string
		change    forge.Change
		wantReads int
		heldAfter map[gh.PRRef]bool
	}{
		{"other repo", "c/d", forgedChange("c/d", 9, "me"), 2,
			map[gh.PRRef]bool{{Repo: "a/b", Number: 5}: true}},
		{"launch repo", launchRepo, forgedChange(launchRepo, 1, "me"), 3,
			map[gh.PRRef]bool{{Repo: "a/b", Number: 5}: true, {Repo: "c/d", Number: 8}: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, log := forgedSourceServing(t, launchRepo, tc.change)
			m := forgedRepoBoard(t, src)
			headerFocusOn(t, &m, tc.repo)

			m, cmd := update(m, keyMsg("r"))
			got := msgsOfType[sectionsFetchedMsg](collectMsgs(t, cmd))

			if len(got) != 2 {
				t.Fatalf("sections msgs = %d, want cached then fresh", len(got))
			}
			cached, fresh := got[0], got[1]
			if !cached.cached || cached.replace || cached.repo != tc.repo || cached.seq != m.cachedSeq || cached.seq == 0 {
				t.Fatalf("cached = %+v, want a non-replace per-repo result with seq %d", cached, m.cachedSeq)
			}
			if fresh.cached || !fresh.replace || fresh.repo != tc.repo || fresh.seq != cached.seq {
				t.Fatalf("fresh = %+v, want a replace per-repo result with seq %d", fresh, cached.seq)
			}
			ages := log.snapshot()
			slices.Sort(ages)
			var want []string
			for range tc.wantReads {
				want = append(want, "")
			}
			for range tc.wantReads {
				want = append(want, "0s")
			}
			if !slices.Equal(ages, want) {
				t.Errorf("max_age values = %v, want %v", ages, want)
			}

			// cached first: a non-replace paint that leaves the spinner running.
			cm, _ := update(m, cached)
			if !cm.refreshing || len(cm.held) == 0 {
				t.Errorf("after cached: refreshing=%v held=%v, want the spinner on and held rows kept", cm.refreshing, cm.held)
			}
			fm, _ := update(cm, fresh)
			if fm.refreshing || fm.cachedSeq != 0 {
				t.Errorf("after fresh: refreshing=%v cachedSeq=%d, want both cleared", fm.refreshing, fm.cachedSeq)
			}
			gotHeld := map[gh.PRRef]bool{}
			for ref := range fm.held {
				gotHeld[ref] = true
			}
			if !maps.Equal(gotHeld, tc.heldAfter) {
				t.Errorf("held after fresh = %v, want %v", gotHeld, tc.heldAfter)
			}

			// fresh first: the late cached result changes nothing.
			ff, _ := update(m, fresh)
			layout, held := boardLayout(ff), maps.Clone(ff.held)
			ff, _ = update(ff, cached)
			if got := boardLayout(ff); !slices.Equal(got, layout) || !maps.Equal(ff.held, held) {
				t.Errorf("late cached changed the board: %v / %v, want %v / %v", got, ff.held, layout, held)
			}
		})
	}
}

func TestCachedRepoResultWithCrossErrIsDropped(t *testing.T) {
	cmd := asCached(func() tea.Msg {
		return sectionsFetchedMsg{state: "open", repo: "c/d", crossErr: errors.New("miss")}
	}, 1)
	if msg := cmd(); msg != nil {
		t.Errorf("msg = %+v, want nil: the fresh read owns the error", msg)
	}
}

func TestSecondRefreshDropsOlderCached(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	p1, p2 := mePR("o/r", 1), mePR("o/r", 2)
	m := twoPhaseBoard(t, src, p1)
	m.refreshCmd(true)
	first := m.cachedSeq
	m.refreshCmd(true)
	if m.cachedSeq == first {
		t.Fatal("a second refresh kept the first's seq")
	}
	layout := boardLayout(m)

	m, _ = update(m, cachedOpen(first, p1, p2))

	if got := boardLayout(m); !slices.Equal(got, layout) {
		t.Errorf("layout = %v, want %v unchanged by the superseded cached result", got, layout)
	}
}

func TestCachedPaintKeepsCursorOnPR(t *testing.T) {
	src, _ := forgedSourceServing(t, "o/r")
	p0 := repoPR("o/r", 9, "me", "2025-01-01")
	p1 := repoPR("o/r", 1, "me", "2026-01-01")
	p2 := repoPR("o/r", 2, "me", "2026-01-02")
	p3 := repoPR("o/r", 3, "me", "2026-01-03")
	newest := repoPR("o/r", 7, "me", "2026-02-01")
	m := twoPhaseBoard(t, src, p1, p2, p3)
	cursorOn := func(m *Model, number int) {
		for i := range m.section.Len() {
			if r, _ := m.refAt(i); r.Number == number {
				m.cursor = i
				return
			}
		}
		t.Fatalf("no row #%d", number)
	}
	cursorOn(&m, 2)
	before := m.cursor
	m.refreshCmd(true)
	seq := m.cachedSeq
	onPR := func(m Model) int { r, _ := m.refAt(m.cursor); return r.Number }

	m, _ = update(m, cachedOpen(seq, p0, p1, p2, p3, newest))
	if got := onPR(m); got != 2 {
		t.Errorf("cursor on #%d after the cached paint, want #2", got)
	}
	if m.cursor == before {
		t.Error("setup: the cached rows did not move #2, the test proves nothing")
	}

	m, _ = update(m, freshOpen(seq, p0, p1, p2, p3, newest))
	if got := onPR(m); got != 2 {
		t.Errorf("cursor on #%d after the fresh paint, want #2", got)
	}
}

func TestCachedCmdOverDeadSocketYieldsNilMsg(t *testing.T) {
	src := gh.NewForgedSource(gh.NewGraphSource("", "o/r"), client.New(filepath.Join(t.TempDir(), "absent.sock")))
	m := staleModel(nil)
	m.SetPRSource(src)
	m.SetCrossRepoSource(src)

	if msg := asCached(m.sectionsFetchCmdMode(readCached), 1)(); msg != nil {
		t.Errorf("sections msg = %+v, want nil", msg)
	}
	if msg := asCached(m.fetchCmdMode("is:merged", readCached), 1)(); msg != nil {
		t.Errorf("flat msg = %+v, want nil", msg)
	}
}
