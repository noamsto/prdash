package ui

import (
	"time"

	"github.com/noamsto/prdash/internal/action"
	"github.com/noamsto/prdash/internal/gh"
)

// issueDetailMsg carries a fetched issue body, cached to disk so the preview
// paints instantly next launch (mirrors prDetailMsg).
type issueDetailMsg struct {
	number int
	detail gh.IssueDetail
	raw    []byte
}

type prsFetchedMsg struct {
	filter  string // the search this result is for; "" means the current foreground fetch
	prs     []gh.PR
	raw     []byte
	replace bool // requested (ctrl+r, filter/tab switch) vs. an unrequested background reconcile
	seq     int  // the by-name refresh this result belongs to; 0 for any other fetch
	cached  bool // the daemon's cached answer, painted ahead of the fresh read; see asCached
}

type issuesFetchedMsg struct {
	filter  string // the search this result is for; "" means the current foreground fetch
	issues  []gh.Issue
	raw     []byte
	replace bool // requested (ctrl+r, filter/tab switch) vs. an unrequested background reconcile
}

// sectionsFetchedMsg carries the async thirds of the empty-default open view
// (review-requested + reviewed-by-me + the limit-100 open list) so the handler
// can compose the Review/Mine/Others sections via setSections.
type sectionsFetchedMsg struct {
	state                           string // the PR state (open/merged/closed) this result is for
	review, reviewed, open          []gh.PR
	reviewRaw, reviewedRaw, openRaw []byte
	cross                           []gh.PR // other repos' open PRs; meaningful only when crossOK
	crossRaw                        []byte
	crossOK                         bool   // the cross search ran and succeeded; false keeps the painted cross rows
	crossErr                        error  // the cross search's failure, surfaced as a hint rather than a board error
	replace                         bool   // requested (ctrl+r, filter/tab switch) vs. an unrequested background reconcile
	launch                          bool   // the startup reconcile; see launchFetchCmds
	repo                            string // a per-repo refresh: only this repo's rows are in the message
	seq                             int    // the by-name refresh this result belongs to; 0 for any other fetch
	cached                          bool   // the daemon's cached answer, painted ahead of the fresh read; see asCached
}

// issueSectionsFetchedMsg carries the three halves of the issue sections view
// so the handler can compose Mine/Others. Unlike sectionsFetchedMsg it carries
// no state field: issueSectionFilters pins the literal "open", so there is no
// other state a result could be for and no stale-state comparison to make.
type issueSectionsFetchedMsg struct {
	assigned, authored, open          []gh.Issue
	assignedRaw, authoredRaw, openRaw []byte
	replace                           bool // requested (ctrl+r, filter/tab switch) vs. an unrequested background reconcile
}

// heldStatesMsg carries one batched by-ref state lookup for the rows
// currently held on the board. gen ties it to the held generation it was
// issued under, so a lookup for an already-cleared hold (ctrl+r, filter
// switch) in flight when the response lands is dropped.
type heldStatesMsg struct {
	gen    int
	states map[gh.PRRef]gh.ItemState
	err    error
}

// detailsBatchMsg carries one batched detail fetch — the whole prefetch window
// resolved in a single request (githubv4 aliased query).
type detailsBatchMsg struct {
	details map[gh.PRRef]gh.PRDetail
	raws    map[gh.PRRef][]byte
}

// fetchFailedMsg's mode discriminates which board a filter belongs to:
// searchFor("pr", "open", "") and searchFor("issue", "open", "") are both
// "is:open", so filter alone cannot tell a PR-side failure from an issue-side
// one. Empty for senders that carry no filter — those must always surface
// regardless of board.
type fetchFailedMsg struct {
	err    error
	mode   string
	filter string // set for list fetches; a background prewarm failure is dropped
	// replace marks a failed requested replace (launch, filter/tab switch) as
	// opposed to an unrequested background reconcile, which can fail while the
	// replace is still in flight and must not release its cursor pin.
	replace bool
	seq     int // the by-name refresh this failure belongs to; 0 for any other fetch
}

// rateRetryMsg fires when a rate-limit backoff ends; a newer backoff
// supersedes it by moving rateUntil past until.
type rateRetryMsg struct{ until time.Time }

// membersFailedMsg reports a failed assignable-users fetch. It is surfaced
// inside the picker rather than through the board-level error, so a dead member
// query never leaves the modal on "Loading…" with nothing to read or retry.
type membersFailedMsg struct {
	repo string
	err  error
}

// detailFailedMsg reports a failed background detail fetch. It is deliberately
// not a fetchFailedMsg: a detail failure is not a board failure, so it is kept
// out of m.err and surfaced beside the detail it failed to load.
type detailFailedMsg struct {
	err  error
	refs []gh.PRRef
}

// membersFetchedMsg carries the assignable-users list; raw is the marshaled
// []User for the members cache (see hydrateMembers/membersKey).
type membersFetchedMsg struct {
	repo  string
	users []gh.User
	raw   []byte
}

// viewerFetchedMsg carries the authenticated user's login, fetched once per
// launch and cached indefinitely (see viewerKey).
type viewerFetchedMsg struct{ login string }

type detailDebounceMsg struct{ seq int }

// previewMouseScrollMsg carries a wheel gesture accepted by the visible preview
// pane. Keeping the geometry check in View lets Update retain the same scroll
// path as the keyboard bindings.
type previewMouseScrollMsg struct{ delta int }

// omniDebounceMsg fires ~250ms after the omni server-qualifier last changed; only
// the latest seq issues the SWR refetch for the composed query.
type omniDebounceMsg struct{ seq int }

// spinnerTickMsg advances the header refresh spinner; the loop runs only while a
// fetch is in flight.
type spinnerTickMsg struct{}

// fetchSkippedMsg is emitted at launch when the current view's cache is still
// fresh, so no list fetch runs. It only clears the refresh state the hydrated
// view was painted under.
type fetchSkippedMsg struct{}

// actionDoneMsg reports an inline action's completion so the header can settle
// its status badge. stat is the status that started the action, held by the
// producer because m.actionStatus may belong to a newer action by delivery; nil
// means no action produced this, so it settles no status. ok and fail optionally
// override the settled text (used by bulk aggregate counts).
type actionDoneMsg struct {
	stat       *actionStat
	err        error
	ok, fail   string
	cascade    bool       // this settle is the cascade's own, distinguishing it from any other action reachable mid-run
	partial    []gh.PRRef // PRs that succeeded even though the run as a whole failed; carried here so a foreign message replacing m.actionStatus between decision and delivery can't blank it (see cascadeSettleCmd)
	merged     []gh.PR    // PRs whose merge call actually succeeded, snapshotted pre-merge; carried here for the same reason as partial
	stackMerge bool       // this settle is the stack merge's own, distinguishing it from any other action reachable mid-run
	rerunCI    bool       // this settle re-triggers CI on its partial numbers (e.g. the cascade's update-branch); carried here for the same reason as partial
}

// cascadeUpdatedMsg carries one link's UpdateBranch result back to the run.
type cascadeUpdatedMsg struct{ err error }

// cascadeProbeMsg fires one cascade wait-probe beat. seq ties the tick to the
// wait that armed it; zero is unsequenced and always accepted.
type cascadeProbeMsg struct{ seq int }

// cascadeProbedMsg carries one probe's mergeable/mss read for the link the run
// is waiting on. ok reports whether ref was present in the returned map, so
// a probe that came back without an answer for it can be told apart from one
// that came back with a real, if unresolved, state.
type cascadeProbedMsg struct {
	seq    int  // the probeSeq the read was issued under; zero is unsequenced
	forged bool // read through gh.PRRefresher: detail carries only the merge state
	ref    gh.PRRef
	detail gh.PRDetail
	raw    []byte
	err    error
	ok     bool
}

// stackPlanLoadedMsg carries the S press's async stack load. seq matches it to
// the live load; a carries the triggering action so a remapped key keeps its
// labels into the prompt and the run. keys is Model.keyPresses at the press.
type stackPlanLoadedMsg struct {
	seq  int
	keys int
	a    action.Action
	plan *stackMergePlan
	err  error
}

// stackMergeSubmittedMsg carries the MergeStack answer for run id.
type stackMergeSubmittedMsg struct {
	id  int
	res gh.StackMergeResult
	err error
}

// stackMergeProbeMsg fires one stack-merge poll beat for run id.
type stackMergeProbeMsg struct{ id int }

// stackMergePolledMsg carries one StackMergeStatus answer for run id.
type stackMergePolledMsg struct {
	id  int
	res gh.StackMergeResult
	err error
}

// actionClearMsg wipes stat after its dwell time, only while stat is still the
// status shown; a nil stat clears nothing.
type actionClearMsg struct{ stat *actionStat }

// delayedRefreshMsg is the second, later refetch scheduled after an action that
// re-triggers CI: the immediate refetch races GitHub's queueing and returns the
// pre-push rollup, so a follow-up is what actually brings the new runs in.
type delayedRefreshMsg struct{}

// checksPollMsg fires the live-checks poll beat; the loop runs only while some
// shown PR has a running check.
// gen retires the ticks of a poll loop that watch health restarted; zero is
// the first loop.
type checksPollMsg struct{ gen int }

// checksFetchedMsg carries one poll beat's rollups, keyed by PR. It
// replaces the rollup on rows the board already holds — no row is added,
// removed or reordered by a beat.
type checksFetchedMsg struct {
	checks map[gh.PRRef][]gh.Check
	err    error // a failed repo's error when checks holds the others' rollups
}

// runsFetchedMsg carries one ListRuns result. poll marks an unrequested beat,
// whose seq is compared with Model.runsFetchSeq so a beat that a ctrl+r
// overtook cannot regress the board.
type runsFetchedMsg struct {
	runs    []gh.WorkflowRun
	raw     []byte
	replace bool // requested (ctrl+r, tab switch) vs. an unrequested reconcile
	poll    bool
	seq     int
}

// runsFailedMsg is deliberately not a fetchFailedMsg: a runs failure stays
// inside the board chrome and never becomes m.err.
type runsFailedMsg struct {
	err  error
	poll bool
	seq  int
}

// runJobsMsg carries one run's jobs. runUpdated is the run's UpdatedAt as of
// the request, so a run that moved on while it was in flight is fetched again.
type runJobsMsg struct {
	runID      int64
	jobs       []gh.RunJob
	total      int
	runUpdated time.Time
	err        error
}

// runsPollMsg fires one Runs-board poll beat.
type runsPollMsg struct{}

// logFetchedMsg carries a fetched job log back to the log sub-view. all
// distinguishes the full-log variant from failed-only so a stale in-flight
// fetch for the other variant is ignored.
type logFetchedMsg struct {
	job string
	all bool
	raw []byte
	err error
}

// switchPreflightMsg reports the pre-flight check's result for one or more
// exits-TUI worktree switches, computed off the Update goroutine since
// `wt list` can take 150ms+ in a large repo.
type switchPreflightMsg struct {
	key      string
	queue    [][]string // argv sets to run after quit; nil when notice holds the screen
	notice   string
	exitsTUI bool                  // whether a clean result should tea.Quit, mirroring the sync path's a.ExitsTUI check
	remote   []action.HandoffEntry // path-free entries to write once the preflight passes
}

// watchEventMsg carries one event off the watch source's channel.
type watchEventMsg struct{ ev gh.WatchEvent }

// watchChecksMsg is the fresh checks read an event on ref triggered.
type watchChecksMsg struct {
	ref    gh.PRRef
	checks map[gh.PRRef][]gh.Check
	err    error
}

// prRefreshedMsg is the max-age-0 read of one PR an event on ref triggered.
type prRefreshedMsg struct {
	ref gh.PRRef
	pr  gh.PR
	err error
}

// watchRetryMsg re-runs a read of ref that failed.
type watchRetryMsg struct {
	ref  gh.PRRef
	kind watchRead
}

// watchStateDoneMsg ends a state.changed coalescing window.
type watchStateDoneMsg struct{}

// ciRerunSweepMsg fires once a rerun's optimistic window has expired while
// events are live, so the board is re-read and the stamp clears.
type ciRerunSweepMsg struct{}
