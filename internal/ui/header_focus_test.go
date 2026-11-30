package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/noamsto/prdash/internal/gh"
)

// headerFocusModel is the repo-grouped board (owner/repo#1-3, c/d#9-8, a/b#5)
// with the worktree seams stubbed: c/d resolves to a checkout dir, every other
// repo reports a missing one, and preflight records that it never ran. The
// handoff file is set unless a subtest clears it.
func headerFocusModel(t *testing.T) (m Model, handoff, checkout string) {
	t.Helper()
	handoff = filepath.Join(t.TempDir(), "handoff")
	t.Setenv("PRDASH_ACTION_FILE", handoff)
	checkout = t.TempDir()

	oldCheckout, oldPreflight := checkoutForFn, preflightSwitchFn
	t.Cleanup(func() { checkoutForFn, preflightSwitchFn = oldCheckout, oldPreflight })
	checkoutForFn = func(_, repo string) (string, error) {
		if repo == "c/d" {
			return checkout, nil
		}
		return "", &gh.CheckoutError{Repo: repo, Path: "/root/" + repo}
	}
	preflightSwitchFn = func(string, string) (gh.SwitchPreflight, error) {
		t.Errorf("preflight ran for a repo header switch")
		return gh.SwitchPreflight{}, nil
	}

	m = repoGroupModel(t, []gh.PR{
		repoPR("a/b", 5, "zed", "2026-01-01"),
		repoPR("c/d", 9, "zed", "2026-03-01"),
		repoPR("c/d", 8, "zed", "2026-02-01"),
	})
	return m, handoff, checkout
}

// focusHeader walks the cursor onto repo's group header with k from its first
// row, so every header test goes through the real navigation path.
func focusHeader(t *testing.T, m Model, repo string) Model {
	t.Helper()
	i, ok := m.section.(*PRSection).firstRowIndex(repo)
	if !ok {
		t.Fatalf("no %s row on the board: %v", repo, boardLayout(m))
	}
	m.cursor = i
	m = press(m, "k")
	if r, ok := m.headerRepo(); !ok || r != repo {
		t.Fatalf("k from %s's first row %d did not focus its header: %q,%v layout %v", repo, i, r, ok, boardLayout(m))
	}
	return m
}

func TestHeaderFocusWalk(t *testing.T) {
	t.Run("k lands on the header above the cursor row", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		first, _ := m.section.(*PRSection).firstRowIndex("c/d")
		m.cursor = first
		m = press(m, "k")
		if m.cursor != first {
			t.Errorf("cursor = %d, want %d (a header shares its group's first index)", m.cursor, first)
		}
		if r, ok := m.headerRepo(); !ok || r != "c/d" {
			t.Errorf("headerRepo = %q,%v, want c/d,true", r, ok)
		}
	})

	t.Run("j steps back down onto the row", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		first, _ := m.section.(*PRSection).firstRowIndex("c/d")
		m = focusHeader(t, m, "c/d")
		m = press(m, "j")
		if m.cursor != first {
			t.Errorf("cursor = %d, want %d", m.cursor, first)
		}
		if _, ok := m.headerRepo(); ok {
			t.Error("header still focused after j")
		}
	})

	t.Run("k again leaves the group upward", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		m = press(m, "k")
		if m.cursor != 2 {
			t.Errorf("cursor = %d, want 2 (the launch group's last row)", m.cursor)
		}
		if _, ok := m.headerRepo(); ok {
			t.Error("header focus survived leaving the group")
		}
	})

	t.Run("j from a group's last row stops on the next header", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m.cursor = 2 // owner/repo#3, the launch group's last row
		m = press(m, "j")
		if m.cursor != 3 {
			t.Fatalf("cursor = %d, want 3", m.cursor)
		}
		if r, ok := m.headerRepo(); !ok || r != "c/d" {
			t.Fatalf("headerRepo = %q,%v, want c/d,true", r, ok)
		}
		m = press(m, "j")
		if _, ok := m.headerRepo(); ok {
			t.Error("header still focused after the second j")
		}
		if m.cursor != 3 {
			t.Errorf("cursor = %d, want 3", m.cursor)
		}
	})

	t.Run("down and up are exact inverses over the whole board", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		ps := m.section.(*PRSection)
		down := 0
		for m.cursor < ps.Len()-1 || m.hdrRepo != "" {
			if down > 2*ps.Len() {
				t.Fatalf("walking down never reached the last row: cursor %d layout %v", m.cursor, boardLayout(m))
			}
			m = press(m, "j")
			down++
		}
		for range down {
			m = press(m, "k")
		}
		if m.cursor != 0 {
			t.Errorf("cursor = %d after %d k presses, want 0", m.cursor, down)
		}
	})

	t.Run("the launch group's header is selectable", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, launchRepo)
		if m.cursor != 0 {
			t.Errorf("cursor = %d, want 0", m.cursor)
		}
	})

	t.Run("k on the top header keeps its focus", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, launchRepo)
		m = press(m, "k")
		if r, ok := m.headerRepo(); !ok || r != launchRepo {
			t.Errorf("k on the top header dropped focus: %q,%v", r, ok)
		}
		if m.cursor != 0 {
			t.Errorf("cursor = %d, want 0", m.cursor)
		}
	})

	t.Run("ctrl+k and the arrows take the same path", func(t *testing.T) {
		for _, pair := range [][2]string{{"ctrl+k", "ctrl+j"}, {"up", "down"}} {
			m, _, _ := headerFocusModel(t)
			first, _ := m.section.(*PRSection).firstRowIndex("a/b")
			m.cursor = first
			m = press(m, pair[0])
			if r, ok := m.headerRepo(); !ok || r != "a/b" {
				t.Errorf("%s: headerRepo = %q,%v, want a/b,true", pair[0], r, ok)
				continue
			}
			m = press(m, pair[1])
			if _, ok := m.headerRepo(); ok {
				t.Errorf("%s: header still focused", pair[1])
			}
		}
	})
}

func TestHeaderFocusPreviewAndFooter(t *testing.T) {
	t.Run("the preview swaps to the group summary with the header's own keys", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		pane := ansi.Strip(m.previewPane())
		if !strings.Contains(pane, "c/d") || !strings.Contains(pane, "↵ session · e fold") {
			t.Errorf("preview = %q, want the c/d summary and its key hints", pane)
		}
		if got := m.previewTitle(); got != "c/d" {
			t.Errorf("previewTitle = %q, want the repo the summary is of", got)
		}
		if got := m.previewTitle(); strings.Contains(got, "#") {
			t.Errorf("previewTitle names a PR under a header: %q", got)
		}
	})

	t.Run("the actions panel lists only the header's keys", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		label, hints := m.actionHints()
		if !strings.Contains(label, "header") {
			t.Errorf("panel label = %q, want it to name the header", label)
		}
		if len(hints) != 3 {
			t.Fatalf("panel hints = %+v, want the switch, the fold and the repo refresh", hints)
		}
		for _, h := range hints {
			if h.key != "↵" && h.key != "e" && h.key != "r" {
				t.Errorf("panel offers %q on a header", h.key)
			}
		}
		// The panel keeps the height reserved for the full action set, so crossing
		// a header must not move the board above it.
		for _, w := range []int{60, 90, 140} {
			if got, want := strings.Count(m.keysActionsPanel(w), "\n")+1, panelRowsFor(w-2); got != want {
				t.Errorf("header panel at width %d is %d rows, want the reserved %d", w, got, want)
			}
		}
	})

	t.Run("focus earned on another row does not apply", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		m.hdrAt = m.cursor - 1 // same repo, same row, focus earned elsewhere
		if _, ok := m.headerRepo(); ok {
			t.Error("header focus applied at an index that never earned it")
		}
	})

	t.Run("a bare cursor write drops the focus and still moves", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		m.cursor = 2 // a jump that never passes through moveCursor
		if _, ok := m.headerRepo(); ok {
			t.Error("header focus survived a bare cursor write")
		}
		m = press(m, "j") // a stale flag must not swallow the press
		if m.cursor != 3 {
			t.Errorf("cursor = %d, want 3: the stale focus ate the keypress", m.cursor)
		}
	})

	t.Run("the highlight moves from the row to its header", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		first, _ := m.section.(*PRSection).firstRowIndex("c/d")
		m.cursor = first
		m.renderList()
		below := strings.Split(m.vp.GetContent(), "\n")
		m = press(m, "k")
		focused := strings.Split(m.vp.GetContent(), "\n")
		if len(below) != len(focused) {
			t.Fatalf("the board changed height: %d lines, then %d", len(below), len(focused))
		}
		diffs := 0
		for i := range below {
			if below[i] == focused[i] {
				continue
			}
			diffs++
			// The cursor bar a focused row draws in its gutter is text, not style,
			// so it is the one thing allowed to differ.
			if a, b := bare(below[i]), bare(focused[i]); a != b {
				t.Errorf("line %d changed text under header focus: %q -> %q", i, a, b)
			}
		}
		if diffs != 2 {
			t.Errorf("%d lines restyled, want 2: the header and the row under it", diffs)
		}
		if line := ansi.Strip(focused[m.cursorLine]); !strings.Contains(line, "c/d") {
			t.Errorf("cursorLine %d is %q, want the focused c/d header", m.cursorLine, line)
		}
		if line := ansi.Strip(focused[m.cursorLine+1]); !strings.Contains(line, "#9") {
			t.Errorf("the line under the header is %q, want c/d#9", line)
		}
	})

	t.Run("the footer names the header's keys, not the PR's", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		bar := ansi.Strip(m.statusBar())
		if !strings.Contains(bar, "session") || !strings.Contains(bar, "fold") {
			t.Errorf("status bar = %q, want session and fold hints", bar)
		}
		if strings.Contains(bar, "expand") || strings.Contains(bar, "select") {
			t.Errorf("status bar offers PR-only keys on a header: %q", bar)
		}
	})
}

// bare is a rendered board line's text with the focused row's gutter cursor bar
// trimmed, so two renders of the same row compare equal.
func bare(line string) string {
	return strings.TrimLeft(ansi.Strip(line), "▎ ")
}

func TestHeaderFocusFoldsGroup(t *testing.T) {
	t.Run("e on a focused header folds its group onto the stop", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		m = press(m, "e")
		ps := m.section.(*PRSection)
		stop, ok := ps.stopIndex("c/d")
		if !ok {
			t.Fatalf("c/d did not fold: %v", boardLayout(m))
		}
		if m.cursor != stop {
			t.Errorf("cursor = %d, want the stop %d", m.cursor, stop)
		}
		if m.hdrRepo != "" {
			t.Errorf("header focus %q survived folding", m.hdrRepo)
		}
	})

	t.Run("e on the stop unfolds back to the first row", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		m = press(m, "e", "e")
		ps := m.section.(*PRSection)
		first, ok := ps.firstRowIndex("c/d")
		if !ok || m.cursor != first {
			t.Fatalf("cursor = %d, want c/d's first row %d: %v", m.cursor, first, boardLayout(m))
		}
	})

	t.Run("e on a PR row inside the group still folds it", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m.cursor = 4 // c/d#8, not the group's first row
		m = press(m, "e")
		if !slices.Contains(boardLayout(m), "stop:c/d") {
			t.Errorf("c/d did not fold from an inner row: %v", boardLayout(m))
		}
	})

	t.Run("e on the launch header stays a no-op hint", func(t *testing.T) {
		m, _, _ := headerFocusModel(t)
		m = focusHeader(t, m, launchRepo)
		m = press(m, "e")
		if slices.Contains(boardLayout(m), "stop:"+launchRepo) {
			t.Error("the launch group folded")
		}
		if hintText(m) == "" {
			t.Error("e on the launch header left no hint")
		}
	})
}

func TestHeaderBlocksPROnlyKeys(t *testing.T) {
	keys := []string{"m", "u", "M", "L", "y", "Y", "b", "W", "X", "o", "O", "S", "A", "space", "V", "p", "a", "R", "l"}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			m, handoff, _ := headerFocusModel(t)
			m = focusHeader(t, m, "c/d")
			out := pressOnStop(t, m, key) // reports a panic as a failure
			if got := handoffLines(t, handoff); len(got) != 0 {
				t.Errorf("%s wrote a handoff: %v", key, got)
			}
			if len(out.PendingExec()) != 0 {
				t.Errorf("%s queued %v", key, out.PendingExec())
			}
			if out.sel.count() != 0 {
				t.Errorf("%s selected a row under a header", key)
			}
			if out.pending != nil {
				t.Errorf("%s armed a confirm prompt: %+v", key, out.pending)
			}
			if out.showActions || out.expanded || out.previewExpanded {
				t.Errorf("%s opened a surface from a header", key)
			}
			if out.expandedTab != 0 {
				t.Errorf("%s moved the expanded tab from a header (sticky: it outlives the cursor)", key)
			}
			h := hintText(out)
			if h == "" {
				t.Fatalf("%s left no hint", key)
			}
			if !strings.Contains(h, "header") {
				t.Errorf("%s hint = %q, want it to say the row is a header", key, h)
			}
		})
	}
}

// TestHeaderBlocksExpandedTabKeys pins the keys that move the preview's tabs:
// expandedTab outlives the cursor, so a header must not move it even in the
// layout where those keys do something.
func TestHeaderBlocksExpandedTabKeys(t *testing.T) {
	m, _, _ := headerFocusModel(t)
	m.width = 160 // the side-pane layout, where these keys move tabs
	if !m.layout().ShowSide {
		t.Fatal("width 160 does not show the side pane: these keys would be no-ops here")
	}
	m = focusHeader(t, m, "c/d")
	for _, key := range []string{"l", "h", "2"} {
		out := pressOnStop(t, m, key)
		if hintText(out) == "" {
			t.Errorf("%s left no hint", key)
		}
		if out.expandedTab != 0 {
			t.Errorf("%s moved the expanded tab from a header", key)
		}
	}
}

func TestHeaderEnterSwitchesRepoSession(t *testing.T) {
	t.Run("enter on another repo's header hands off wt -C <checkout> switch ^", func(t *testing.T) {
		m, handoff, checkout := headerFocusModel(t)
		m = focusHeader(t, m, "c/d")
		_, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatal("enter on a header did not quit for the handoff")
		}
		want := []string{"wt", "-C", checkout, "switch", "^"}
		if got := handoffLines(t, handoff); len(got) != 1 || !slices.Equal(got[0], want) {
			t.Fatalf("handoff = %v, want [%v]", got, want)
		}
	})

	t.Run("enter on the launch header switches to its default branch", func(t *testing.T) {
		m, handoff, _ := headerFocusModel(t)
		m = focusHeader(t, m, launchRepo)
		_, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatal("enter on the launch header did not quit for the handoff")
		}
		want := []string{"wt", "switch", "^"}
		if got := handoffLines(t, handoff); len(got) != 1 || !slices.Equal(got[0], want) {
			t.Fatalf("handoff = %v, want [%v]", got, want)
		}
	})

	t.Run("with no handoff file the switch lands in PendingExec", func(t *testing.T) {
		m, handoff, checkout := headerFocusModel(t)
		t.Setenv("PRDASH_ACTION_FILE", "")
		m = focusHeader(t, m, "c/d")
		m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatal("enter on a header did not quit")
		}
		want := []string{"wt", "-C", checkout, "switch", "^"}
		if got := m.PendingExec(); len(got) != 1 || !slices.Equal(got[0], want) {
			t.Errorf("PendingExec = %v, want [%v]", got, want)
		}
		if _, err := os.Stat(handoff); !os.IsNotExist(err) {
			t.Errorf("a handoff file was written: %v", err)
		}
	})

	t.Run("a repo with no local checkout shows the notice and quits nothing", func(t *testing.T) {
		m, handoff, _ := headerFocusModel(t)
		m = focusHeader(t, m, "a/b")
		m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if !strings.Contains(m.switchNotice, "/root/a/b") {
			t.Errorf("switchNotice = %q, want the path it tried", m.switchNotice)
		}
		notQuit(t, cmd)
		if got := handoffLines(t, handoff); len(got) != 0 {
			t.Errorf("handoff written: %v", got)
		}
		if len(m.PendingExec()) != 0 {
			t.Errorf("queued %v", m.PendingExec())
		}
	})

	t.Run("path-free with no checkout hands off a repo entry and quits", func(t *testing.T) {
		m, handoff, _ := headerFocusModel(t)
		m.SetPathFree(true)
		m = focusHeader(t, m, "a/b")
		_, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatal("enter on a path-free header did not quit")
		}
		got := remoteEntries(t, handoff)
		if len(got) != 1 || got[0].Repo != "a/b" || got[0].Kind != "repo" || got[0].Target != "^" ||
			got[0].PR != 0 || strings.Join(got[0].Args, " ") != "switch ^" || got[0].Key != "enter" {
			t.Errorf("entries = %+v", got)
		}
	})

	t.Run("path-free without the action file keeps the notice", func(t *testing.T) {
		m, handoff, _ := headerFocusModel(t)
		t.Setenv("PRDASH_ACTION_FILE", "")
		m.SetPathFree(true)
		m = focusHeader(t, m, "a/b")
		m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if !strings.Contains(m.switchNotice, "/root/a/b") {
			t.Errorf("switchNotice = %q, want the path it tried", m.switchNotice)
		}
		notQuit(t, cmd)
		if _, err := os.Stat(handoff); !os.IsNotExist(err) {
			t.Errorf("a handoff file was written: %v", err)
		}
	})

	t.Run("enter on a folded header still unfolds it", func(t *testing.T) {
		m, handoff, _ := headerFocusModel(t)
		m = press(focusHeader(t, m, "c/d"), "e") // fold c/d; the cursor is on its stop
		m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		if slices.Contains(boardLayout(m), "stop:c/d") {
			t.Error("enter on a folded header did not unfold it")
		}
		notQuit(t, cmd)
		if got := handoffLines(t, handoff); len(got) != 0 {
			t.Errorf("enter on a folded header wrote a handoff: %v", got)
		}
	})
}
