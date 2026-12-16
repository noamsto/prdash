package action

import "testing"

func TestDefaultsHaveEnterAndExits(t *testing.T) {
	d := DefaultPRActions()
	enter, ok := d["enter"]
	if !ok || !enter.ExitsTUI {
		t.Fatal("enter must exist and exit the TUI")
	}
	if m := d["m"]; m.ExitsTUI || !m.Confirm {
		t.Fatal("merge must be inline + confirm")
	}
	if d["r"].Command.Builtin != "rerun-failed" {
		t.Fatal("r must be the rerun-failed builtin")
	}
}

func TestDefaultsHaveStackMerge(t *testing.T) {
	s := DefaultPRActions()["S"]
	if s.Command.Native != "merge-stack" || s.Scope != "single" || s.ExitsTUI {
		t.Fatalf("S must be the single-scope inline merge-stack native: %+v", s)
	}
	if s.Confirm {
		t.Fatal("S prompts itself once the stack is loaded; the generic Confirm must stay off")
	}
}

func TestDefaultsHaveBulkW(t *testing.T) {
	if w := DefaultPRActions()["W"]; w.Scope != "per-selected" || !w.ExitsTUI {
		t.Fatalf("PR W must be per-selected + exits-tui: %+v", w)
	}
	if w := DefaultIssueActions()["W"]; w.Scope != "per-selected" {
		t.Fatalf("issue W must be per-selected: %+v", w)
	}
}

func TestCopyActionsRebound(t *testing.T) {
	a := DefaultPRActions()
	if a["y"].Command.Builtin != "copy-url" {
		t.Fatalf(`y builtin = %q, want "copy-url"`, a["y"].Command.Builtin)
	}
	if a["Y"].Command.Builtin != "copy-number" {
		t.Fatalf(`Y builtin = %q, want "copy-number"`, a["Y"].Command.Builtin)
	}
	if a["b"].Command.Builtin != "copy-branch" {
		t.Fatalf(`b builtin = %q, want "copy-branch"`, a["b"].Command.Builtin)
	}
}

func TestMutatingActionsMarkedRefresh(t *testing.T) {
	a := DefaultPRActions()
	for _, k := range []string{"m", "S", "u", "M", "r"} {
		if !a[k].Refresh {
			t.Errorf("action %q should be Refresh:true", k)
		}
	}
	for _, k := range []string{"y", "Y", "b", "o", "enter"} {
		if a[k].Refresh {
			t.Errorf("non-mutating action %q should not be Refresh", k)
		}
	}
}

func TestIssueActionsHaveCopy(t *testing.T) {
	a := DefaultIssueActions()
	for _, k := range []string{"y", "Y", "b"} {
		if _, ok := a[k]; !ok {
			t.Errorf("issue actions missing copy key %q", k)
		}
	}
	if got := a["y"].Command.Builtin; got != "copy-url" {
		t.Fatalf("DefaultIssueActions[y] = %q, want copy-url", got)
	}
	if got := a["Y"].Command.Builtin; got != "copy-number" {
		t.Fatalf("DefaultIssueActions[Y] = %q, want copy-number", got)
	}
}

func TestDefaultsHaveUpdateAndReady(t *testing.T) {
	d := DefaultPRActions()
	u := d["u"]
	if u.Command.Native != "update-branch" {
		t.Fatalf("u must route to the update-branch native mutation: %+v", u.Command)
	}
	if u.ExitsTUI {
		t.Fatal("update-branch is inline, not exits-tui")
	}
	ready := d["M"]
	if ready.Label != "Mark ready" || ready.Command.Native != "mark-ready" {
		t.Fatalf("ready action wrong: %+v", ready)
	}
}

func TestAutoMergeActionRefreshes(t *testing.T) {
	a := DefaultPRActions()["A"]
	if !a.Refresh {
		t.Fatal(`default "A" (auto-merge) must Refresh so the board reconciles after arming`)
	}
}

func TestApproveActionStillRefreshes(t *testing.T) {
	a := DefaultPRActions()["L"]
	if !a.Refresh {
		t.Fatal(`default "L" (approve) must keep Refresh`)
	}
}

func TestDefaultRunActionsKeySet(t *testing.T) {
	want := []string{"enter", "r", "o", "y", "b"}
	got := DefaultRunActions()
	if len(got) != len(want) {
		t.Fatalf("run actions = %d keys, want %d: %v", len(got), len(want), got)
	}
	for _, k := range want {
		a, ok := got[k]
		if !ok {
			t.Errorf("run actions missing key %q", k)
			continue
		}
		if a.Key != k {
			t.Errorf("run action %q has Key %q", k, a.Key)
		}
		if a.Scope != "single" {
			t.Errorf("run action %q scope = %q, want single", k, a.Scope)
		}
	}
	if b := got["y"].Command.Builtin; b != "copy-url" {
		t.Fatalf("DefaultRunActions[y] builtin = %q, want copy-url", b)
	}
}

func TestDefaultsConfirmOthers(t *testing.T) {
	d := DefaultPRActions()
	if !d["A"].ConfirmOthers {
		t.Error("auto-merge (A) must confirm on others' PRs")
	}
	if !d["M"].ConfirmOthers {
		t.Error("mark ready (M) must confirm on others' PRs")
	}
	for _, k := range []string{"m", "S", "u", "r", "o", "enter", "W"} {
		if d[k].ConfirmOthers {
			t.Errorf("action %q should not set ConfirmOthers", k)
		}
	}
}
