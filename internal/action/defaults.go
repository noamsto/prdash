package action

func DefaultPRActions() map[string]Action {
	return map[string]Action{
		// og focus takes the work where it already is (a live worker, an open
		// window on the worktree) and opens the worktree only otherwise. Its ref
		// is SwitchRef, not Branch: the head branch when this clone can resolve
		// it, pr:{N} only when it can't — an unfetched branch, or a fork's head.
		// See gh.SwitchRef.
		"enter": {Key: "enter", Label: "Open worktree",
			Command:  Command{Argv: []string{"og", "focus", "{{.Repo}}", "{{.SwitchRef}}"}},
			ExitsTUI: true, Scope: "single"},
		"m": {Key: "m", Label: "Merge (squash)",
			Command: Command{Native: "merge-squash"},
			Confirm: true, Scope: "per-selected", Refresh: true,
			Progress: "Merging", Past: "Merged", Fail: "Merge failed"},
		// Not Confirm: the prompt must name every layer, known only once the
		// stack is loaded, so the stack-merge flow prompts itself.
		"S": {Key: "S", Label: "Merge stack (squash)",
			Command: Command{Native: "merge-stack"}, Scope: "single", Refresh: true,
			Progress: "Merging stack", Past: "Stack merged", Fail: "Stack merge failed"},
		"A": AutoMergeAction(false),
		"r": {Key: "r", Label: "Rerun checks",
			Command: Command{Builtin: "rerun-failed"}, Scope: "single", Refresh: true,
			Progress: "Rerunning checks", Past: "Checks re-running", Fail: "Rerun failed"},
		"y": {Key: "y", Label: "Copy PR #",
			Command: Command{Builtin: "copy-number"}, Scope: "single"},
		"Y": {Key: "Y", Label: "Copy URL",
			Command: Command{Builtin: "copy-url"}, Scope: "single"},
		"b": {Key: "b", Label: "Copy branch",
			Command: Command{Builtin: "copy-branch"}, Scope: "single"},
		"o": {Key: "o", Label: "Open in browser",
			Command: Command{Native: "open-web"}, Scope: "per-selected"},
		// O, not a chord: vim already reads o/O as a paired "open, other
		// target". The Linear arm delegates to the linear CLI, which knows the
		// workspace urlKey — a branch name yields only the team key.
		"O": {Key: "O", Label: "Open linked issue",
			Command: Command{Native: "open-issue"}, Scope: "per-selected"},
		"W": {Key: "W", Label: "Bulk worktrees",
			Command:  Command{Argv: []string{"wt", "switch", "{{.SwitchRef}}"}},
			ExitsTUI: true, Scope: "per-selected"},
		"u": {Key: "u", Label: "Update branch",
			Command: Command{Native: "update-branch"}, Scope: "per-selected", Refresh: true,
			Progress: "Updating branch", Past: "Branch updated — checks re-running", Fail: "Update failed"},
		"d": {Key: "d", Label: "Dependabot rebase",
			Command: Command{Native: "dependabot-rebase"}, Scope: "per-selected", Refresh: true,
			Progress: "Asking Dependabot to rebase", Past: "Dependabot rebase requested", Fail: "Dependabot rebase failed"},
		"x": {Key: "x", Label: "Dependabot recreate",
			Command: Command{Native: "dependabot-recreate"}, Scope: "per-selected", Refresh: true,
			Progress: "Asking Dependabot to recreate", Past: "Dependabot recreate requested", Fail: "Dependabot recreate failed"},
		"M": ReadyAction(true),
		"L": {Key: "L", Label: "Approve",
			Command: Command{Native: "approve"}, Scope: "per-selected", Refresh: true,
			Confirm: true, ConfirmOthers: true,
			Progress: "Approving", Past: "Approved", Fail: "Approve failed"},
		// Local-only: it deletes a merged PR's leftover branch and worktree, so it
		// needs no Refresh — nothing on GitHub changed.
		"X": {Key: "X", Label: "Clean up branch",
			Command: Command{Builtin: "cleanup-branch"}, Scope: "single", Confirm: true,
			Progress: "Cleaning up", Past: "Branch cleaned up", Fail: "Cleanup failed"},
	}
}

func AutoMergeAction(enabled bool) Action {
	if enabled {
		return Action{Key: "A", Label: "Disable auto-merge",
			Command: Command{Native: "disable-auto-merge"},
			Scope:   "per-selected", ConfirmOthers: true, Refresh: true,
			Progress: "Disabling auto-merge", Past: "Auto-merge off", Fail: "Auto-merge failed"}
	}
	return Action{Key: "A", Label: "Auto-merge (squash)",
		Command: Command{Native: "auto-merge-squash"},
		Scope:   "per-selected", ConfirmOthers: true, Refresh: true,
		Progress: "Enabling auto-merge", Past: "Auto-merge on", Fail: "Auto-merge failed"}
}

func ReadyAction(draft bool) Action {
	if !draft {
		return Action{Key: "M", Label: "Convert to draft",
			Command: Command{Native: "convert-to-draft"}, Scope: "per-selected", Refresh: true,
			ConfirmOthers: true,
			Progress:      "Converting to draft", Past: "Converted to draft", Fail: "Convert to draft failed"}
	}
	return Action{Key: "M", Label: "Mark ready",
		Command: Command{Native: "mark-ready"}, Scope: "per-selected", Refresh: true,
		ConfirmOthers: true,
		Progress:      "Marking ready", Past: "Marked ready", Fail: "Mark-ready failed"}
}

func DefaultIssueActions() map[string]Action {
	return map[string]Action{
		"enter": {Key: "enter", Label: "Open worktree",
			Command:  Command{Argv: []string{"wt", "switch", "-c", "{{.Branch}}"}},
			ExitsTUI: true, Scope: "single"},
		"W": {Key: "W", Label: "Bulk worktrees",
			Command:  Command{Argv: []string{"wt", "switch", "-c", "{{.Branch}}"}},
			ExitsTUI: true, Scope: "per-selected"},
		"o": {Key: "o", Label: "Open in browser",
			Command: Command{Native: "open-web"}, Scope: "per-selected"},
		"y": {Key: "y", Label: "Copy issue #",
			Command: Command{Builtin: "copy-number"}, Scope: "single"},
		"Y": {Key: "Y", Label: "Copy URL",
			Command: Command{Builtin: "copy-url"}, Scope: "single"},
		"b": {Key: "b", Label: "Copy branch",
			Command: Command{Builtin: "copy-branch"}, Scope: "single"},
	}
}

func DefaultRunActions() map[string]Action {
	return map[string]Action{
		"enter": {Key: "enter", Label: "View logs",
			Command: Command{Builtin: "run-logs"}, Scope: "single"},
		"r": {Key: "r", Label: "Rerun failed jobs",
			Command: Command{Builtin: "rerun-run"}, Scope: "single", Refresh: true,
			Progress: "Rerunning failed jobs", Past: "Rerun queued", Fail: "Rerun failed"},
		"o": {Key: "o", Label: "Open in browser",
			Command: Command{Native: "open-web"}, Scope: "single"},
		"Y": {Key: "Y", Label: "Copy URL",
			Command: Command{Builtin: "copy-url"}, Scope: "single"},
		"b": {Key: "b", Label: "Copy branch",
			Command: Command{Builtin: "copy-branch"}, Scope: "single"},
	}
}
