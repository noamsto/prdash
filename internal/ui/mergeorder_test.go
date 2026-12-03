package ui

import (
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/noamsto/prdash/internal/action"
	"github.com/noamsto/prdash/internal/gh"
)

// mergeOrderFixture is the launch repo's rows plus two other repos: c/d holds
// a two-layer stack (#9 under #10) and a plain #8; a/b holds #5. Recency, which
// orders the non-launch groups and their units, runs c/d stack > c/d#8 > a/b.
func mergeOrderFixture() (review, open, cross []gh.PR) {
	review, open, _ = repoGroupFixture()
	layer := func(n, pos int, updated string) gh.PR {
		p := repoPR("c/d", n, "zed", updated)
		p.Stack = &gh.PRStack{Number: 3, Size: 2, BaseRefName: "main"}
		p.StackPosition = pos
		return p
	}
	cross = []gh.PR{
		layer(10, 2, "2026-03-02"),
		layer(9, 1, "2026-03-01"),
		repoPR("c/d", 8, "zed", "2026-02-01"),
		repoPR("a/b", 5, "zed", "2026-01-01"),
	}
	return review, open, cross
}

// mergeable lets the native merge accept every row.
func mergeable(prs ...[]gh.PR) {
	for _, list := range prs {
		for i := range list {
			list[i].ID, list[i].Mergeable = "node", "MERGEABLE"
		}
	}
}

// dispatchMerge presses merge on ref and returns the settle message the merge
// call produced, not yet delivered: the watch can land before it.
func dispatchMerge(t *testing.T, m Model, ref gh.PRRef) (Model, tea.Msg) {
	t.Helper()
	m = withCursorOn(t, m, ref)
	msg := driveBulk(t, m.runBulk(action.DefaultPRActions()["m"]))
	if done, ok := msg.(actionDoneMsg); !ok || done.err != nil || len(done.merged) != 1 {
		t.Fatalf("merge dispatch produced %+v, want a successful actionDoneMsg", msg)
	}
	return m, msg
}

func paintMergeOrder(t *testing.T) Model {
	t.Helper()
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.SetPRSource(stubSource{})
	m.SetMutationSource(&fakeMutationSource{})
	m.width, m.height = 100, 40
	review, open, cross := mergeOrderFixture()
	mergeable(review, open, cross)
	m.crossPRs, m.viewerLogin = cross, "me"
	m.paintSections(review, nil, open, cross, "me", true, false)
	return m
}

func withCursorOn(t *testing.T, m Model, ref gh.PRRef) Model {
	t.Helper()
	ps := m.section.(*PRSection)
	for i := range ps.Len() {
		if !ps.isFoldStop(i) && ps.refAt(i) == ref {
			m.cursor = i
			return m
		}
	}
	t.Fatalf("%v not on the board", ref)
	return m
}

// TestMergeKeepsBoardOrder: merging a row must leave every row where it was,
// through the optimistic patch and the refetch that follows, whichever way the
// server answers (the merged PR still listed with a bumped UpdatedAt, or gone;
// a stack's children retargeted and bumped too).
func TestMergeKeepsBoardOrder(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		merge   gh.PRRef
		refetch func(cross []gh.PR) []gh.PR
	}{
		{
			name:  "newest-but-one unit in a non-launch repo, still listed and bumped",
			merge: gh.PRRef{Repo: "c/d", Number: 8},
			refetch: func(cross []gh.PR) []gh.PR {
				for i := range cross {
					if cross[i].Number == 8 {
						cross[i].UpdatedAt = bump
					}
				}
				return cross
			},
		},
		{
			name:  "last repo group, still listed and bumped",
			merge: gh.PRRef{Repo: "a/b", Number: 5},
			refetch: func(cross []gh.PR) []gh.PR {
				for i := range cross {
					if cross[i].Repo == "a/b" {
						cross[i].UpdatedAt = bump
					}
				}
				return cross
			},
		},
		{
			name:  "stack base merged: gone from search, child retargeted and bumped",
			merge: gh.PRRef{Repo: "c/d", Number: 9},
			refetch: func(cross []gh.PR) []gh.PR {
				var out []gh.PR
				for _, p := range cross {
					switch p.Number {
					case 9:
						continue
					case 10:
						p.Stack, p.StackPosition, p.BaseRefName, p.UpdatedAt = nil, 0, "main", bump
					}
					out = append(out, p)
				}
				return out
			},
		},
		{
			name:  "stack base merged: still listed with its stack stripped, child bumped",
			merge: gh.PRRef{Repo: "c/d", Number: 9},
			refetch: func(cross []gh.PR) []gh.PR {
				for i := range cross {
					switch cross[i].Number {
					case 9, 10:
						cross[i].Stack, cross[i].StackPosition, cross[i].UpdatedAt = nil, 0, bump
					}
				}
				return cross
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := paintMergeOrder(t)
			before := boardLayout(m)

			m, done := dispatchMerge(t, m, tt.merge)
			m, _ = update(m, done)
			if got := boardLayout(m); !slices.Equal(got, before) {
				t.Fatalf("after the optimistic merge:\n got %v\nwant %v", got, before)
			}

			review, open, cross := mergeOrderFixture()
			mergeable(review, open, cross)
			m, _ = update(m, sectionsFetchedMsg{
				state: "open", review: review, open: open,
				cross: tt.refetch(cross), crossOK: true,
			})
			if got := boardLayout(m); !slices.Equal(got, before) {
				t.Fatalf("after the refetch:\n got %v\nwant %v", got, before)
			}
			if ref, ok := m.cursorRef(); !ok || ref != tt.merge {
				t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, tt.merge)
			}
		})
	}
}

// TestMergeKeepsFlatBoardOrder: the single-author board sorts by number, a key
// a merge cannot change.
func TestMergeKeepsFlatBoardOrder(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(n int, upd time.Time) gh.PR {
		p := openPR(n, "me")
		p.ID, p.Mergeable, p.UpdatedAt = "node", "MERGEABLE", upd
		return p
	}
	m, _ := mutationModel(t, []gh.PR{mk(3, base), mk(2, base), mk(1, base)})
	before := boardLayout(m)
	merge := gh.PRRef{Repo: m.repo, Number: 2}
	m, done := dispatchMerge(t, m, merge)
	m, _ = update(m, done)
	m.setPRs([]gh.PR{mk(3, base), mk(2, bump), mk(1, base)})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("flat board after merge:\n got %v\nwant %v", got, before)
	}
	if ref, ok := m.cursorRef(); !ok || ref != merge {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, merge)
	}
}

// paintMerge paints the board with the launch repo's rows, any stacks, and the
// given other-repo rows.
func paintMerge(t *testing.T, open, cross []gh.PR) Model {
	t.Helper()
	mergeable(open, cross)
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.SetPRSource(stubSource{})
	m.SetMutationSource(&fakeMutationSource{})
	m.width, m.height = 100, 40
	m.crossPRs, m.viewerLogin = cross, "me"
	m.paintSections(nil, nil, open, cross, "me", true, false)
	return m
}

func stackLayer(repo string, stack, n, pos int, author, updated string) gh.PR {
	p := repoPR(repo, n, author, updated)
	p.Stack = &gh.PRStack{Number: stack, Size: 2, BaseRefName: "main"}
	p.StackPosition = pos
	return p
}

// TestMergeKeepsLaunchStackOrder: a launch-group stack straddling another
// author's category must keep its rows, labels and order once its base merges.
func TestMergeKeepsLaunchStackOrder(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	open := func() []gh.PR {
		return []gh.PR{
			stackLayer(launchRepo, 4, 12, 2, "bob", "2026-01-01"),
			repoPR(launchRepo, 10, "me", "2026-01-01"),
			stackLayer(launchRepo, 4, 9, 1, "me", "2026-01-01"),
		}
	}
	cross := []gh.PR{repoPR("c/d", 5, "zed", "2026-01-01")}
	m := paintMerge(t, open(), cross)
	before := boardLayout(m)
	base := gh.PRRef{Repo: launchRepo, Number: 9}

	m, done := dispatchMerge(t, m, base)
	m, _ = update(m, done)
	child := stackLayer(launchRepo, 4, 12, 0, "bob", "2026-01-01")
	child.Stack, child.UpdatedAt = nil, bump
	fresh := []gh.PR{child, open()[1]}
	mergeable(fresh)
	m, _ = update(m, sectionsFetchedMsg{state: "open", open: fresh, cross: cross, crossOK: true})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the refetch:\n got %v\nwant %v", got, before)
	}
	ps := m.section.(*PRSection)
	if a, b := ps.unitLabelAt(slices.Index(before, "owner/repo#09")), ps.unitLabelAt(slices.Index(before, "owner/repo#12")); a != b {
		t.Fatalf("stack split into units %q and %q", a, b)
	}
	if ref, ok := m.cursorRef(); !ok || ref != base {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, base)
	}
}

// TestMergeKeepsBoardOrderThroughWatchRefresh: forged's watch repaints single
// rows with the merge's bumped, stack-stripped fields while the merge call is
// still settling, before the refetch lands.
func TestMergeKeepsBoardOrderThroughWatchRefresh(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cross := func() []gh.PR {
		return []gh.PR{
			repoPR("c/d", 8, "zed", "2026-02-01"),
			stackLayer("a/b", 7, 6, 2, "zed", "2026-01-02"),
			stackLayer("a/b", 7, 5, 1, "zed", "2026-01-01"),
		}
	}
	m := paintMerge(t, nil, cross())
	before := boardLayout(m)
	base := gh.PRRef{Repo: "a/b", Number: 5}

	m, done := dispatchMerge(t, m, base)
	for _, p := range cross()[1:] {
		p.Stack, p.StackPosition, p.UpdatedAt = nil, 0, bump
		mergeable([]gh.PR{p})
		m, _ = update(m, prRefreshedMsg{ref: p.Ref(), pr: p})
	}
	m, _ = update(m, done)
	fresh := cross()[:2]
	fresh[1].Stack, fresh[1].StackPosition, fresh[1].UpdatedAt = nil, 0, bump
	mergeable(fresh)
	m, _ = update(m, sectionsFetchedMsg{state: "open", cross: fresh, crossOK: true})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the watch refresh and refetch:\n got %v\nwant %v", got, before)
	}
	if ref, ok := m.cursorRef(); !ok || ref != base {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, base)
	}
}

// TestExplicitRefreshDropsMergePins: a requested replace (ctrl+r) may re-sort,
// so it forgets the pins a merge set.
func TestExplicitRefreshDropsMergePins(t *testing.T) {
	cross := []gh.PR{repoPR("c/d", 8, "zed", "2026-02-01"), repoPR("a/b", 5, "zed", "2026-01-01")}
	m := paintMerge(t, nil, cross)
	m, done := dispatchMerge(t, m, gh.PRRef{Repo: "a/b", Number: 5})
	m, _ = update(m, done)
	fresh := []gh.PR{repoPR("c/d", 8, "zed", "2026-02-01"), repoPR("a/b", 5, "zed", "2026-09-01")}
	mergeable(fresh)
	m.paintSections(nil, nil, nil, fresh, "me", true, false)
	layout := boardLayout(m)
	if len(layout) == 0 {
		t.Fatal("board is empty after the refresh")
	}
	if got, want := layout[0], "a/b#05"; got != want {
		t.Fatalf("first row after ctrl+r = %s, want %s: pins must not outlive a requested refresh", got, want)
	}
}

// TestScopedRefreshKeepsOtherReposPins: refreshing one repo's group header
// must not release another repo's merge pins.
func TestScopedRefreshKeepsOtherReposPins(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cross := []gh.PR{repoPR("c/d", 8, "zed", "2026-02-01"), repoPR("a/b", 5, "zed", "2026-01-01")}
	m := paintMerge(t, nil, cross)
	before := boardLayout(m)
	m, done := dispatchMerge(t, m, gh.PRRef{Repo: "a/b", Number: 5})
	m, _ = update(m, done)
	m.paintSectionsScoped(nil, nil, nil, []gh.PR{
		repoPR("c/d", 8, "zed", "2026-02-01"), func() gh.PR { p := repoPR("a/b", 5, "zed", "2026-01-01"); p.UpdatedAt = bump; return p }(),
	}, "me", true, false, "c/d")
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after refreshing c/d alone:\n got %v\nwant %v", got, before)
	}
}

// TestFrozenStackNeverOverridesLiveStack: a retargeted row the server still
// reports in a stack keeps that live data, which cascade and stack merge plan
// from.
func TestFrozenStackNeverOverridesLiveStack(t *testing.T) {
	open := []gh.PR{stackLayer(launchRepo, 4, 12, 2, "me", "2026-01-01"), stackLayer(launchRepo, 4, 9, 1, "me", "2026-01-01")}
	m := paintMerge(t, open, nil)
	m, done := dispatchMerge(t, m, gh.PRRef{Repo: launchRepo, Number: 9})
	m, _ = update(m, done)
	moved := stackLayer(launchRepo, 8, 12, 3, "me", "2026-01-01")
	mergeable([]gh.PR{moved})
	m, _ = update(m, sectionsFetchedMsg{state: "open", open: []gh.PR{moved}, crossOK: true})
	got := m.section.(*PRSection).prAt(slices.Index(boardLayout(m), "owner/repo#12"))
	if got.Stack == nil || got.Stack.Number != 8 || got.StackPosition != 3 {
		t.Fatalf("#12 stack = %+v pos %d, want the live stack 8 at 3", got.Stack, got.StackPosition)
	}
}

// TestSingleMergeFreezesOrderThroughWatchRefresh: the single-row merge path
// pins the order before its settle, as the bulk path does.
func TestSingleMergeFreezesOrderThroughWatchRefresh(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	open := []gh.PR{stackLayer(launchRepo, 4, 12, 2, "me", "2026-01-01"), stackLayer(launchRepo, 4, 9, 1, "me", "2026-01-01")}
	m := paintMerge(t, open, nil)
	before := boardLayout(m)
	base := gh.PRRef{Repo: launchRepo, Number: 9}
	m = withCursorOn(t, m, base)
	cmd, ok := m.singleNativeCmd(action.DefaultPRActions()["m"], m.section.VarsAt(m.cursor))
	if !ok {
		t.Fatal("single merge not dispatched")
	}
	done := driveBulk(t, cmd)
	for _, p := range []gh.PR{stackLayer(launchRepo, 4, 12, 0, "me", "2026-01-01"), stackLayer(launchRepo, 4, 9, 0, "me", "2026-01-01")} {
		p.Stack, p.UpdatedAt = nil, bump
		mergeable([]gh.PR{p})
		m, _ = update(m, prRefreshedMsg{ref: p.Ref(), pr: p})
	}
	m, _ = update(m, done)
	rest := stackLayer(launchRepo, 4, 12, 0, "me", "2026-01-01")
	rest.Stack, rest.UpdatedAt = nil, bump
	mergeable([]gh.PR{rest})
	m, _ = update(m, sectionsFetchedMsg{state: "open", open: []gh.PR{rest}, crossOK: true})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the watch refresh, settle and refetch:\n got %v\nwant %v", got, before)
	}
}

// TestMergeKeepsStackOrderAfterRenumberedSettle: once GitHub settles the stack
// it re-lists the remaining layers renumbered under the same stack, while the
// merged base is held with its old position. The unit keeps its order and
// every row keeps its live server data.
func TestMergeKeepsStackOrderAfterRenumberedSettle(t *testing.T) {
	layer := func(n, pos, size int) gh.PR {
		p := stackLayer(launchRepo, 4, n, pos, "me", "2026-01-01")
		p.Stack.Size = size
		return p
	}
	m := paintMerge(t, []gh.PR{layer(15, 3, 3), layer(12, 2, 3), layer(9, 1, 3)}, nil)
	before := boardLayout(m)
	base := gh.PRRef{Repo: launchRepo, Number: 9}

	m, done := dispatchMerge(t, m, base)
	m, _ = update(m, done)
	settled := []gh.PR{layer(15, 2, 2), layer(12, 1, 2)}
	mergeable(settled)
	m, _ = update(m, sectionsFetchedMsg{state: "open", open: settled, crossOK: true})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the renumbered settle:\n got %v\nwant %v", got, before)
	}
	ps := m.section.(*PRSection)
	for _, p := range ps.prs {
		if p.Number == 12 && (p.Stack == nil || p.StackPosition != 1 || p.Stack.Size != 2) {
			t.Fatalf("#12 = %+v pos %d, want the live server data (pos 1, size 2)", p.Stack, p.StackPosition)
		}
	}
	if a, b := ps.unitLabelAt(slices.Index(before, "owner/repo#09")), ps.unitLabelAt(slices.Index(before, "owner/repo#12")); a != b {
		t.Fatalf("stack split into units %q and %q", a, b)
	}
}
