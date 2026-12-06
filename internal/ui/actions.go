package ui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/noamsto/prdash/internal/action"
	"github.com/noamsto/prdash/internal/gh"
)

// cursorVars returns the template vars for the row under the cursor, or
// false if the cursor is out of range.
func (m *Model) cursorVars() (action.Vars, bool) {
	i := m.cursor
	if i < 0 || i >= m.section.Len() {
		return action.Vars{}, false
	}
	return m.varsAt(i), true
}

// varsAt is the section's VarsAt with the launch repo filled in for rows that
// carry none (issue and run rows); a PR row keeps its own repo.
func (m *Model) varsAt(i int) action.Vars {
	v := m.section.VarsAt(i)
	if v.Repo == "" {
		v.Repo = m.repo
	}
	return v
}

// withSwitchRef resolves what `wt switch` can open for the PR row at i. It
// shells out to git, so it stays off cursorVars — the render paths call that
// every frame.
func (m *Model) withSwitchRef(v action.Vars, i int, dir string) action.Vars {
	if ps, ok := m.section.(*PRSection); ok && i >= 0 && i < ps.Len() {
		v.SwitchRef = gh.SwitchRef(dir, ps.prAt(i))
	}
	return v
}

var checkoutForFn = gh.CheckoutFor

// switchOnlyNotice explains why a non-switch action cannot run on a row from
// another repo; tail is appended verbatim.
func (m Model) switchOnlyNotice(key, repo, tail string) string {
	if m.launchRemote {
		return fmt.Sprintf("%s needs prdash started in %s's checkout%s", key, m.repo, tail)
	}
	if m.noRepo() {
		return fmt.Sprintf("%s needs a launch repo: start prdash inside the repo's checkout%s", key, tail)
	}
	return fmt.Sprintf("%s runs only on %s rows%s", key, m.repo, tail)
}

// checkoutDir is the local checkout git and wt run in for a row of repo: the
// launch directory for the launch repo, the sibling checkout under reposRoot
// for any other.
func (m Model) checkoutDir(repo string) (string, error) {
	if repo == "" || (strings.EqualFold(repo, m.repo) && !m.launchRemote) {
		return m.dir, nil
	}
	return checkoutForFn(m.reposRoot, repo)
}

// otherRepoSwitchArgv points a `wt switch` argv at the other repo's checkout.
func otherRepoSwitchArgv(argv []string, dir string) []string {
	return append([]string{"wt", "-C", dir}, argv[1:]...)
}

// defaultBranchShortcut is the target a repo header's path-free entry carries:
// worktrunk's shortcut for the repo's default-branch worktree.
const defaultBranchShortcut = "^"

// isFocusArgv reports whether argv is an `og focus` request. og resolves the
// repo from the host's project snapshot, so the argv needs no -C and no pre-flight.
func isFocusArgv(argv []string) bool {
	return len(argv) >= 2 && argv[0] == "og" && argv[1] == "focus"
}

// switchRepoSession sends the shell to repo's own session through `og focus`,
// the same exits-TUI handoff `enter` uses on a PR row. With no local checkout on
// a path-free mirror it hands off the same request for the controlling host to
// run. It has no pre-flight: og focus takes a live worker's window without
// touching the worktree, and when it does switch, worktrunk's refusal surfaces
// in the shell after the board closes.
func (m *Model) switchRepoSession(repo string) tea.Cmd {
	if _, err := m.checkoutDir(repo); err != nil {
		if !m.pathFreeHandoff(err) {
			m.switchNotice = err.Error()
			return nil
		}
		m.writeRemote([]action.HandoffEntry{{Repo: repo, Kind: "repo", Target: defaultBranchShortcut, Args: []string{"focus", repo}, Key: "enter"}})
		return tea.Quit
	}
	m.queueExit("enter", []string{"og", "focus", repo})
	return tea.Quit
}

// clipboardText is the payload a copy action writes for one PR.
func clipboardText(builtin string, v action.Vars) string {
	switch builtin {
	case "copy-url":
		return v.URL
	case "copy-branch":
		return v.Branch
	case "copy-number":
		return fmt.Sprintf("#%d", v.Number)
	default:
		return ""
	}
}

// copiedLabel is the status shown after a copy action: past-tense, pluralized
// by how many rows were grabbed. kind ("pr"/"issue") disambiguates copy-number
// so the label reads "PR number" or "issue number".
func copiedLabel(builtin string, n int, kind string) string {
	noun, plural := "URL", "URLs"
	switch builtin {
	case "copy-branch":
		noun, plural = "branch", "branches"
	case "copy-number":
		if kind == "issue" {
			noun, plural = "issue number", "issue numbers"
		} else {
			noun, plural = "PR number", "PR numbers"
		}
	}
	if n > 1 {
		return fmt.Sprintf("Copied %d %s", n, plural)
	}
	return "Copied " + noun
}

// selectedOrCursor returns the selected row indices (sorted), or the cursor row
// when nothing is selected. A fold stop is never a target.
func (m *Model) selectedOrCursor() []int {
	idx := m.sel.indices()
	if len(idx) == 0 {
		idx = []int{m.cursor}
	}
	if ps, ok := m.section.(*PRSection); ok {
		idx = slices.DeleteFunc(idx, ps.isFoldStop)
	}
	slices.Sort(idx)
	return idx
}

// targetRefs returns the PRs/issues of selectedOrCursor's rows, sorted, so
// confirmAnswer can tell whether the target set changed while a confirm prompt
// was open.
func (m *Model) targetRefs() []gh.PRRef {
	l := m.section.Len()
	var refs []gh.PRRef
	for _, i := range m.selectedOrCursor() {
		if i < 0 || i >= l {
			continue
		}
		r, ok := m.refAt(i)
		if !ok {
			return nil
		}
		refs = append(refs, r)
	}
	slices.SortFunc(refs, compareRefs)
	return refs
}

// copyPayload joins the clipboard text for every selected row (or the cursor),
// so the copy actions grab the whole selection at once.
func (m *Model) copyPayload(builtin string) string {
	var lines []string
	for _, i := range m.selectedOrCursor() {
		if i < 0 || i >= m.section.Len() {
			continue
		}
		if s := clipboardText(builtin, m.varsAt(i)); s != "" {
			lines = append(lines, s)
		}
	}
	return strings.Join(lines, "\n")
}

// PendingExec is the list of exits-TUI commands queued to run after the program
// quits, populated only when no orchestrator handoff file is set.
func (m Model) PendingExec() [][]string { return m.pendingExec }

// queueExit routes an exits-TUI command: to the orchestrator's handoff file when
// one is set, otherwise onto pendingExec for main to exec after the TUI closes.
func (m *Model) queueExit(key string, argv []string) {
	if path := os.Getenv("PRDASH_ACTION_FILE"); path != "" {
		_ = action.AppendHandoff(path, key, argv)
		return
	}
	m.pendingExec = append(m.pendingExec, argv)
}

// writeRemote appends path-free entries to the handoff file.
func (m *Model) writeRemote(entries []action.HandoffEntry) {
	path := os.Getenv("PRDASH_ACTION_FILE")
	for _, e := range entries {
		_ = action.AppendHandoffRemote(path, e)
	}
}

// pathFreeHandoff reports whether a missing checkout is handed off path-free
// rather than shown as a notice.
func (m *Model) pathFreeHandoff(cerr error) bool {
	var ce *gh.CheckoutError
	return m.pathFree && errors.As(cerr, &ce) && os.Getenv("PRDASH_ACTION_FILE") != ""
}

// remoteEntry builds the path-free handoff for a worktree switch on row i when
// its repo has no local checkout; ok is false when the row must fall back to
// the checkout error notice.
func (m *Model) remoteEntry(a action.Action, v action.Vars, i int, cerr error) (e action.HandoffEntry, ok bool) {
	if !m.pathFreeHandoff(cerr) {
		return e, false
	}
	e = action.HandoffEntry{Repo: v.Repo, Kind: "issue", Target: v.Branch, Key: a.Key}
	if ps, isPR := m.section.(*PRSection); isPR && i >= 0 && i < ps.Len() {
		p := ps.prAt(i)
		e.Kind, e.PR, e.Target = "pr", p.Number, p.HeadRefName
		if p.IsCrossRepository || !safeHeadRef(p.HeadRefName) {
			e.Target = fmt.Sprintf("pr:%d", p.Number)
		}
		v.SwitchRef = e.Target
	}
	argv, err := a.ExpandArgv(v)
	if err != nil {
		return e, false
	}
	if !isFocusArgv(argv) {
		if !isWorktreeSwitch(argv) {
			return e, false
		}
		if argv[1] == "-C" {
			argv = argv[2:]
		}
	}
	e.Args = argv[1:]
	e.Target = argv[len(argv)-1]
	return e, true
}

var headRefRe = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)

func safeHeadRef(ref string) bool {
	return !strings.HasPrefix(ref, "-") && headRefRe.MatchString(ref)
}

func isWorktreeSwitch(argv []string) bool {
	if len(argv) >= 4 && argv[0] == "wt" && argv[1] == "-C" {
		return argv[3] == "switch"
	}
	return len(argv) >= 2 && argv[0] == "wt" && argv[1] == "switch"
}

var preflightSwitchFn = gh.PreflightSwitch

// switchItem is one exits-TUI worktree switch pending pre-flight inspection.
type switchItem struct {
	argv   []string
	branch string
	dir    string
}

// switchPreflightCmd runs the (potentially slow) wt-list + git inspection for
// each item in order off the Update goroutine, stopping at the first
// collision. This is what keeps `enter`/`W` from freezing the TUI.
func switchPreflightCmd(key string, items []switchItem, exitsTUI bool, remote []action.HandoffEntry) tea.Cmd {
	return func() tea.Msg {
		for i, it := range items {
			r, err := preflightSwitchFn(it.dir, it.branch)
			if err != nil {
				return switchPreflightMsg{notice: "Pre-flight could not inspect worktrunk or Git state:\n" + err.Error()}
			}
			if r.Path == "" {
				continue
			}
			notice := switchNoticeBody(r, it.branch)
			if len(items) > 1 {
				notice = fmt.Sprintf("No switches were queued.\nRow %d of %d blocked:\n\n%s", i+1, len(items), notice)
			}
			return switchPreflightMsg{notice: notice}
		}
		queue := make([][]string, len(items))
		for i, it := range items {
			queue[i] = it.argv
		}
		return switchPreflightMsg{key: key, queue: queue, exitsTUI: exitsTUI, remote: remote}
	}
}

// switchNoticeBody renders one collision as the screen-holding notice body.
// When the real occupant IS the branch being switched to, the collision is a
// stuck merge (MERGE_HEAD doesn't detach HEAD) rather than another branch —
// word it that way instead of "occupied by branch: <the same branch>".
func switchNoticeBody(r gh.SwitchPreflight, branch string) string {
	lead := fmt.Sprintf("occupied by branch: %s", r.Occupant)
	if r.Occupant == branch {
		lead = fmt.Sprintf("already on %s, but it has unresolved work", branch)
	}
	body := fmt.Sprintf("path: %s\n%s\n\nworktrunk remedy: %s", r.Path, lead, r.Remedy)
	if len(r.Warnings) > 0 {
		body += "\n\nSafety warnings:\n• " + strings.Join(r.Warnings, "\n• ")
	}
	return body
}

// runAction executes a single-scope action against the cursor row. exits-tui
// actions hand off (or queue) the command and quit; inline actions run via the runner.
func (m *Model) runAction(a action.Action) tea.Cmd {
	if repo, hdr := m.headerRepo(); hdr {
		return m.hint(m.headerHint(repo))
	}
	if m.cascade != nil && !a.ExitsTUI {
		// A live cascade owns the mutation sequence; interleaving a second one
		// would break the sequencing guarantee the whole feature exists for.
		return nil
	}
	if a.Command.Native == "merge-stack" {
		return m.startStackMerge(a)
	}
	a = m.resolvePRAction(a)
	v, ok := m.cursorVars()
	if !ok {
		return nil
	}

	if a.ExitsTUI {
		dir, err := m.checkoutDir(v.Repo)
		if err != nil {
			if e, ok := m.remoteEntry(a, v, m.cursor, err); ok {
				m.writeRemote([]action.HandoffEntry{e})
				return tea.Quit
			}
			m.switchNotice = err.Error()
			return nil
		}
		argv, err := a.ExpandArgv(m.withSwitchRef(v, m.cursor, dir))
		if err != nil {
			m.err = err
			return nil
		}
		if isFocusArgv(argv) {
			m.queueExit(a.Key, argv)
			return tea.Quit
		}
		if dir != m.dir {
			if !isWorktreeSwitch(argv) {
				m.switchNotice = m.switchOnlyNotice(a.Key, v.Repo, "")
				return nil
			}
			argv = otherRepoSwitchArgv(argv, dir)
		}
		if !isWorktreeSwitch(argv) {
			m.queueExit(a.Key, argv)
			return tea.Quit
		}
		// Test doubles and callers constructing a model before selecting a repo do
		// not have a working directory yet; preserve the existing handoff behavior.
		if _, err := os.Stat(dir); err != nil {
			m.queueExit(a.Key, argv)
			return tea.Quit
		}
		if m.switchChecking {
			return nil // a preflight is already in flight; ignore the repeat keypress
		}
		m.switchChecking = true
		return tea.Batch(switchPreflightCmd(a.Key, []switchItem{{argv: argv, branch: v.Branch, dir: dir}}, true, nil), m.startSpinner())
	}

	switch a.Command.Builtin {
	case "copy-url", "copy-branch", "copy-number":
		text := m.copyPayload(a.Command.Builtin)
		ok := copiedLabel(a.Command.Builtin, len(m.selectedOrCursor()), m.section.Kind())
		if m.sel.count() > 0 {
			m.clearSelection() // a batch copy consumes the selection
		}
		// Prefer a native clipboard tool: tmux 3.6 drops OSC 52 sent from a popup
		// (prdash's prefix+p launch), so tea.SetClipboard silently fails there.
		// Fixed in tmux 3.7 (issue 4797) — revert to OSC 52 only once upgraded, as
		// it's the sole path that reaches the *local* clipboard over SSH. See #20.
		if argv := clipboardArgv(); argv != nil {
			m.actionStatus = &actionStat{run: "Copying", ok: ok, fail: "Copy failed"}
			stat := m.actionStatus
			return tea.Batch(func() tea.Msg {
				return actionDoneMsg{stat: stat, err: writeClipboard(argv, text)}
			}, m.startSpinner())
		}
		m.actionStatus = &actionStat{ok: ok, fail: "Copy failed", settled: true} // OSC 52 is fire-and-forget
		return tea.Batch(tea.SetClipboard(text), clearStatusCmd(m.actionStatus))
	case "cleanup-branch":
		ps, ok := m.section.(*PRSection)
		if !ok || m.section.Len() == 0 {
			return nil // issue board, or an empty one: no PR branch to clean up
		}
		p, cwd := ps.prAt(m.cursor), m.dir
		gitDir, err := m.checkoutDir(p.Repo)
		if err != nil {
			m.switchNotice = err.Error()
			return nil
		}
		m.actionStatus = statFor(a)
		m.actionStatus.refs = []gh.PRRef{p.Ref()}
		stat := m.actionStatus
		return tea.Batch(func() tea.Msg {
			return cleanupDone(gitDir, cwd, p, stat)
		}, m.startSpinner())
	case "rerun-run":
		return m.rerunRunCmd(a)
	case "run-logs":
		return m.openRunJobLog()
	case "rerun-failed":
		if ps, ok := m.section.(*PRSection); ok {
			if err := m.mutable(ps.prAt(m.cursor)); err != nil {
				m.actionStatus = &actionStat{fail: err.Error(), err: err, settled: true}
				return clearStatusCmd(m.actionStatus)
			}
		}
		branch, native, repo := v.HeadRefName, m.actionsSource, v.Repo
		ref := gh.PRRef{Repo: v.Repo, Number: v.Number}
		m.actionStatus = statFor(a)
		m.actionStatus.refresh = a.Refresh
		m.actionStatus.refs = []gh.PRRef{ref}
		if a.Refresh {
			m.invalidateLaunchCache(ref)
		}
		stat := m.actionStatus
		return tea.Batch(func() tea.Msg {
			return actionDoneMsg{stat: stat, err: action.RerunFailed(native, repo, branch)}
		}, m.startSpinner())
	default: // native mutation/open (merge, ready, update-branch, open-web)
		if cmd, ok := m.singleNativeCmd(a, v); ok {
			return cmd
		}
		return nil
	}
}

// singleNativeCmd runs a Scope:"single" native mutation/open. On the PR board
// the packaged merge/ready/update-branch/open-web bindings are
// Scope:"per-selected", so runBulkNative below fires there; the Runs board binds
// `o` to open-web with Scope:"single", and a user-configured single-row action
// with the same Command.Native marker also routes here. ok is false when
// a.Command.Native names something this dispatcher doesn't recognize or, for
// any native other than open-web, when the section isn't the PR board.
func (m *Model) singleNativeCmd(a action.Action, v action.Vars) (tea.Cmd, bool) {
	if a.Command.Native == "open-web" {
		url := v.URL
		m.actionStatus = statFor(a)
		m.actionStatus.refresh = a.Refresh
		stat := m.actionStatus
		return tea.Batch(func() tea.Msg {
			return actionDoneMsg{stat: stat, err: openURL(url)}
		}, m.startSpinner()), true
	}
	ps, ok := m.section.(*PRSection)
	if !ok {
		return nil, false // native PR mutations don't apply to the issue board
	}
	p := ps.prAt(m.cursor)
	fn, ok := m.nativeMutationFn(a.Command.Native, p)
	if !ok {
		return nil, false
	}
	m.actionStatus = statFor(a)
	m.actionStatus.refresh = a.Refresh
	m.actionStatus.refs = []gh.PRRef{p.Ref()}
	merge := a.Command.Native == "merge-squash"
	if merge {
		m.freezeMergeOrder(p.Ref())
	}
	if a.Refresh {
		m.invalidateLaunchCache(p.Ref())
	}
	stat := m.actionStatus
	return tea.Batch(func() tea.Msg {
		if err := fn(); err != nil {
			return actionDoneMsg{stat: stat, err: err}
		}
		if merge {
			return actionDoneMsg{stat: stat, merged: []gh.PR{p}}
		}
		return actionDoneMsg{stat: stat}
	}, m.startSpinner()), true
}

// nativeMutationFn resolves the client-side pre-checks the research contracts
// specify (merge/auto-merge: PR state + best-known mergeable, via mergeState;
// mark-ready: IsDraft; approve: PR state + self-approval) against live Model
// state on the calling goroutine, and returns a closure that performs the
// actual network call. The closure only closes over plain values
// (mutationSource, p.ID, a precomputed error) — never m itself — so it's safe
// to run later from runBulkNative's async batch. ok is false for any native
// marker this dispatcher doesn't recognize.
//
// p.ID is guarded here, once, for every marker that needs it: a stale cache
// entry written by the old gh-CLI prdash (no node id) can outlive the
// launch-fresh TTL and reach this dispatcher with p.ID == "", which would
// otherwise surface as a confusing raw GraphQL error from the mutation itself.
func (m *Model) nativeMutationFn(native string, p gh.PR) (fn func() error, ok bool) {
	if p.ID == "" {
		switch native {
		case "merge-squash", "auto-merge-squash", "disable-auto-merge", "mark-ready", "convert-to-draft", "update-branch", "approve", "dependabot-rebase", "dependabot-recreate":
			err := fmt.Errorf("PR #%d node id unavailable (stale cache) — refresh and retry", p.Number)
			return func() error { return err }, true
		}
	}
	switch native {
	case "merge-squash", "auto-merge-squash", "disable-auto-merge", "mark-ready", "convert-to-draft", "update-branch", "approve", "dependabot-rebase", "dependabot-recreate":
		if err := m.mutable(p); err != nil {
			return func() error { return err }, true
		}
	}
	src := m.mutationSource
	switch native {
	case "merge-squash":
		if p.State != "OPEN" {
			err := fmt.Errorf("PR #%d is not open", p.Number)
			return func() error { return err }, true
		}
		d, hasDetail := m.detail[p.Ref()]
		mergeable, mss := mergeState(p, d, hasDetail)
		detailSrc, ref := m.detailSource, p.Ref()
		return func() error {
			if mergeUnresolved(mergeable) && detailSrc != nil {
				if details, _, err := detailSrc.FetchDetails([]gh.PRRef{ref}); err == nil {
					if fresh, ok := details[ref]; ok {
						mergeable, mss = fresh.Mergeable, fresh.MergeStateStatus
					}
				}
			}
			if mergeConflicted(mergeable, mss) {
				return fmt.Errorf("PR #%d has conflicts", p.Number)
			}
			if mergeUnresolved(mergeable) {
				return fmt.Errorf("PR #%d merge state is still pending — try again shortly", p.Number)
			}
			return src.MergePR(p.ID)
		}, true
	case "auto-merge-squash":
		if err := m.mergePreCheck(p); err != nil {
			return func() error { return err }, true
		}
		if p.AutoMergeEnabled() {
			return func() error { return nil }, true
		}
		return func() error { return src.EnableAutoMerge(p.ID) }, true
	case "disable-auto-merge":
		if err := m.mergePreCheck(p); err != nil {
			return func() error { return err }, true
		}
		if !p.AutoMergeEnabled() {
			return func() error { return nil }, true
		}
		return func() error { return src.DisableAutoMerge(p.ID) }, true
	case "mark-ready":
		if p.State != "OPEN" {
			err := fmt.Errorf("PR #%d is not open", p.Number)
			return func() error { return err }, true
		}
		if !p.IsDraft {
			return func() error { return nil }, true // already ready: gh's own CLI treats this as a benign no-op
		}
		return func() error { return src.MarkReady(p.ID) }, true
	case "convert-to-draft":
		if p.State != "OPEN" {
			err := fmt.Errorf("PR #%d is not open", p.Number)
			return func() error { return err }, true
		}
		if p.IsDraft {
			return func() error { return nil }, true
		}
		return func() error { return src.ConvertToDraft(p.ID) }, true
	case "update-branch":
		return func() error { return src.UpdateBranch(p.ID) }, true
	case "dependabot-rebase", "dependabot-recreate":
		if p.State != "OPEN" {
			err := fmt.Errorf("PR #%d is not open", p.Number)
			return func() error { return err }, true
		}
		if !gh.IsDependabot(p.Author.Login) {
			err := fmt.Errorf("PR #%d is not a Dependabot PR", p.Number)
			return func() error { return err }, true
		}
		body := "@dependabot rebase"
		if native == "dependabot-recreate" {
			body = "@dependabot recreate"
		}
		return func() error { return src.AddComment(p.ID, body) }, true
	case "approve":
		if p.State != "OPEN" {
			err := fmt.Errorf("PR #%d is not open", p.Number)
			return func() error { return err }, true
		}
		// GitHub rejects self-approval with an opaque 422; caught here so the
		// rest of a bulk selection still goes through instead of the whole
		// batch failing on GitHub's free-text error.
		if m.viewerLogin != "" && p.Author.Login == m.viewerLogin {
			err := fmt.Errorf("can't approve your own PR #%d", p.Number)
			return func() error { return err }, true
		}
		return func() error { return src.ApprovePR(p.ID) }, true
	}
	return nil, false
}

// mergeConflicted reports whether mergeable/mergeStateStatus indicate a real,
// resolved conflict with the base branch.
func mergeConflicted(mergeable, mergeStateStatus string) bool {
	return mergeable == "CONFLICTING" || mergeStateStatus == "DIRTY"
}

// mergeUnresolved reports whether mergeable is not yet a real answer — GitHub
// computes mergeability lazily and returns UNKNOWN (or omits it) while it
// works in the background.
func mergeUnresolved(mergeable string) bool {
	return !mergeStateResolved(mergeable)
}

// mergePreCheck mirrors gh CLI's client-side guard for merge/auto-merge —
// state and conflicts — using data prdash already has, instead of depending on
// GitHub's free-text GraphQL error (research/merge.md §4). mergeable falls
// back to the list-sourced value via mergeState when no cached detail (or an
// unresolved one) is available; unlike nativeMutationFn's merge-squash path,
// it never blocks on an unresolved state, only a confirmed conflict.
func (m *Model) mergePreCheck(p gh.PR) error {
	if p.State != "OPEN" {
		return fmt.Errorf("PR #%d is not open", p.Number)
	}
	d, hasDetail := m.detail[p.Ref()]
	mergeable, mss := mergeState(p, d, hasDetail)
	if mergeConflicted(mergeable, mss) {
		return fmt.Errorf("PR #%d has conflicts", p.Number)
	}
	return nil
}

// actionStat is an inline action's transient progress, surfaced by the header
// as a state-appropriate badge (gerund while running, past tense on success).
type actionStat struct {
	run     string // gerund shown while in flight
	ok      string // past tense shown on success
	fail    string // shown on failure
	settled bool
	err     error
	refresh bool       // true when the action mutated the PR(s) → refetch on success
	rerunCI bool       // true when the action re-triggers CI → paint checks in-progress until GitHub catches up
	refs    []gh.PRRef // PRs the action touched, for detail-freshness invalidation
	native  string     // a.Command.Native — drives optimistic row patches on success
	partial []gh.PRRef // PRs that succeeded even though the run as a whole failed
}

// statFor builds the running status for an action, falling back to its imperative
// label for any per-state wording the action leaves unset.
func statFor(a action.Action) *actionStat {
	run, ok, fail := a.Progress, a.Past, a.Fail
	if run == "" {
		run = a.Label
	}
	if ok == "" {
		ok = a.Label
	}
	if fail == "" {
		fail = a.Label
	}
	return &actionStat{run: run, ok: ok, fail: fail, rerunCI: rerunsCI(a), native: a.Command.Native}
}

// rerunsCI reports whether an action causes GitHub to queue fresh check runs —
// update-branch pushes a merge commit, rerun-failed re-dispatches the workflows.
func rerunsCI(a action.Action) bool {
	return a.Command.Native == "update-branch" || a.Command.Builtin == "rerun-failed"
}

// actionRunning reports whether an inline action is still in flight.
func (m Model) actionRunning() bool {
	return m.actionStatus != nil && !m.actionStatus.settled
}

// reviewerDiff compares the currently-requested reviewers against the picked
// set, returning logins to add and to remove.
func reviewerDiff(current []string, picked map[string]bool) (add, remove []string) {
	cur := map[string]bool{}
	for _, l := range current {
		cur[l] = true
	}
	for l, on := range picked {
		if on && !cur[l] {
			add = append(add, l)
		}
	}
	for l := range cur {
		if !picked[l] {
			remove = append(remove, l)
		}
	}
	return add, remove
}

// assignReviewersCmd applies a reviewer change to one PR, then refetches.
// add/remove only decide whether anything changed (nothing to do when both are
// empty); the request sends picked (the full desired reviewer-login set) in one
// requestReviewsByLogin(union:false) call — see research/request-reviews.md.
//
// prID is guarded the same way as nativeMutationFn's p.ID: a stale gh-CLI-era
// cache entry can carry an empty node id, which would otherwise reach
// RequestReviews and surface as a confusing raw GraphQL error.
func (m Model) assignReviewersCmd(ref gh.PRRef, prID string, add, remove []string, picked map[string]bool) tea.Cmd {
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	if prID == "" {
		err := fmt.Errorf("PR #%d node id unavailable (stale cache) — refresh and retry", ref.Number)
		return func() tea.Msg { return fetchFailedMsg{err: err} }
	}
	delete(m.fresh, ref) // reviewer set changed → summary must revalidate
	fetch := m.listFetchCmd(false)
	src := m.mutationSource
	var logins []string
	for login, on := range picked {
		if on {
			logins = append(logins, login)
		}
	}
	return func() tea.Msg {
		if err := src.RequestReviews(prID, logins); err != nil {
			return fetchFailedMsg{err: err}
		}
		return fetch()
	}
}

func (m *Model) confirmAnswer(yes bool) tea.Cmd {
	a := m.pending
	m.pending = nil
	p := m.pendingCascade
	m.pendingCascade = nil // the field's whole lifetime: written by startBulk, consumed or cleared here
	targets := m.pendingTargets
	m.pendingTargets = nil
	stack := m.pendingStackMerge
	m.pendingStackMerge = nil
	if !yes || a == nil {
		return nil
	}
	if stack != nil {
		return m.runStackMerge(*a, stack)
	}
	if p.cascades() {
		return m.runCascade(*a, p)
	}
	if a.Scope == "per-selected" {
		if !slices.Equal(m.targetRefs(), targets) {
			// A refetch held rows out from under the prompt or emptied the
			// selection — firing on whatever selectedOrCursor falls back to now
			// would mutate PRs the user never confirmed. (A reorder alone passes:
			// targetRefs sorts.)
			m.actionStatus = &actionStat{fail: "selection changed — press again", err: errors.New("selection changed"), settled: true}
			return clearStatusCmd(m.actionStatus)
		}
		return m.runBulk(*a)
	}
	return m.runAction(*a)
}

// bulkWarnThreshold is the selection size above which a worktree fan-out prompts
// first — opening a windowful of worktrees at once is rarely intended.
const bulkWarnThreshold = 4

// startBulk runs a per-selected action, first prompting when it needs confirming,
// targets a PR the viewer didn't author or fans out across a bulk selection, would
// cascade up a stack, or when it would open more than bulkWarnThreshold worktrees.
func (m *Model) startBulk(a action.Action) tea.Cmd {
	if repo, hdr := m.headerRepo(); hdr {
		return m.hint(m.headerHint(repo))
	}
	if m.cascade != nil && !a.ExitsTUI {
		return nil // a live cascade owns the mutation sequence
	}
	a = m.resolvePRAction(a)

	// A cascade plan is built only for update-branch on the PR board with a wait
	// mechanism available; otherwise it is nil'd so an earlier press's plan can
	// never be read by an unrelated later prompt.
	ps, isPR := m.section.(*PRSection)
	if a.Command.Native == "update-branch" && isPR && m.detailSource != nil {
		m.pendingCascade = m.buildCascadePlan(ps)
	} else {
		m.pendingCascade = nil
	}

	overThreshold := a.ExitsTUI && len(m.selectedOrCursor()) > bulkWarnThreshold
	if a.Confirm || overThreshold || m.needsOthersConfirm(a) || m.pendingCascade.cascades() || m.needsDependabotConfirm(a) {
		m.pending = &a
		m.pendingTargets = m.targetRefs()
		m.pendingStackMerge = nil
		return nil
	}
	return m.runBulk(a)
}

// needsOthersConfirm reports whether a ConfirmOthers action must prompt first:
// always for a bulk fan-out, and for a single target authored by someone other
// than the viewer. An unresolved viewer login counts as "not mine".
func (m *Model) needsOthersConfirm(a action.Action) bool {
	if !a.ConfirmOthers {
		return false
	}
	targets := m.selectedOrCursor()
	if len(targets) == 0 {
		return false
	}
	if len(targets) > 1 {
		return true
	}
	i := targets[0]
	if i < 0 || i >= m.section.Len() {
		return true // can't verify ownership → prompt
	}
	if m.viewerLogin == "" {
		return true
	}
	return m.section.VarsAt(i).Author != m.viewerLogin
}

// needsDependabotConfirm reports whether update-branch targets a Dependabot PR:
// the merge commit it pushes makes Dependabot stop maintaining the branch.
func (m *Model) needsDependabotConfirm(a action.Action) bool {
	if a.Command.Native != "update-branch" {
		return false
	}
	for _, i := range m.selectedOrCursor() {
		if i >= 0 && i < m.section.Len() && gh.IsDependabot(m.section.VarsAt(i).Author) {
			return true
		}
	}
	return false
}

// runBulk applies a per-selected action to each selected row (or the cursor row
// if none selected). Exits-tui actions write one handoff line each and quit;
// native mutations run across the selection and settle to an aggregate badge.
// Every default PR-board merge/auto-merge/ready/update-branch/open-web binding
// is Scope:"per-selected", so runBulkNative — not singleNativeCmd — fires for a
// single cursor-row press too. The Runs board's `o` (open-web) is
// Scope:"single" and takes the singleNativeCmd path.
func (m *Model) runBulk(a action.Action) tea.Cmd {
	a = m.resolvePRAction(a)
	if a.Command.Native != "" {
		return m.runBulkNative(a)
	}
	// The only non-native bulk actions are exits-TUI worktree fan-outs.
	var items []switchItem
	var unresolved []string
	var remote []action.HandoffEntry
	for _, i := range m.selectedOrCursor() {
		if i < 0 || i >= m.section.Len() {
			continue
		}
		v := m.varsAt(i)
		dir, err := m.checkoutDir(v.Repo)
		if err != nil {
			if e, ok := m.remoteEntry(a, v, i, err); ok {
				remote = append(remote, e)
				continue
			}
			unresolved = append(unresolved, err.Error())
			continue
		}
		argv, err := a.ExpandArgv(m.withSwitchRef(v, i, dir))
		if err != nil {
			m.err = err
			continue
		}
		if dir != m.dir {
			if a.ExitsTUI && !isWorktreeSwitch(argv) {
				m.switchNotice = m.switchOnlyNotice(a.Key, v.Repo, ". No actions were queued.")
				return nil
			}
			argv = otherRepoSwitchArgv(argv, dir)
		}
		items = append(items, switchItem{argv: argv, branch: v.Branch, dir: dir})
	}
	if len(unresolved) > 0 {
		m.switchNotice = "No switches were queued.\n" + strings.Join(unresolved, "\n")
		return nil
	}
	if len(items) == 0 {
		if len(remote) == 0 {
			return nil
		}
		m.writeRemote(remote)
		return tea.Quit
	}
	// Fast, synchronous path: not a worktree switch, or no working directory yet
	// (test doubles and callers constructing a model before selecting a repo) —
	// preserve the existing handoff behavior without the async round-trip.
	_, statErr := os.Stat(m.dir)
	if !isWorktreeSwitch(items[0].argv) || statErr != nil {
		for _, it := range items {
			m.queueExit(a.Key, it.argv)
		}
		m.writeRemote(remote)
		if a.ExitsTUI {
			return tea.Quit
		}
		return nil
	}
	if m.switchChecking {
		return nil
	}
	m.switchChecking = true
	return tea.Batch(switchPreflightCmd(a.Key, items, a.ExitsTUI, remote), m.startSpinner())
}

func (m Model) resolvePRAction(a action.Action) action.Action {
	ps, ok := m.section.(*PRSection)
	if !ok || m.cursor < 0 || m.cursor >= ps.Len() {
		return a
	}
	p := ps.prAt(m.cursor)
	switch a.Key {
	case "A":
		return action.AutoMergeAction(p.AutoMergeEnabled())
	case "M":
		return action.ReadyAction(p.IsDraft)
	}
	return a
}

// runBulkNative is runBulk's native-mutation counterpart, firing
// a.Command.Native against mutationSource for each selected row instead of
// building/running gh CLI argv, with the same aggregate success/fail counting.
// open-web only needs the row's URL (works on either board); open-issue can
// settle a status without dispatching anything, when no selected row resolves;
// the PR mutations need the full gh.PR (ID/State/IsDraft/mergeable) and so are
// skipped when the active board isn't the PR section.
func (m *Model) runBulkNative(a action.Action) tea.Cmd {
	var calls []func() error
	var callRefs []gh.PRRef // parallel to calls; the zero ref for open-web/open-issue entries
	var refs []gh.PRRef
	merging := map[gh.PRRef]gh.PR{}
	var noTicket int
	var openerErr string
	for _, i := range m.selectedOrCursor() {
		if i < 0 || i >= m.section.Len() {
			continue
		}
		if a.Command.Native == "open-web" {
			url := m.section.VarsAt(i).URL
			calls = append(calls, func() error { return openURL(url) })
			callRefs = append(callRefs, gh.PRRef{})
			continue
		}
		if a.Command.Native == "open-issue" {
			v := m.section.VarsAt(i)
			argv := linkedIssueArgv(runtime.GOOS, os.Getenv("BROWSER"), v.Ticket, v.URL)
			if argv == nil {
				noTicket++
				continue
			}
			// Start surfaces an absent binary too, but only as "N of M failed".
			// Pre-flighting names it, and keeps the row out of n.
			if _, err := exec.LookPath(argv[0]); err != nil {
				if openerErr == "" { // first failing row wins, so order can't change the message
					openerErr = fmt.Sprintf("%s not found — can't open %s", argv[0], v.Ticket)
				}
				continue
			}
			calls = append(calls, func() error { return openLinkedIssue(argv) })
			callRefs = append(callRefs, gh.PRRef{})
			continue
		}
		ps, ok := m.section.(*PRSection)
		if !ok {
			continue // native PR mutations don't apply to the issue board
		}
		p := ps.prAt(i)
		fn, ok := m.nativeMutationFn(a.Command.Native, p)
		if !ok {
			continue
		}
		calls = append(calls, fn)
		callRefs = append(callRefs, p.Ref())
		refs = append(refs, p.Ref())
		if a.Command.Native == "merge-squash" {
			// Snapshot now: once the merge lands, the refetch drops the PR from the
			// open list and there is nothing left to keep showing.
			merging[p.Ref()] = p
		}
	}
	if len(calls) == 0 {
		if noTicket > 0 || openerErr != "" {
			m.actionStatus = openIssueStat(a, 0, noTicket, openerErr)
			return clearStatusCmd(m.actionStatus)
		}
		return nil
	}
	for r := range merging {
		m.freezeMergeOrder(r)
	}
	n := len(calls)
	if a.Command.Native == "open-issue" {
		m.actionStatus = openIssueStat(a, n, noTicket, openerErr)
	} else {
		m.actionStatus = statForBulk(a, n)
	}
	m.actionStatus.refresh = a.Refresh
	m.actionStatus.refs = refs
	if a.Refresh {
		m.invalidateLaunchCache(refs...)
	}
	m.clearSelection() // the batch op consumes the selection
	// The actionDoneMsg arm assigns err unconditionally, so a spawn that works
	// would nil this error out and settle to an empty ✓.
	openerFail := ""
	if openerErr != "" {
		openerFail = m.actionStatus.fail
	}
	rerunCI := rerunsCI(a)
	stat := m.actionStatus
	return tea.Batch(func() tea.Msg {
		var failed int
		var lastErr error
		var landed []gh.PRRef
		var mergedOK []gh.PR
		for idx, fn := range calls {
			if err := fn(); err != nil {
				failed++
				lastErr = err
				continue
			}
			if callRefs[idx] == (gh.PRRef{}) {
				continue
			}
			landed = append(landed, callRefs[idx])
			if p, ok := merging[callRefs[idx]]; ok {
				mergedOK = append(mergedOK, p)
			}
		}
		if failed == 0 {
			if openerFail != "" {
				return actionDoneMsg{stat: stat, err: errors.New(openerFail), fail: openerFail, rerunCI: rerunCI}
			}
			return actionDoneMsg{stat: stat, merged: mergedOK, rerunCI: rerunCI}
		}
		if n == 1 {
			// A single-target batch's error is worth showing verbatim — "N of M
			// failed" is opaque when N and M are both 1.
			return actionDoneMsg{stat: stat, err: lastErr, fail: lastErr.Error(), rerunCI: rerunCI}
		}
		return actionDoneMsg{
			stat:    stat,
			err:     fmt.Errorf("%d of %d failed", failed, n),
			fail:    fmt.Sprintf("%d of %d failed", failed, n),
			partial: landed,
			merged:  mergedOK,
			rerunCI: rerunCI,
		}
	}, m.startSpinner())
}

// statForBulk builds the running status for a bulk action, tagging the running
// and success wording with the item count (×N) when it spans more than one PR.
func statForBulk(a action.Action, n int) *actionStat {
	s := statFor(a)
	if n > 1 {
		s.run = fmt.Sprintf("%s ×%d", s.run, n)
		s.ok = fmt.Sprintf("%s ×%d", s.ok, n)
	}
	return s
}

// buildCascadePlan gathers the shown set and this press's seeds — bounds-checked
// the same way runBulkNative is, since prAt indexes s.shown unguarded — and
// walks each seed's stack via the package-level buildCascadePlan.
func (m *Model) buildCascadePlan(ps *PRSection) *cascadePlan {
	shown := slices.Collect(ps.shownPRs())
	var seeds []gh.PR
	for _, i := range m.selectedOrCursor() {
		if i < 0 || i >= ps.Len() {
			continue
		}
		seeds = append(seeds, ps.prAt(i))
	}
	state := func(p gh.PR) (mergeable, mss string) {
		d, hasDetail := m.detail[p.Ref()]
		return mergeState(p, d, hasDetail)
	}
	return buildCascadePlan(shown, seeds, state)
}

// runCascade starts a confirmed cascade plan. The run gets its own *actionStat
// rather than sharing m.actionStatus (see cascadeRun.stat's doc comment) —
// seven sites in expanded.go/logview.go overwrite m.actionStatus directly,
// bypassing runAction/startBulk, and entering those views mid-run is ordinary.
func (m *Model) runCascade(a action.Action, p *cascadePlan) tea.Cmd {
	if p == nil {
		return nil
	}
	refs := make([]gh.PRRef, 0, p.count())
	for _, c := range p.chains {
		for _, l := range c {
			refs = append(refs, l.pr.Ref())
		}
	}
	stat := statForBulk(a, p.count())
	stat.refresh = a.Refresh
	stat.refs = refs
	m.cascade = &cascadeRun{plan: p, stat: stat, skipped: p.dropped} // plan.dropped seeds skipped — cascadeRun.failed() depends on it
	m.actionStatus = stat
	m.invalidateLaunchCache(refs...)
	m.clearSelection() // the run consumes the selection, exactly as runBulkNative does
	return tea.Batch(m.cascadeMutateCmd(), m.startSpinner())
}

// cascadeMutateCmd fires the current link's UpdateBranch, resolved through
// nativeMutationFn so its p.ID=="" stale-cache guard is reused rather than
// reimplemented. Badge wording is written to the run's own stat, never
// m.actionStatus, for the same reason runCascade gives the run its own stat.
func (m *Model) cascadeMutateCmd() tea.Cmd {
	r := m.cascade
	link := r.plan.chains[r.chain][r.link]
	r.stat.run = fmt.Sprintf("Updating stack %d/%d · #%d", len(r.done)+1, r.plan.count(), link.pr.Number)
	fn, _ := m.nativeMutationFn("update-branch", link.pr)
	return func() tea.Msg { return cascadeUpdatedMsg{err: fn()} }
}

// openIssueStat is the settled badge for an O press. A missing opener is a
// configuration error the user must act on, so it takes the fail arm even when
// other rows opened — otherwise the one reason worth reading is the one that
// gets dropped. A branch naming no ticket is benign and only demotes the
// wording to a count. Callers must not pass all zeros; it has no such state.
func openIssueStat(a action.Action, opened, noTicket int, openerErr string) *actionStat {
	if openerErr != "" {
		msg := openerErr
		if opened > 0 {
			msg = fmt.Sprintf("%s · %d opened", msg, opened)
		}
		if noTicket > 0 {
			msg = fmt.Sprintf("%s · %d without a ticket", msg, noTicket)
		}
		return &actionStat{err: errors.New(msg), fail: msg, settled: true}
	}
	if opened == 0 {
		msg := "no linked issue"
		if noTicket > 1 {
			msg = fmt.Sprintf("no linked issue on %d rows", noTicket)
		}
		return &actionStat{err: errors.New(msg), fail: msg, settled: true}
	}
	s := statForBulk(a, opened)
	if noTicket > 0 {
		s.ok = fmt.Sprintf("%s · %d skipped", s.ok, noTicket)
	}
	return s
}
