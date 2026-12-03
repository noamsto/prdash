package ui

import (
	"slices"
	"testing"
	"time"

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

func paintMergeOrder(t *testing.T) Model {
	t.Helper()
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.width, m.height = 100, 40
	review, open, cross := mergeOrderFixture()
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
			m := withCursorOn(t, paintMergeOrder(t), tt.merge)
			before := boardLayout(m)

			var merged gh.PR
			for _, p := range m.section.(*PRSection).prs {
				if p.Ref() == tt.merge {
					merged = p
				}
			}
			m, _ = update(m, actionDoneMsg{merged: []gh.PR{merged}})
			if got := boardLayout(m); !slices.Equal(got, before) {
				t.Fatalf("after the optimistic merge:\n got %v\nwant %v", got, before)
			}

			review, open, cross := mergeOrderFixture()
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
	mk := func(n int, upd time.Time) gh.PR {
		p := openPR(n, "me")
		p.UpdatedAt = upd
		return p
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m, _ := mutationModel(t, []gh.PR{mk(3, base), mk(2, base), mk(1, base)})
	before := boardLayout(m)
	merge := gh.PRRef{Repo: m.repo, Number: 2}
	m = withCursorOn(t, m, merge)
	m, _ = update(m, actionDoneMsg{merged: []gh.PR{mk(2, base)}})
	m.setPRs([]gh.PR{mk(3, base), mk(2, bump), mk(1, base)})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("flat board after merge:\n got %v\nwant %v", got, before)
	}
	if ref, ok := m.cursorRef(); !ok || ref != merge {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, merge)
	}
}

// TestMergeKeepsLaunchStackOrder: the launch group orders by number, so a
// stack there only moves if its members change units. Merging the base of a
// stack whose numbers straddle another row must leave that row where it was.
func TestMergeKeepsLaunchStackOrder(t *testing.T) {
	layer := func(n, pos int) gh.PR {
		p := repoPR(launchRepo, n, "me", "2026-01-01")
		p.Stack = &gh.PRStack{Number: 4, Size: 2, BaseRefName: "main"}
		p.StackPosition = pos
		return p
	}
	open := []gh.PR{layer(12, 2), repoPR(launchRepo, 10, "me", "2026-01-01"), layer(9, 1)}
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.width, m.height = 100, 40
	m.viewerLogin = "me"
	m.crossPRs = []gh.PR{repoPR("c/d", 5, "zed", "2026-01-01")}
	m.paintSections(nil, nil, open, m.crossPRs, "me", true, false)
	before := boardLayout(m)
	base := gh.PRRef{Repo: launchRepo, Number: 9}
	m = withCursorOn(t, m, base)

	m, _ = update(m, actionDoneMsg{merged: []gh.PR{open[2]}})
	child := layer(12, 0)
	child.Stack, child.UpdatedAt = nil, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	m, _ = update(m, sectionsFetchedMsg{
		state: "open", open: []gh.PR{child, open[1]}, cross: m.crossPRs, crossOK: true,
	})
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the refetch:\n got %v\nwant %v", got, before)
	}
	if ref, ok := m.cursorRef(); !ok || ref != base {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, base)
	}
}

// TestMergeKeepsBoardOrderThroughWatchRefresh: forged's watch repaints single
// rows (ReplacePR) with the merge's bumped, stack-stripped fields before the
// full refetch lands.
func TestMergeKeepsBoardOrderThroughWatchRefresh(t *testing.T) {
	bump := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	base := gh.PRRef{Repo: "c/d", Number: 9}
	m := withCursorOn(t, paintMergeOrder(t), base)
	before := boardLayout(m)
	_, _, cross := mergeOrderFixture()
	m, _ = update(m, actionDoneMsg{merged: []gh.PR{cross[1]}})
	for _, p := range cross[:2] {
		p.Stack, p.StackPosition, p.UpdatedAt = nil, 0, bump
		m, _ = update(m, prRefreshedMsg{ref: p.Ref(), pr: p})
	}
	if got := boardLayout(m); !slices.Equal(got, before) {
		t.Fatalf("after the watch refresh:\n got %v\nwant %v", got, before)
	}
	if ref, ok := m.cursorRef(); !ok || ref != base {
		t.Fatalf("cursor on %v (ok=%v), want %v", ref, ok, base)
	}
}
