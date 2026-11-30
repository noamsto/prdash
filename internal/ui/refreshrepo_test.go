package ui

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/noamsto/prdash/internal/gh"
)

var (
	keyCtrlShiftR = tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl | tea.ModShift}
	keyF5         = tea.KeyPressMsg{Code: tea.KeyF5}
)

func mePR(repo string, number int) gh.PR {
	return repoPR(repo, number, "me", "2026-01-01")
}

// repoRefreshBoard paints the launch repo plus a/b and c/d rows the viewer
// authored, then drops a/b#5 and c/d#8 unrequested so both are held.
func repoRefreshBoard(t *testing.T, cross *fakeCrossSource) (Model, *scriptedPRSource) {
	t.Helper()
	src := &scriptedPRSource{script: []scriptedFetch{{}}}
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.width, m.height = 100, 40
	m.viewerLogin = "me"
	m.SetPRSource(src)
	m.SetCrossRepoSource(cross)
	review, open, _ := repoGroupFixture()
	all := []gh.PR{mePR("a/b", 5), mePR("c/d", 9), mePR("c/d", 8)}
	m.paintSections(review, nil, open, all, "me", true, false)
	m.paintSections(review, nil, open, []gh.PR{mePR("c/d", 9)}, "me", false, false)
	for _, ref := range []gh.PRRef{{Repo: "a/b", Number: 5}, {Repo: "c/d", Number: 8}} {
		if _, held := m.held[ref]; !held {
			t.Fatalf("setup: %v not held: %v", ref, m.held)
		}
	}
	return m, src
}

func cursorOnRepo(t *testing.T, m *Model, repo string) {
	t.Helper()
	i, ok := m.section.(*PRSection).firstRowIndex(repo)
	if !ok {
		t.Fatalf("no row for %s", repo)
	}
	m.cursor = i
}

// headerFocusOn puts the cursor on repo's group header, the way stepping up onto it does.
func headerFocusOn(t *testing.T, m *Model, repo string) {
	t.Helper()
	cursorOnRepo(t, m, repo)
	m.setHeaderFocus(repo)
	if _, hdr := m.headerRepo(); !hdr {
		t.Fatalf("setup: no header focus on %s", repo)
	}
}

func landRepoRefresh(t *testing.T, m Model, key tea.Msg) Model {
	t.Helper()
	m, cmd := update(m, key)
	for _, msg := range collectMsgs(t, cmd) {
		m, _ = update(m, msg)
	}
	return m
}

func TestCtrlRRefreshesTheWholeBoardFromAnyCursor(t *testing.T) {
	for name, place := range map[string]func(*testing.T, *Model){
		"pr row":       func(t *testing.T, m *Model) { cursorOnRepo(t, m, "c/d") },
		"group header": func(t *testing.T, m *Model) { headerFocusOn(t, m, "c/d") },
	} {
		t.Run(name, func(t *testing.T) {
			cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
			m, src := repoRefreshBoard(t, cross)
			place(t, &m)

			m = landRepoRefresh(t, m, keyMsg("ctrl+r"))

			if src.calls != 3 || cross.callCount() != 1 {
				t.Errorf("launch fetches = %d, cross = %d, want 3 and 1", src.calls, cross.callCount())
			}
			if want := []string{crossRepoFilter}; !slices.Equal(cross.filters, want) {
				t.Errorf("cross filters = %v, want %v", cross.filters, want)
			}
			if len(m.held) != 0 {
				t.Errorf("held = %v, want empty after a full refresh", m.held)
			}
			if got := boardLayout(m); slices.Contains(got, "a/b#05") {
				t.Errorf("layout = %v, want the dropped a/b#5 gone", got)
			}
		})
	}
}

func TestHeaderRRefreshesOnlyThatRepo(t *testing.T) {
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9), mePR("c/d", 7), mePR("a/b", 6)}}
	m, src := repoRefreshBoard(t, cross)
	headerFocusOn(t, &m, "c/d")
	before := boardLayout(m)

	m = landRepoRefresh(t, m, keyMsg("r"))

	if src.calls != 0 {
		t.Errorf("launch fetches = %d, want 0", src.calls)
	}
	if want := []string{crossRepoFilter + " repo:c/d"}; !slices.Equal(cross.filters, want) {
		t.Errorf("cross filters = %v, want %v", cross.filters, want)
	}
	want := []string{"owner/repo#01", "owner/repo#02", "owner/repo#03", "a/b#05", "c/d#09", "c/d#07"}
	if got := boardLayout(m); !slices.Equal(got, want) {
		t.Errorf("layout = %v, want %v (was %v)", got, want, before)
	}
	if _, held := m.held[gh.PRRef{Repo: "c/d", Number: 8}]; held {
		t.Error("c/d#8 still held after refreshing c/d")
	}
	if _, held := m.held[gh.PRRef{Repo: "a/b", Number: 5}]; !held {
		t.Error("a/b#5 lost its held state to a c/d refresh")
	}
}

func TestHeaderROnLaunchRepoRunsOnlyTheLaunchSearches(t *testing.T) {
	cross := &fakeCrossSource{}
	m, src := repoRefreshBoard(t, cross)
	headerFocusOn(t, &m, launchRepo)

	m = landRepoRefresh(t, m, keyMsg("r"))

	if src.calls != 3 || cross.callCount() != 0 {
		t.Errorf("launch fetches = %d, cross = %d, want 3 and 0", src.calls, cross.callCount())
	}
	if got := boardLayout(m); !slices.Contains(got, "c/d#09") || !slices.Contains(got, "a/b#05") {
		t.Errorf("layout = %v, want other repos' rows untouched", got)
	}
	if _, held := m.held[gh.PRRef{Repo: "a/b", Number: 5}]; !held {
		t.Error("a/b#5 lost its held state to a launch-repo refresh")
	}
}

func TestRKeyOnPRRowStillReruns(t *testing.T) {
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
	m, src := repoRefreshBoard(t, cross)
	cursorOnRepo(t, &m, "c/d")

	m, _ = update(m, keyMsg("r"))

	if m.actionStatus == nil || m.actionStatus.run != "Rerunning checks" {
		t.Errorf("actionStatus = %+v, want the rerun checks action", m.actionStatus)
	}
	if src.calls != 0 || cross.callCount() != 0 {
		t.Errorf("launch fetches = %d, cross = %d, want no refresh", src.calls, cross.callCount())
	}
}

func TestCtrlShiftRIsUnbound(t *testing.T) {
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
	m, src := repoRefreshBoard(t, cross)
	cursorOnRepo(t, &m, "c/d")

	m = landRepoRefresh(t, m, keyCtrlShiftR)

	if src.calls != 0 || cross.callCount() != 0 {
		t.Errorf("launch fetches = %d, cross = %d, want no refresh", src.calls, cross.callCount())
	}
	if len(m.held) != 2 {
		t.Errorf("held = %v, want both held rows kept", m.held)
	}
}

func TestHeaderRKeyOnGroupFoldStopTargetsThatRepo(t *testing.T) {
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
	m, _ := repoRefreshBoard(t, cross)
	cursorOnRepo(t, &m, "c/d")
	m = press(m, "e")
	if !m.section.(*PRSection).isFoldStop(m.cursor) {
		t.Fatal("setup: cursor is not on a fold stop")
	}

	landRepoRefresh(t, m, keyMsg("r"))

	if want := []string{crossRepoFilter + " repo:c/d"}; !slices.Equal(cross.filters, want) {
		t.Errorf("cross filters = %v, want %v", cross.filters, want)
	}
}

func TestHeaderRKeepsOnlyViewerRowsInForeignRepos(t *testing.T) {
	other := repoPR("c/d", 4, "zed", "2026-01-01")
	cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9), other}}
	m, _ := repoRefreshBoard(t, cross)
	headerFocusOn(t, &m, "c/d")

	m = landRepoRefresh(t, m, keyMsg("r"))
	if got := boardLayout(m); slices.Contains(got, "c/d#04") {
		t.Errorf("layout = %v, want zed's PR in a repo the viewer does not own filtered out", got)
	}

	owned := repoPR("me/own", 4, "zed", "2026-01-01")
	cross.prs = []gh.PR{owned}
	m.crossPRs = append(m.crossPRs, mePR("me/own", 1))
	m.paintSections(m.lastReview, nil, m.lastOpen, m.crossPRs, "me", false, false)
	headerFocusOn(t, &m, "me/own")
	m = landRepoRefresh(t, m, keyMsg("r"))
	if got := boardLayout(m); !slices.Contains(got, "me/own#04") {
		t.Errorf("layout = %v, want others' PRs kept in a repo the viewer owns", got)
	}
}

func TestHeaderRReadsTheTargetRepoFresh(t *testing.T) {
	src, log := forgedSourceRecordingMaxAge(t, launchRepo)
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.SetPRSource(src)
	m.SetCrossRepoSource(src)
	m.viewerLogin = "me"

	m.repoSectionsFetchCmd("other/x")()

	ages, queries := log.snapshot(), log.searches()
	if len(ages) != 2 {
		t.Fatalf("searches = %v, want 2", ages)
	}
	for i, a := range ages {
		if a != "0s" {
			t.Errorf("max_age = %q, want 0s", a)
		}
		if !strings.Contains(queries[i], "repo:other/x") {
			t.Errorf("query = %q, want it narrowed to repo:other/x", queries[i])
		}
	}
}

func TestFullRefreshKeysRefetchEverythingAndClearHeld(t *testing.T) {
	for name, key := range map[string]tea.Msg{
		"ctrl+r": keyMsg("ctrl+r"),
		"f5":     keyF5,
	} {
		t.Run(name, func(t *testing.T) {
			cross := &fakeCrossSource{prs: []gh.PR{mePR("c/d", 9)}}
			m, src := repoRefreshBoard(t, cross)
			cursorOnRepo(t, &m, "c/d")

			m = landRepoRefresh(t, m, key)

			if src.calls != 3 || cross.callCount() != 1 {
				t.Errorf("launch fetches = %d, cross = %d, want 3 and 1", src.calls, cross.callCount())
			}
			if want := []string{crossRepoFilter}; !slices.Equal(cross.filters, want) {
				t.Errorf("cross filters = %v, want %v", cross.filters, want)
			}
			if len(m.held) != 0 {
				t.Errorf("held = %v, want empty after a full refresh", m.held)
			}
			if got := boardLayout(m); slices.Contains(got, "a/b#05") {
				t.Errorf("layout = %v, want the dropped a/b#5 gone", got)
			}
		})
	}
}

func TestFullRefreshKeysDropHeldRows(t *testing.T) {
	for name, key := range map[string]tea.Msg{"ctrl+r": keyMsg("ctrl+r"), "f5": keyF5} {
		t.Run(name, func(t *testing.T) {
			src := &scriptedPRSource{script: []scriptedFetch{{prs: []gh.PR{mergedPR(30, "alice"), mergedPR(28, "alice")}}}}
			m := heldBoard(t, src)

			_, cmd := m.Update(key)
			msg := listFetchMsg(t, cmd)
			if fm, ok := msg.(prsFetchedMsg); !ok || !fm.replace {
				t.Fatalf("fetch = %+v, want a prsFetchedMsg marked replace", msg)
			}
			u, _ := m.Update(msg)
			m = u.(Model)

			if got := shownNumbers(m); !slices.Equal(got, []int{28, 30}) {
				t.Errorf("shown = %v, want [28 30]", got)
			}
			if len(m.held) != 0 {
				t.Errorf("held = %v, want empty", m.held)
			}
		})
	}
}

func TestHeaderRFallsBackToFullRefresh(t *testing.T) {
	t.Run("single-repo board", func(t *testing.T) {
		cross := &fakeCrossSource{}
		m, src := repoRefreshBoard(t, cross)
		review, open, _ := repoGroupFixture()
		m.crossPRs = nil
		m.paintSections(review, nil, open, nil, "me", true, false)
		headerFocusOn(t, &m, launchRepo)

		landRepoRefresh(t, m, keyMsg("r"))

		if src.calls != 3 || !slices.Equal(cross.filters, []string{crossRepoFilter}) {
			t.Errorf("launch fetches = %d, cross filters = %v, want a full refresh", src.calls, cross.filters)
		}
	})
	t.Run("empty viewer login", func(t *testing.T) {
		cross := &fakeCrossSource{}
		m, src := repoRefreshBoard(t, cross)
		headerFocusOn(t, &m, "c/d")
		m.viewerLogin = ""

		landRepoRefresh(t, m, keyMsg("r"))

		if src.calls != 3 || !slices.Equal(cross.filters, []string{crossRepoFilter}) {
			t.Errorf("launch fetches = %d, cross filters = %v, want a full refresh", src.calls, cross.filters)
		}
	})
	t.Run("runs board", func(t *testing.T) {
		rs := &fakeRunsSource{}
		m := runsBoard(t, rs)
		before := rs.listCalls

		landRepoRefresh(t, m, keyMsg("ctrl+r"))
		if rs.listCalls != before+1 {
			t.Errorf("run lists = %d, want %d", rs.listCalls, before+1)
		}
	})
	t.Run("issues board", func(t *testing.T) {
		m, _ := repoRefreshBoard(t, &fakeCrossSource{})
		m.mode = "issue"
		if _, ok := m.headerRefreshRepo(); ok {
			t.Error("issues board has a repo scope")
		}
	})
}

func TestHeaderRRepoFetchFailureLeavesTheBoardIntact(t *testing.T) {
	t.Run("launch repo", func(t *testing.T) {
		m, src := repoRefreshBoard(t, &fakeCrossSource{})
		src.script = []scriptedFetch{{err: errors.New("search down")}}
		headerFocusOn(t, &m, launchRepo)
		layout, held := boardLayout(m), maps.Clone(m.held)

		m = landRepoRefresh(t, m, keyMsg("r"))

		if m.refreshing {
			t.Error("refreshing still set after the failed fetch")
		}
		if m.fetchErr == nil || !strings.Contains(m.fetchErr.Error(), "search down") {
			t.Errorf("fetchErr = %v, want the fetch error marking the board stale", m.fetchErr)
		}
		if v := viewText(m); !strings.Contains(v, "stale") || !strings.Contains(v, "search down") {
			t.Errorf("view lacks the stale hint:\n%s", v)
		}
		if got := boardLayout(m); !slices.Equal(got, layout) {
			t.Errorf("layout = %v, want unchanged %v", got, layout)
		}
		if !maps.Equal(m.held, held) {
			t.Errorf("held = %v, want unchanged %v", m.held, held)
		}
	})
	t.Run("foreign repo", func(t *testing.T) {
		cross := &fakeCrossSource{err: errors.New("search down")}
		m, _ := repoRefreshBoard(t, cross)
		headerFocusOn(t, &m, "c/d")
		layout, held := boardLayout(m), maps.Clone(m.held)

		m = landRepoRefresh(t, m, keyMsg("r"))

		if m.refreshing {
			t.Error("refreshing still set after the failed fetch")
		}
		if m.actionStatus == nil || !strings.Contains(m.actionStatus.fail, "Other repos: search down") {
			t.Errorf("status = %+v, want the Other repos hint", m.actionStatus)
		}
		if got := boardLayout(m); !slices.Equal(got, layout) {
			t.Errorf("layout = %v, want unchanged %v", got, layout)
		}
		if !maps.Equal(m.held, held) {
			t.Errorf("held = %v, want unchanged %v", m.held, held)
		}
	})
}

func TestForeignRepoRefreshKeepsLaunchRepoError(t *testing.T) {
	m := NewModel("/repo", "is:open", nil)
	m.SetRepo(launchRepo)
	m.width, m.height = 100, 40
	m.viewerLogin = "me"
	m.SetPRSource(&scriptedPRSource{script: []scriptedFetch{{err: errors.New("search down")}}})
	m.SetCrossRepoSource(&fakeCrossSource{})
	m, _ = update(m, fetchFailedMsg{err: errors.New("search down"), filter: m.filter, replace: true})
	if m.err == nil {
		t.Fatal("setup: launch repo failure with no rows did not blank the board")
	}

	m, _ = update(m, sectionsFetchedMsg{repo: "c/d", state: m.state})

	if m.err == nil || !strings.Contains(m.err.Error(), "search down") {
		t.Errorf("err = %v, want the launch repo failure still set", m.err)
	}
	if v := viewText(m); !strings.Contains(v, "search down") {
		t.Errorf("view lost the launch repo error:\n%s", v)
	}
}

func TestCtrlROnIssuesBoardRunsTheFullIssueRefresh(t *testing.T) {
	fs := &fakeIssueSource{issues: []gh.Issue{{Number: 3, Title: "x"}}}
	m := issueSourceModel(t)
	m.SetIssueSource(fs)
	m.mode = "issue"
	m.section = NewIssueSection(m.filter)
	if !m.issueSectionsDefault() {
		t.Fatal("setup: not on the default issues board")
	}

	landRepoRefresh(t, m, keyMsg("ctrl+r"))

	if len(fs.calls) != 3 {
		t.Errorf("issue fetches = %d, want the 3 default-board searches", len(fs.calls))
	}
}

func TestLegendListsBothRefreshKeys(t *testing.T) {
	has := func(m Model, key, label string) bool {
		for _, g := range m.keyPanes() {
			for _, k := range g.hints {
				if k.key == key && k.label == label {
					return true
				}
			}
		}
		return false
	}
	m, _ := repoRefreshBoard(t, &fakeCrossSource{})
	if !has(m, "ctrl+r / F5", "refresh all") || !has(m, "r", "refresh repo (on header)") {
		t.Errorf("PR legend lacks the refresh all / refresh repo entries: %v", m.keyPanes())
	}
	m.mode = "run"
	if !has(m, "ctrl+r", "refresh") || has(m, "ctrl+r / F5", "refresh all") {
		t.Error("runs legend should list a single refresh entry")
	}
}

func TestHeaderHintsNameRefreshRepo(t *testing.T) {
	m, _ := repoRefreshBoard(t, &fakeCrossSource{})
	headerFocusOn(t, &m, "c/d")

	_, hints := m.actionHints()
	if !slices.ContainsFunc(hints, func(k keyHint) bool { return k.key == "r" && k.label == "refresh repo" }) {
		t.Errorf("header actions = %v, want an r refresh repo entry", hints)
	}
	if got := m.headerActionHint("c/d"); !strings.Contains(got, "r refresh repo") {
		t.Errorf("header preview hint = %q, want it to name r refresh repo", got)
	}
}
