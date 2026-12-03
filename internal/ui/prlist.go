package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/noamsto/themestate"
	"github.com/sahilm/fuzzy"

	"github.com/noamsto/prdash/internal/action"
	"github.com/noamsto/prdash/internal/cache"
	"github.com/noamsto/prdash/internal/gh"
	"github.com/noamsto/prdash/internal/preview"
	"github.com/noamsto/prdash/internal/triage"
)

// boardView is the per-mode selection saved across a Tab cycle so coming back
// lands on the same state/body the user left.
type boardView struct {
	state, body, filter string
	hideDrafts          bool
}

type Model struct {
	dir               string
	filter            string
	state             string               // open | merged | closed; the s-toggle dimension
	body              string               // state-agnostic qualifier (e.g. "author:@me", "")
	mode              string               // "pr" | "issue" | "run"; the Tab-cycle dimension
	omniHinted        string               // qualifier half last answered with the no-repo hint; never feeds the filter
	omniServer        string               // committed server-side qualifier from the omni filter (Phase C); "" on the empty default
	omniSeq           int                  // bumped on each server-qualifier change; gates the debounced SWR refetch
	boards            map[string]boardView // each inactive board's saved state/preset, by mode (restored when Tab returns to it)
	issueDetail       map[int]gh.IssueDetail
	issueFresh        map[int]bool // issue numbers whose body was refetched this session
	cache             *cache.Cache
	prSource          gh.PRSource          // PR-list backend (githubv4)
	detailSource      gh.DetailSource      // batched per-PR detail backend
	checksSource      gh.ChecksSource      // rollup-only backend for the live-checks poll
	stateSource       gh.StateSource       // held-row lookup backend
	watchSource       gh.WatchSource       // change-event push backend; nil polls only
	prRefresher       gh.PRRefresher       // max-age-0 single-PR read for an event's row
	issueSource       gh.IssueSource       // issue-list backend
	issueDetailSource gh.IssueDetailSource // per-issue detail backend
	viewerSource      gh.ViewerSource      // viewer-login backend
	membersSource     gh.MembersSource     // assignable-users backend
	mutationSource    gh.MutationSource    // PR-mutation backend (merge/ready/etc.)
	actionsSource     gh.ActionsSource     // Actions rerun/job-log backend
	runsSource        gh.RunsSource        // repo-wide workflow-run listing backend
	rateSource        gh.RateSource        // API rate-limit budgets, scraped off responses the other backends make
	rate              gh.RateSnapshot      // last sampled budget; the zero value is "nothing observed yet"
	fetchErr          error                // last list-fetch failure while rows stay on screen (they predate it); nil once a fetch lands
	rateUntil         time.Time            // background fetches wait until here after a rate-limit failure
	peekStale         bool                 // hydrate reads Stale-marked disk entries too (set only by hydratePeek)
	rowText           []string             // renderList per-row cache: rendered string per shown index
	rowSig            []rowKey             // the inputs each rowText was rendered under; a miss re-renders that row
	rowGen            int                  // bumped whenever the shown set/content changes (applyFilter), invalidating rowText
	listColHeader     string               // sticky column-label row above the board; "" hides it (empty/non-PR views)
	vp                viewport.Model
	cursor            int    // indexes the section's shown set
	cursorLine        int    // display-line offset of the cursor row (headers shift it)
	cursorRows        int    // display height of the cursor row
	cursorTop         int    // topmost line to keep visible for the cursor (its group header, if any)
	hdrRepo           string // repo whose group header the cursor is on; "" when on a PR row
	hdrAt             int    // the shown index that header focus was earned on; it dies with the cursor
	cursorHomed       bool   // the opening jump to Mine has been spent
	cursorPinnedTop   bool   // a launch or filter/tab switch is awaiting its live replace; the cursor stays on the top row until it lands
	previewOffset     int    // alt+j/k scroll position within the side preview
	width             int
	height            int
	termW             int // full terminal size; width/height are the inner content box when outerFrame
	termH             int
	outerFrame        bool // rounded titled chrome around the whole app (float / PRDASH_FRAME=1)
	section           Section
	err               error
	filtering         bool
	filterInput       textinput.Model
	omniSuggestCursor int // highlighted row in the @-mention autocomplete dropdown
	repo              string
	repoless          bool // SetRepo("") was called: launched outside any GitHub checkout
	actions           map[string]action.Action
	pending           *action.Action
	pendingTargets    []gh.PRRef // per-selected pending's target rows, as of the prompt; confirmAnswer refuses a changed set
	showActions       bool
	showLegend        bool
	legendQuery       string // live substring filter typed while the legend overlay is open
	panelUnfolded     bool   // ctrl+e docks the actions panel in place of the status bar
	actionFilter      textinput.Model
	actionCursor      int
	sel               selection
	detail            map[gh.PRRef]gh.PRDetail // painted detail (fresh this session or hydrated from disk)
	detailErr         map[gh.PRRef]error       // per-row background detail failure; never becomes the board error
	fresh             map[gh.PRRef]bool        // PRs whose detail was refetched this session; gates revalidation
	settling          map[gh.PRRef]bool        // PRs with a settle refetch in flight; its unresolved read gets one retry
	reviewRequested   map[gh.PRRef]bool        // PRs in the latest review-requested half; gates the ◐ marker off on re-request
	reviewedSet       map[gh.PRRef]bool        // PRs in the latest reviewed-by-me half; the ◐ marker's candidates
	ciRerun           map[gh.PRRef]time.Time   // PR → stamp time when its checks-in-progress override was applied
	held              map[gh.PRRef]string      // row → looked-up GitHub state ("" = lookup pending); a held row stays shown past an unrequested refetch
	heldGen           int                      // bumped on every clearHeld, so a stale heldStatesMsg lookup response is dropped
	heldPageFull      bool                     // the latest paint's list (any half of it) hit its fetch limit; see heldTag
	sessionMerged     map[gh.PRRef]time.Time   // PR → the time prdash saw its merge succeed this session; never cleared
	detailSeq         int                      // bumped on cursor move; gates the debounced detail fetch
	previewExpanded   bool
	previewN          int
	expanded          bool
	expandedTab       int
	checkCursor       int    // hovered check on the expanded Checks tab
	logView           bool   // the check-log sub-view is active (over the Checks tab)
	logRepo           string // repo of the job whose log is shown
	logJobID          string // Actions job ID whose log is shown
	logLabel          string // hovered check's label, for the log box title
	logShowAll        bool   // full job log vs failed-steps-only
	logLoading        bool   // a log fetch is in flight
	logErr            error  // last log fetch error
	logSteps          []logStep
	logLines          []logLine
	logCursor         int                    // line cursor within logLines
	logStyled         []string               // renderLogBody cache: styled line (no gutter) per logLines index
	logStyledW        int                    // width logStyled was built at; a change rebuilds it
	logCache          map[string][]logStep   // keyed by logCacheKey(job, all)
	loaded            bool                   // first live fetch has returned; distinguishes empty from loading
	emptyNotice       string                 // overrides the empty-board hint (e.g. issues disabled on this repo)
	refreshing        bool                   // a list fetch for the current filter is in flight
	refreshSeq        int                    // bumped per by-name refresh that also reads the daemon's cache
	cachedSeq         int                    // the refreshSeq whose cached paint may still land; 0 when none is pending
	spinning          bool                   // the refresh spinner tick loop is running
	spinnerFrame      int                    // advancing index into spinnerFrames
	polling           bool                   // the live-checks poll tick loop is running
	pollGen           int                    // bumped when the poll loop restarts; older loops' ticks are dropped
	watchLive         bool                   // events are flowing, so timers only back them up
	watchReading      bool                   // a waitWatchCmd is outstanding
	watchRefs         map[gh.PRRef]bool      // the set last handed to the watch source
	watchSeq          uint64                 // stamps each SetRefs command; watch.setRefs drops a stale one
	watch             *watchState            // shared with the SetRefs commands
	watchFails        map[gh.PRRef]int       // consecutive failed event reads per ref
	watchInflight     map[gh.PRRef]bool      // refs with an event-triggered read in flight; the zero ref is the list refresh
	watchDirty        map[gh.PRRef]watchRead // the read an event asked for while one was in flight
	uncovered         map[gh.PRRef]bool      // refs the watch source cannot stream
	now               func() time.Time       // clock for check elapsed times; nil means time.Now
	pollQuietBeats    int                    // poll beats since a key was handled; pauses the fetch at pollIdleBeats
	keyPresses        int                    // bumped per handled key; a stack load drops its prompt if any key arrived since S
	actionStatus      *actionStat            // transient inline-action progress shown by the header
	cascade           *cascadeRun            // live cascade run; nil when none
	pendingCascade    *cascadePlan           // plan awaiting the y/n prompt
	cascadeReport     []string               // settled cascade's per-PR report; nil when none
	stackSource       gh.StackSource         // stack-membership + merge-queue lookup backend
	crossSource       gh.CrossRepoPRSource   // other-repo open PRs for the default board; nil disables the cross-repo search
	stackLoadSeq      int                    // bumped per stack-merge load; a stackPlanLoadedMsg from another load is dropped
	stackLoad         *actionStat            // the in-flight stack load's badge; nil when no load is in flight
	pendingStackMerge *stackMergePlan        // loaded stack plan awaiting the y/n prompt
	stackMerge        *stackMergeRun         // live stack-merge run; nil when none
	stackRunID        int                    // bumped per stack-merge run; beat msgs carry it
	previewMax        bool                   // z: preview takes full width, list hidden
	hideDrafts        bool                   // D: exclude draft PRs from the board
	byAuthor          bool                   // g: group the default board by author instead of Review/Mine/Others
	repoFold          map[string]bool        // explicit per-repo fold state; every group starts expanded
	crossPRs          []gh.PR                // other repos' open PRs the default board groups below the launch repo's
	lastReview        []gh.PR                // the launch repo halves behind the latest sections paint, so a
	lastReviewed      []gh.PR                // per-repo refresh of another repo repaints without refetching them
	lastOpen          []gh.PR
	showPicker        bool
	pickerMode        string // "author" | "reviewer"
	pick              picker
	members           []gh.User              // cached assignable users for membersRepo
	membersRepo       string                 // repo members belongs to: the reviewer picker's row, else the launch repo
	membersErr        error                  // last member-fetch failure; hints the picker/omni dropdown
	viewerLogin       string                 // authenticated user's login; splits Mine from Others in the sections view
	pendingExec       [][]string             // exits-TUI commands to run after quit when no orchestrator sink is set
	reposRoot         string                 // parent of the sibling checkouts other-repo rows run git/wt in
	launchRemote      bool                   // the launch repo has no checkout at m.dir (--repo from elsewhere)
	pathFree          bool                   // a checkout-less worktree switch hands off a remote entry instead of a notice
	switchNotice      string                 // read-only wt preflight failure; held until a keypress
	switchChecking    bool                   // a switchPreflightCmd is in flight; blocks a second dispatch
	themeMode         string                 // "light"|"dark"; active palette mode
	themeModTime      time.Time              // last-seen mtime of the theme-state file
	runJobs           map[int64]runJobsEntry // run ID → last jobs fetch; memory only
	runFocusRun       int64                  // run the focused job belongs to
	runFocusJob       int64                  // focused job in the side preview
	runPreviewSeen    runPreviewState        // what reconcileRunPreview last saw on the Runs board
	runJobsRev        int                    // bumped per runJobsMsg; moves the focused job's span while its ID stays
	runPolling        bool                   // the Runs-board poll tick loop is running
	runsFetchSeq      int                    // bumped per requested runs fetch; a poll result carrying an older seq is dropped
	lastKeyAt         time.Time              // last handled key; slows the Runs-board poll when quiet
}

func NewModel(dir, filter string, c *cache.Cache) Model {
	ti := textinput.New()
	ti.Prompt = "/"
	af := textinput.New()
	af.Prompt = "› "
	state, body := splitState(filter, prStates)
	resolved := searchFor("pr", state, body)
	return Model{
		dir: dir, filter: resolved, state: state, body: body, mode: "pr",
		boards: map[string]boardView{
			"issue": {state: "open", body: "", filter: searchFor("issue", "open", "")},
			"run":   {state: "recent", filter: searchFor("run", "recent", "")},
		},
		runJobs: map[int64]runJobsEntry{},
		cache:   c, section: NewPRSection(resolved),
		vp: viewport.New(), filterInput: ti, actionFilter: af,
		actions: action.DefaultPRActions(),
		detail:  map[gh.PRRef]gh.PRDetail{}, detailErr: map[gh.PRRef]error{}, fresh: map[gh.PRRef]bool{}, settling: map[gh.PRRef]bool{},
		reviewRequested: map[gh.PRRef]bool{}, reviewedSet: map[gh.PRRef]bool{},
		ciRerun:   map[gh.PRRef]time.Time{},
		watchRefs: map[gh.PRRef]bool{}, watchInflight: map[gh.PRRef]bool{},
		watchDirty: map[gh.PRRef]watchRead{}, uncovered: map[gh.PRRef]bool{},
		watch: &watchState{}, watchFails: map[gh.PRRef]int{},
		held: map[gh.PRRef]string{}, sessionMerged: map[gh.PRRef]time.Time{},
		repoFold:    map[string]bool{},
		issueDetail: map[int]gh.IssueDetail{}, issueFresh: map[int]bool{},
		previewN:        2,
		logCache:        map[string][]logStep{},
		refreshing:      true,
		cursorPinnedTop: true,
	}
}

// clock is the time check ages are measured against.
func (m Model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// SetPRSource installs the PR-list backend (githubv4).
func (m *Model) SetPRSource(s gh.PRSource) { m.prSource = s }

// SetDetailSource installs the batched per-PR detail backend: the
// refresh/prefetch path fetches the whole visible window in one request.
func (m *Model) SetDetailSource(s gh.DetailSource) { m.detailSource = s }

// SetWatchSource installs the change-event backend that makes the live-checks
// poll a backstop while events flow.
func (m *Model) SetWatchSource(s gh.WatchSource) { m.watchSource = s }

// SetPRRefresher installs the backend that re-reads one PR for a change event.
func (m *Model) SetPRRefresher(r gh.PRRefresher) { m.prRefresher = r }

// SetStackSource installs the stack-membership backend the stack merge loads
// its plan from.
func (m *Model) SetStackSource(s gh.StackSource) { m.stackSource = s }

// SetCrossRepoSource installs the backend for the default board's cross-repo
// open-PR search.
func (m *Model) SetCrossRepoSource(s gh.CrossRepoPRSource) { m.crossSource = s }

// SetChecksSource installs the rollup-only backend the live-checks poll uses
// instead of refetching the whole list.
func (m *Model) SetChecksSource(s gh.ChecksSource) { m.checksSource = s }

// SetStateSource installs the held-row lookup backend.
func (m *Model) SetStateSource(s gh.StateSource) { m.stateSource = s }

// SetIssueSource installs the issue-list backend (githubv4).
func (m *Model) SetIssueSource(s gh.IssueSource) { m.issueSource = s }

// SetIssueDetailSource installs the per-issue detail backend (githubv4).
func (m *Model) SetIssueDetailSource(s gh.IssueDetailSource) { m.issueDetailSource = s }

// SetViewerSource installs the viewer-login backend (githubv4).
func (m *Model) SetViewerSource(s gh.ViewerSource) { m.viewerSource = s }

// SetMembersSource installs the assignable-users backend (githubv4).
func (m *Model) SetMembersSource(s gh.MembersSource) { m.membersSource = s }

// SetMutationSource installs the githubv4 backend for PR mutations (merge,
// auto-merge, mark-ready, update-branch, request-reviewers) and the --web
// open-in-browser action.
func (m *Model) SetMutationSource(s gh.MutationSource) { m.mutationSource = s }

// SetActionsSource installs the REST backend for Actions rerun/job-log
// operations (internal/action.RerunFailed/RerunCheck/JobLog).
func (m *Model) SetActionsSource(s gh.ActionsSource) { m.actionsSource = s }

// SetRunsSource installs the backend the Runs board lists runs and jobs from.
func (m *Model) SetRunsSource(s gh.RunsSource) { m.runsSource = s }

// SetRateSource installs the backend the header's API-budget segment samples.
func (m *Model) SetRateSource(s gh.RateSource) { m.rateSource = s }

// launchRef qualifies a number with the launch repo: issue rows and the
// launch-scoped calls.
func (m Model) launchRef(n int) gh.PRRef { return gh.PRRef{Repo: m.repo, Number: n} }

// stampRepo fills the launch repo on rows that carry none (fixtures and rows
// cached before PR.Repo existed), and rewrites a case-only mismatch to m.repo:
// m.repo keeps the origin URL's casing while rows carry GitHub's
// nameWithOwner. Copy-on-write, like applyCIRerun: fetched slices may share
// the cache's backing array.
func (m *Model) stampRepo(prs []gh.PR) []gh.PR {
	var out []gh.PR
	for i, p := range prs {
		if p.Repo == m.repo || (p.Repo != "" && !strings.EqualFold(p.Repo, m.repo)) {
			continue
		}
		if out == nil {
			out = slices.Clone(prs)
		}
		out[i].Repo = m.repo
	}
	if out == nil {
		return prs
	}
	return out
}

func (m *Model) SetRepo(repo string) { m.repo, m.membersRepo, m.repoless = repo, repo, repo == "" }

// noRepo reports a launch outside any GitHub checkout: the board shows only
// the cross-repo search, and every repo-scoped fetch is skipped. It keys on
// an explicit SetRepo("") rather than an empty m.repo, which a model built
// without SetRepo also has.
func (m Model) noRepo() bool { return m.repoless }

// noRepoHint finishes a "<feature> needs ..." message for a repo-scoped entry
// point used outside a checkout.
const noRepoHint = "a repo: start prdash inside a GitHub checkout"

// repoLabel is the repo shown in headers: the launch repo, or "all repos"
// outside a checkout.
func (m Model) repoLabel() string {
	if m.noRepo() {
		return "all repos"
	}
	return m.repo
}

// SetReposRoot sets where other repos' local checkouts are looked up.
func (m *Model) SetReposRoot(root string) { m.reposRoot = root }

// SetLaunchCheckout records whether the launch directory is a checkout of the
// launch repo; false makes the launch repo resolve like any other repo.
func (m *Model) SetLaunchCheckout(local bool) { m.launchRemote = !local }

// SetPathFree lets a worktree switch on a row without a local checkout hand
// off a path-free entry for the orchestrator to resolve.
func (m *Model) SetPathFree(on bool) { m.pathFree = on }

// ciRerunWindow is how long a PR keeps its optimistic checks-in-progress state
// after an update-branch or rerun. Long enough for GitHub to queue the new runs,
// short enough that a PR whose workflows never re-fire (path filters, no push
// trigger) self-corrects instead of showing a permanent phantom spinner.
const ciRerunWindow = 2 * time.Minute

// ciRerunRecheck is how long to wait before the follow-up refetch — long enough
// for GitHub to have queued the re-triggered runs, well inside ciRerunWindow so
// the optimistic state is replaced by real data rather than expiring into a
// stale one.
const ciRerunRecheck = 12 * time.Second

// delayedRefresh is the post-rerun read's delay and message. While events are
// live the new runs announce themselves, so only the window's expiry needs a
// read.
func (m Model) delayedRefresh() (time.Duration, tea.Msg) {
	if m.watchLive {
		return ciRerunWindow, ciRerunSweepMsg{}
	}
	return ciRerunRecheck, delayedRefreshMsg{}
}

func (m Model) delayedRefreshCmd() tea.Cmd {
	d, msg := m.delayedRefresh()
	return tea.Tick(d, func(time.Time) tea.Msg { return msg })
}

// applyCIRerun repaints the checks of PRs that just had them re-triggered as
// in-progress. GitHub keeps serving the pre-push rollup for several seconds
// after update-branch, so without this the row shows a stale ✓ for a branch
// whose checks are about to start over. Both board funnels (setPRs,
// setSections) run PRs through it — whether freshly fetched or hydrated from
// the on-disk cache — so rows, preview, expanded, triage and filter all read
// one consistent CI state.
//
// You press r/u precisely when a check has failed, usually with a sibling
// check still pending from before the rerun — so an entry only clears once a
// check has demonstrably started AFTER the stamp (real new runs have
// appeared) or the window expires. Clearing on any pending check, as before,
// made the override no-op in exactly the case it exists for.
//
// applyOptimisticAction paints mutation results onto the in-memory board as
// soon as the request succeeds, so glyphs do not wait on backgroundRefresh.
func (m *Model) applyOptimisticAction(stat *actionStat) {
	ps, ok := m.section.(*PRSection)
	if !ok {
		return
	}
	switch stat.native {
	case "auto-merge-squash":
		for _, r := range stat.refs {
			ps.updatePR(r, func(p *gh.PR) {
				p.AutoMergeRequest = &gh.AutoMergeRequest{MergeMethod: "SQUASH"}
			})
		}
	case "disable-auto-merge":
		for _, r := range stat.refs {
			ps.updatePR(r, func(p *gh.PR) { p.AutoMergeRequest = nil })
		}
	case "mark-ready":
		for _, r := range stat.refs {
			ps.updatePR(r, func(p *gh.PR) { p.IsDraft = false })
		}
	case "convert-to-draft":
		for _, r := range stat.refs {
			ps.updatePR(r, func(p *gh.PR) { p.IsDraft = true })
		}
	case "approve":
		for _, r := range stat.refs {
			ps.updatePR(r, func(p *gh.PR) {
				p.ReviewDecision = "APPROVED"
			})
			if m.viewerLogin == "" {
				continue
			}
			d, ok := m.detail[r]
			if !ok {
				continue
			}
			replaced := false
			for i := range d.LatestReviews {
				if d.LatestReviews[i].Author.Login == m.viewerLogin {
					d.LatestReviews[i].State = "APPROVED"
					replaced = true
					break
				}
			}
			if !replaced {
				var rv gh.Review
				rv.Author.Login = m.viewerLogin
				rv.State = "APPROVED"
				d.LatestReviews = append(d.LatestReviews, rv)
			}
			m.detail[r] = d
		}
	default:
		return
	}
	m.rowGen++
	m.renderList()
}

func (m *Model) applyCIRerun(prs []gh.PR) []gh.PR {
	now := time.Now()
	for r, stamp := range m.ciRerun {
		if now.Sub(stamp) > ciRerunWindow {
			delete(m.ciRerun, r) // PR left the board (or its own next call): sweep so the fast path below stays true
		}
	}
	if len(m.ciRerun) == 0 {
		return prs
	}
	out := make([]gh.PR, len(prs))
	copy(out, prs)
	for i, p := range out {
		stamp, stamped := m.ciRerun[p.Ref()]
		if !stamped {
			continue
		}
		if hasCheckStartedAfter(p, stamp) {
			delete(m.ciRerun, p.Ref())
			continue
		}
		// Copy before writing: these PR values come from the shared cache.
		rollup := make([]gh.Check, len(p.StatusCheckRollup))
		copy(rollup, p.StatusCheckRollup)
		for j := range rollup {
			rollup[j].State, rollup[j].Conclusion = "IN_PROGRESS", ""
		}
		out[i].StatusCheckRollup = rollup
	}
	return out
}

// hasCheckStartedAfter reports whether the rollup contains a check that began
// after t, i.e. a genuinely new run rather than one already in flight before
// the rerun fired. StatusContext entries leave StartedAt empty (only CheckRun
// entries populate it) and are skipped, along with anything that fails to
// parse as the RFC3339 gh.Check.StartedAt promises.
func hasCheckStartedAfter(p gh.PR, t time.Time) bool {
	for _, c := range p.Checks() {
		if c.StartedAt == "" {
			continue
		}
		started, err := time.Parse(time.RFC3339, c.StartedAt)
		if err != nil {
			continue
		}
		if started.After(t) {
			return true
		}
	}
	return false
}

// openPRBoard reports whether the view is the open PR list, the only board
// whose rows can carry the commented-by-me marker.
func (m Model) openPRBoard() bool { return m.mode == "pr" && m.state == "open" }

// freezeMergeOrder pins the board order around refs about to be merged. A merge
// bumps UpdatedAt and strips the stack fields of the merged row and its
// stack-mates, and the watch can deliver that before the merge settles.
func (m *Model) freezeMergeOrder(refs ...gh.PRRef) {
	if ps, ok := m.section.(*PRSection); ok {
		ps.freezeOrderKeys(refs...)
	}
}

// markSessionMerged records each PR whose merge call succeeded and patches its
// row merged before any refetch. Not gated on the action's error: a partial
// batch still landed some merges.
func (m *Model) markSessionMerged(merged []gh.PR) {
	if len(merged) == 0 {
		return
	}
	landed := time.Now()
	ps, isPR := m.section.(*PRSection)
	for _, p := range merged {
		m.sessionMerged[p.Ref()] = landed
		if isPR {
			ps.updatePR(p.Ref(), func(pr *gh.PR) {
				pr.State, pr.MergedAt = "MERGED", landed
			})
		}
		delete(m.ciRerun, p.Ref()) // a landed PR's checks are moot; keep applyCIRerun off its row
	}
	m.rowGen++
	m.repaintActive()
}

// setPRs, setIssues, setSections and setIssueSections repaint in merge mode:
// rows the new data dropped stay on the board, held (see mergeHeldPRs).
func (m *Model) setPRs(prs []gh.PR) { m.paintPRs(prs, false) }

func (m *Model) setIssues(is []gh.Issue) { m.paintIssues(is, false) }

func (m *Model) setSections(review, reviewed, open []gh.PR, viewer string) {
	m.paintSections(review, reviewed, open, m.crossPRs, viewer, false, false)
}

func (m *Model) setIssueSections(assigned, authored, open []gh.Issue, viewer string) {
	m.paintIssueSections(assigned, authored, open, viewer, false)
}

// paintPRs repaints the flat PR board. replace is a requested replace
// (ctrl+r, filter/tab switch): held rows go. Otherwise every previously shown
// row the fetch dropped is carried forward and held. Either way the cursor
// stays on the PR it was on, and marks stay on every PR still shown.
func (m *Model) paintPRs(prs []gh.PR, replace bool) {
	num, order := m.paintAnchor(false)
	selNums, wasHeld := m.selectedRows()
	prs = m.overlaySessionMerged(m.applyCIRerun(m.stampRepo(prs)))
	m.heldPageFull = len(prs) >= defaultLimit
	if s, ok := m.section.(*PRSection); ok {
		var prev []gh.PR
		if replace {
			s.clearFrozen()
			m.clearHeld()
			m.cursorPinnedTop = false
		} else {
			prev = s.prs
		}
		// Outside the sections default, group by author even with a single
		// author, so you always see whose PRs you're looking at.
		s.SetState(m.state)
		s.SetForceGroup(!m.sectionsDefault())
		s.SetPRs(m.mergeHeldPRs(prev, nil, prs, nil))
	}
	m.applyFilter()
	m.restoreCursor(num, order)
	m.restoreSelection(selNums, wasHeld)
}

// paintIssues is paintPRs for the flat issue board.
func (m *Model) paintIssues(is []gh.Issue, replace bool) {
	num, order := m.paintAnchor(false)
	selNums, wasHeld := m.selectedRows()
	m.heldPageFull = len(is) >= defaultLimit
	if s, ok := m.section.(*IssueSection); ok {
		var prev []gh.Issue
		if replace {
			m.clearHeld()
			m.cursorPinnedTop = false
		} else {
			prev = s.issues
		}
		s.SetIssues(m.mergeHeldIssues(prev, nil, is, nil))
	}
	m.applyFilter()
	m.restoreCursor(num, order)
	m.restoreSelection(selNums, wasHeld)
}

// paintSections paints the empty-default open view: Review requested → Mine →
// Others. Precedence is Review > Mine > Others (first match wins). Mine needs the
// real viewer login to split one open list client-side; an empty viewer (login
// not yet resolved) collapses Mine into Others until viewerFetchedMsg re-runs this.
// The reviewed half unions PRs back into Review requested that GitHub drops from
// review-requested:@me once the viewer submits a review; they keep their place
// and carry the ◐ marker (see commentedByMe) instead of sinking into Others.
// A held row keeps the category it had; replace as in paintPRs, except that a
// launch replace still carries the rows merged this session: search already
// omits them, and the cached rows being dropped predate this session. cross
// rows are categorized like open ones; the section groups other repos' rows
// below the launch repo's.
func (m *Model) paintSections(review, reviewed, open, cross []gh.PR, viewer string, replace, launch bool) {
	m.paintSectionsScoped(review, reviewed, open, cross, viewer, replace, launch, "")
}

// paintSectionsScoped is paintSections whose replace, when onlyRepo is set,
// drops held rows and previous rows of that repo alone: every other repo's
// held rows stay held.
func (m *Model) paintSectionsScoped(review, reviewed, open, cross []gh.PR, viewer string, replace, launch bool, onlyRepo string) {
	m.lastReview, m.lastReviewed, m.lastOpen = review, reviewed, open
	num, order := m.paintAnchor(true)
	selNums, wasHeld := m.selectedRows()
	m.heldPageFull = len(review) >= defaultLimit || len(reviewed) >= defaultLimit || len(open) >= openListLimit || len(cross) >= crossRepoLimit
	review = m.overlaySessionMerged(m.stampRepo(review))
	reviewed = m.overlaySessionMerged(m.stampRepo(reviewed))
	open = m.overlaySessionMerged(m.stampRepo(open))
	cross = m.overlaySessionMerged(m.stampRepo(cross))
	m.reviewRequested = make(map[gh.PRRef]bool, len(review))
	m.reviewedSet = make(map[gh.PRRef]bool, len(reviewed))
	cats := make(map[gh.PRRef]string, len(open)+len(review)+len(reviewed))
	all := make([]gh.PR, 0, len(open)+len(review)+len(reviewed))
	for _, p := range review {
		m.reviewRequested[p.Ref()] = true
		cats[p.Ref()] = "Review requested"
		all = append(all, p)
	}
	for _, p := range reviewed {
		m.reviewedSet[p.Ref()] = true
		if _, dup := cats[p.Ref()]; dup {
			continue // re-requested after my review: the review-requested half wins
		}
		cats[p.Ref()] = "Review requested"
		all = append(all, p)
	}
	for _, p := range slices.Concat(open, cross) {
		if _, dup := cats[p.Ref()]; dup {
			continue // already Review requested; precedence wins
		}
		if viewer != "" && p.Author.Login == viewer {
			cats[p.Ref()] = "Mine"
		} else {
			cats[p.Ref()] = "Others"
		}
		all = append(all, p)
	}
	all = m.applyCIRerun(all)
	if s, ok := m.section.(*PRSection); ok {
		var prev []gh.PR
		var prevCats map[gh.PRRef]string
		if replace {
			m.cursorPinnedTop = false
			if onlyRepo != "" {
				s.clearFrozenRepo(onlyRepo)
				m.clearHeldRepo(onlyRepo)
				prevCats = map[gh.PRRef]string{}
				for _, p := range s.prs {
					if !strings.EqualFold(p.Repo, onlyRepo) {
						prev = append(prev, p)
						prevCats[p.Ref()] = s.cats[p.Ref()]
					}
				}
			} else {
				s.clearFrozen()
				m.clearHeld()
			}
			if launch {
				prevCats = map[gh.PRRef]string{}
				for _, p := range s.prs {
					if _, merged := m.sessionMerged[p.Ref()]; merged {
						prev = append(prev, p)
						prevCats[p.Ref()] = s.cats[p.Ref()]
					}
				}
			}
		} else {
			prev, prevCats = s.prs, s.cats
		}
		s.SetState(m.state)
		s.SetByAuthor(m.byAuthor)
		s.SetRepoGrouping(m.repo, viewer, m.repoFold)
		s.SetCategorized(m.mergeHeldPRs(prev, prevCats, all, cats), cats, []string{"Review requested", "Mine", "Others"})
	}
	m.applyFilter()
	m.restoreCursor(num, order)
	m.restoreSelection(selNums, wasHeld)
	m.homeCursorOnMine()
}

// paintIssueSections paints the open issue board's Mine → Others split, with
// precedence assigned > authored > wide. An empty viewer (login not yet
// resolved) collapses wide-half rows into Others until viewerFetchedMsg
// re-runs this. The wide half is re-checked client-side because all three
// halves are capped at issueListLimit: a row outside the assigned/authored
// fetch window but still mine would otherwise land in Others. Held rows and
// the cursor as in paintSections.
func (m *Model) paintIssueSections(assigned, authored, open []gh.Issue, viewer string, replace bool) {
	num, order := m.paintAnchor(true)
	selNums, wasHeld := m.selectedRows()
	m.heldPageFull = len(assigned) >= issueListLimit || len(authored) >= issueListLimit || len(open) >= issueListLimit
	cats := make(map[int]string, len(assigned)+len(authored)+len(open))
	all := make([]gh.Issue, 0, len(assigned)+len(authored)+len(open))
	for _, is := range assigned {
		cats[is.Number] = "Mine"
		all = append(all, is)
	}
	for _, is := range authored {
		if _, dup := cats[is.Number]; dup {
			continue
		}
		cats[is.Number] = "Mine"
		all = append(all, is)
	}
	for _, is := range open {
		if _, dup := cats[is.Number]; dup {
			continue
		}
		isAssignee := false
		for _, a := range is.Assignees {
			if a.Login == viewer {
				isAssignee = true
				break
			}
		}
		if viewer != "" && (is.Author.Login == viewer || isAssignee) {
			cats[is.Number] = "Mine"
		} else {
			cats[is.Number] = "Others"
		}
		all = append(all, is)
	}
	if s, ok := m.section.(*IssueSection); ok {
		var prev []gh.Issue
		var prevCats map[int]string
		if replace {
			m.clearHeld()
			m.cursorPinnedTop = false
		} else {
			prev, prevCats = s.issues, s.cats
		}
		s.SetCategorized(m.mergeHeldIssues(prev, prevCats, all, cats), cats, []string{"Mine", "Others"})
	}
	m.applyFilter()
	m.restoreCursor(num, order)
	m.restoreSelection(selNums, wasHeld)
	m.homeCursorOnMine()
}

// commentedByMe reports whether the viewer's latest review on r is a
// comment — the ◐ marker's state. A PR back in the review-requested half was
// re-requested after that comment, so the marker clears: my input is stale and
// the row reads as an ordinary awaiting-review again. LatestReviews holds one
// entry per reviewer, so the first match is the viewer's latest.
func (m *Model) commentedByMe(r gh.PRRef) bool {
	if m.viewerLogin == "" || m.reviewRequested[r] || !m.reviewedSet[r] {
		return false
	}
	d, ok := m.detail[r]
	if !ok {
		return false
	}
	for _, r := range d.LatestReviews {
		if r.Author.Login == m.viewerLogin {
			return r.State == "COMMENTED"
		}
	}
	return false
}

// reviewedDetailCmd warms detail for the reviewed-by-me set in one batched
// request, so the ◐ marker lands a beat after the board paints rather than
// waiting for the cursor to visit each row.
func (m Model) reviewedDetailCmd() tea.Cmd {
	var refs []gh.PRRef
	for r := range m.reviewedSet {
		if m.reviewRequested[r] || m.fresh[r] {
			continue
		}
		if m.cacheFreshFor(detailKey(r.Repo, r.Number), pollIntervalCold) {
			continue
		}
		refs = append(refs, r)
	}
	return m.batchDetailCmd(refs)
}

// spanOf returns the inclusive [lo, hi] shown-index span around cur for which
// label(i) is constant.
func spanOf(n, cur int, label func(int) string) (lo, hi int) {
	if n == 0 {
		return 0, -1
	}
	cur = min(max(cur, 0), n-1)
	want := label(cur)
	lo, hi = cur, cur
	for lo > 0 && label(lo-1) == want {
		lo--
	}
	for hi+1 < n && label(hi+1) == want {
		hi++
	}
	return lo, hi
}

// homeCursorOnMine parks the cursor on the first Mine row, once. It stays
// pending until the viewer login resolves, because the sections fetch can land
// first and Mine collapses into Others until it does; it is spent on the first
// grouped paint after that, so a later poll never yanks the cursor.
func (m *Model) homeCursorOnMine() {
	if m.cursorHomed || m.viewerLogin == "" || m.section.Len() == 0 {
		return
	}
	g, ok := m.section.(grouper)
	if !ok || !g.isGrouped() {
		return
	}
	m.cursorHomed = true
	if m.cursor != 0 {
		return // the cursor is already somewhere the user put it
	}
	for i := range m.section.Len() {
		if g.groupLabelAt(i) == "Mine" {
			m.cursor = i
			return
		}
	}
}

// groupRange returns the inclusive [lo, hi] shown-index span of the cursor's
// group. When the board is ungrouped (or not a grouper), the whole shown set
// is one group.
func (m Model) groupRange() (lo, hi int) {
	n := m.section.Len()
	g, ok := m.section.(grouper)
	if !ok || !g.isGrouped() {
		return 0, n - 1
	}
	return spanOf(n, m.cursor, g.groupKeyAt)
}

// unitRange is the cursor's tightest selectable unit — its author cluster, or
// its stack. Falls back to the whole shown set off a grouper, and on an
// ungrouped board unless the cursor is on a stack: a flat board keeps each
// stack contiguous, so the stack is still a unit there.
func (m Model) unitRange() (lo, hi int) {
	n := m.section.Len()
	g, ok := m.section.(grouper)
	if !ok {
		return 0, n - 1
	}
	if !g.isGrouped() {
		ps, isPR := m.section.(*PRSection)
		if !isPR || n == 0 || ps.prAt(min(max(m.cursor, 0), n-1)).Stack == nil {
			return 0, n - 1
		}
	}
	return spanOf(n, m.cursor, g.unitLabelAt)
}

// advanceSelection cycles multi-select: Cluster → Category → All → None,
// derived from the current selection (no stored mode).
func (m *Model) advanceSelection() {
	n := m.section.Len()
	if n == 0 {
		return
	}
	full := func(lo, hi int) bool {
		for i := lo; i <= hi; i++ {
			if !m.sel.has(i) {
				return false
			}
		}
		return true
	}
	fill := func(lo, hi int) {
		for i := lo; i <= hi; i++ {
			if !m.sel.has(i) {
				m.sel.toggle(i)
			}
		}
	}

	if lo, hi := m.unitRange(); !full(lo, hi) {
		fill(lo, hi)
		return
	}
	if lo, hi := m.groupRange(); !full(lo, hi) {
		fill(lo, hi)
		return
	}
	if m.sel.count() != n {
		fill(0, n-1)
		return
	}
	m.sel.clear()
}

// clearSelection drops the selection and repaints. Rows are cached per rowKey,
// which carries the selected flag, so a bare sel.clear() leaves them painted
// with the selection bar.
func (m *Model) clearSelection() {
	m.sel.clear()
	m.renderList()
}

// moveCursor clamps the cursor to the shown set and keeps it visible. Leaving a
// header row is a row move, so header focus goes with it.
func (m *Model) moveCursor(delta int) {
	n := m.section.Len()
	m.hdrRepo = ""
	if n == 0 {
		m.cursor = 0
		return
	}
	m.cursor += delta
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= n {
		m.cursor = n - 1
	}
	if m.mode != "run" {
		m.previewOffset = 0 // on Runs the reconciler owns the offset: a clamped move keeps the row
	}
	m.renderList()
}

// stepCursor moves the cursor one row, letting it stop on a repo group's header
// as well as on its rows. A header shares its group's first shown index, so
// focus — not a new index — says which of the two the cursor is on, and N
// presses one way retrace exactly with N the other: down from a group's last row
// stops on the next header, up from a group's first row stops on its own.
func (m *Model) stepCursor(delta int) {
	ps, isPR := m.section.(*PRSection)
	if !isPR || m.mode != "pr" || !ps.repoGrouped() {
		m.moveCursor(delta)
		return
	}
	if _, live := m.headerRepo(); !live {
		m.hdrRepo = "" // a cursor move that skipped the clears must not eat this press
	}
	switch {
	case m.hdrRepo != "" && delta > 0: // the header's group's first row
		m.hdrRepo = ""
		m.previewOffset = 0
		m.renderList()
	case m.hdrRepo != "" && delta < 0:
		if m.cursor == 0 {
			return // the board's top header keeps focus: an up key never drops it
		}
		m.hdrRepo = ""
		m.moveCursor(delta)
	case m.hdrRepo == "" && delta < 0 && ps.isHeaderStart(m.cursor):
		m.setHeaderFocus(ps.repoAt(m.cursor))
	case m.hdrRepo == "" && delta > 0 && ps.isHeaderStart(m.cursor+1):
		m.cursor++
		m.setHeaderFocus(ps.repoAt(m.cursor))
	default:
		m.moveCursor(delta)
	}
}

// setHeaderFocus earns header focus on repo at the cursor's row, recording the
// index so a cursor move that skips the clears cannot re-arm it (headerRepo).
func (m *Model) setHeaderFocus(repo string) {
	m.hdrRepo, m.hdrAt = repo, m.cursor
	m.previewOffset = 0
	m.renderList()
}

// rowKey is the set of inputs a cached row string was rendered under. When the
// live inputs still match, renderList reuses the cached string instead of
// re-styling the row — so a cursor move re-renders only the two rows whose focus
// flipped, not all of them. gen invalidates the whole cache on a content change.
type rowKey struct {
	gen, w, numW, diffW, tktW, authorW int
	focused, selected                  bool
	flag                               string
	held                               bool
	tag                                string
	commented                          bool
	compactDiff, initials              bool
}

// renderList rebuilds the viewport content from the shown rows and scrolls so the cursor row is visible.
func (m *Model) renderList() {
	l := m.layout()
	innerW := l.ListInner
	innerH := m.contentHeight(l) - 2
	if innerW < 1 {
		innerW = 1
	}
	if innerH < 1 {
		innerH = 1
	}
	numW := columnWidths(m.section)
	diffW := 0
	if l.ShowDiffstat {
		diffW = diffstatWidth(m.section, l.CompactDiffstat)
	}
	tktW := 0
	if l.ShowTicket {
		tktW = ticketWidth(m.section)
	}
	authorW := authorColWidth(m.section, l.InitialsAuthor)
	ps, isPR := m.section.(*PRSection)
	g, isGrouper := m.section.(grouper)
	grouped := isGrouper && g.isGrouped()
	repoGrouped := isPR && ps.repoGrouped()
	n := m.section.Len()
	if len(m.rowText) != n { // shown set resized (or first paint): reset the cache
		m.rowText = make([]string, n)
		m.rowSig = make([]rowKey, n)
	}
	var b strings.Builder
	line, prevGroup, prevRepo := 0, "", ""
	prevStop := false
	hdrRepo, hdrFocus := m.headerRepo()
	// hdrRow is the PR row sitting under a focused header: it renders unfocused
	// while the header line above it wears the highlight. A folded group's stop
	// needs none of this — that line is the header itself.
	hdrRow := -1
	if hdrFocus && !ps.isFoldStop(m.cursor) {
		hdrRow = m.cursor
	}
	launchEmpty := repoGrouped && n > 0 && ps.launchEmpty()
	if launchEmpty {
		b.WriteString(renderRepoHeader(ps.launch, stageCounts{}, innerW, false) + "\n")
		empty := "  no open PRs"
		if ps.hideDrafts {
			empty = "  no PRs shown (drafts hidden)"
		}
		b.WriteString(dimStyle.Render(truncate(empty, innerW)) + "\n")
		line += 2
		prevRepo = ps.launch
	}
	for i := range n {
		headerLine := -1 // this row's group header line, when it opens a new group
		stop := repoGrouped && ps.isFoldStop(i)
		if repoGrouped {
			if repo := ps.repoAt(i); repo != prevRepo {
				if prevRepo != "" && (!stop || !prevStop) { // blank line between repo groups, not above the first or between two stops
					b.WriteString("\n")
					line++
				}
				headerLine = line
				prevRepo, prevGroup = repo, ""
				if !stop { // a stop is its own header line
					b.WriteString(renderRepoHeader(repo, ps.groupStages(repo), innerW, hdrFocus && hdrRepo == repo) + "\n")
					line++
				}
			}
		}
		if grouped {
			// Under repo grouping only the launch group has sub-sections: other
			// repos' rows and stops carry no label.
			if lbl := g.groupLabelAt(i); lbl != prevGroup && (lbl != "" || !repoGrouped) {
				if prevGroup != "" { // blank line between groups, not above the first
					b.WriteString("\n")
					line++
				}
				if headerLine < 0 {
					headerLine = line
				}
				b.WriteString(groupHeader(lbl, innerW) + "\n")
				line++
				prevGroup = lbl
			}
		}
		flag := ""
		if isPR && ps.prAt(i).State == "OPEN" {
			p := ps.prAt(i)
			d, hasDetail := m.detail[p.Ref()]
			mergeable, mss := mergeState(p, d, hasDetail)
			flag = flagGlyph(mergeable, mss)
		}
		held, tag := m.heldTag(i)
		commented := isPR && m.openPRBoard() && m.commentedByMe(ps.refAt(i))
		// Under header focus the row beneath it is not the cursor row.
		key := rowKey{gen: m.rowGen, w: innerW, numW: numW, diffW: diffW, tktW: tktW, authorW: authorW, focused: i == m.cursor && i != hdrRow, selected: m.sel.has(i), flag: flag, held: held, tag: tag, commented: commented, compactDiff: l.CompactDiffstat, initials: l.InitialsAuthor}
		if stop { // uncached: its counts follow the group's rows, which the row key doesn't cover
			m.rowText[i] = renderRepoHeader(ps.repoAt(i), ps.groupStages(ps.repoAt(i)), innerW, key.focused)
			m.rowSig[i] = rowKey{}
		} else if m.rowSig[i] != key || m.rowText[i] == "" {
			m.rowText[i] = m.section.RenderRow(i, RowOpts{
				Width: innerW, NumWidth: numW, DiffWidth: diffW, TicketWidth: tktW, AuthorWidth: authorW, Focused: key.focused, Selected: key.selected, Flag: flag, Held: held, Tag: tag, Commented: commented,
				CompactDiff: l.CompactDiffstat, Initials: l.InitialsAuthor, Now: m.clock(),
			})
			m.rowSig[i] = key
		}
		row := m.rowText[i]
		rowH := strings.Count(row, "\n") + 1
		if i == m.cursor {
			m.cursorLine = line
			m.cursorRows = rowH
			// Reveal the group header sitting directly above the cursor row when it
			// leads a group, so scrolling up to it doesn't clip the header.
			m.cursorTop = line
			if headerLine >= 0 {
				m.cursorTop = headerLine
			}
			if hdrFocus && hdrRepo == ps.repoAt(i) && headerLine >= 0 {
				m.cursorLine, m.cursorRows = headerLine, 1 // the focused line is the header
				m.cursorTop = headerLine
			}
			if launchEmpty && i == 0 {
				m.cursorTop = 0 // the empty launch group's header leads the board
			}
		}
		b.WriteString(row)
		b.WriteString("\n")
		line += rowH
		prevStop = stop
	}
	content := b.String()
	if m.section.Len() == 0 {
		m.cursorLine = 0
		m.cursorRows = 1
		m.cursorTop = 0
		hint := "Loading…"
		switch {
		case m.emptyNotice != "":
			hint = m.emptyNotice
		case m.loaded && m.section.Kind() == "run":
			hint = "No runs."
			if m.state != "recent" {
				hint = fmt.Sprintf("No %s runs.", m.state)
			}
		case m.loaded:
			noun := "PRs"
			if m.section.Kind() == "issue" {
				noun = "issues"
			}
			hint = fmt.Sprintf("No %s %s.", m.state, noun)
		}
		content = dimStyle.Render(truncate(hint, innerW))
	}
	m.listColHeader = ""
	if isPR && n > 0 {
		m.listColHeader = columnHeader(innerW, numW, diffW, tktW, authorW)
		innerH-- // the sticky header takes one interior row, above the viewport
		if innerH < 1 {
			innerH = 1
		}
	}
	m.vp.SetWidth(innerW)
	m.vp.SetHeight(innerH)
	m.vp.SetContent(content)
	m.scrollToCursor()
}

// scrollToCursor nudges the viewport offset only when the cursor row (at its
// display line, headers included) would fall outside the visible window.
func (m *Model) scrollToCursor() {
	rows := max(m.cursorRows, 1)
	bottom := m.cursorLine + rows - 1
	// Reveal the group header above the row when it has one, but never at the
	// cost of the row itself in a viewport too short for both.
	top := max(m.cursorTop, bottom-m.vp.Height()+1)
	off := m.vp.YOffset()
	switch {
	case top < off:
		off = top
	case bottom >= off+m.vp.Height():
		off = bottom - m.vp.Height() + 1
	}
	if off < 0 {
		off = 0
	}
	m.vp.SetYOffset(off)
}

// repaintActive rebuilds the shared viewport for whichever view currently owns
// it. A background data update must repaint the log or expanded box it's under —
// not the list — or list rows bleed through into a non-list view.
func (m *Model) repaintActive() {
	switch {
	case m.logView:
		m.setLogContent()
	case m.expanded:
		m.reflowExpanded()
	default:
		m.renderList()
	}
}

// previewBodyRows is how many body lines the side pane shows under head.
func (m Model) previewBodyRows(head string) int {
	visible := m.previewHeight(m.layout()) - 2 // inside the pane border
	if head != "" {
		visible -= lipgloss.Height(head) + 1 // the head and the blank row under it
	}
	return visible
}

// previewScrollBy scrolls the side preview by delta lines, clamped so the last
// line can't scroll above the top of the pane. Only the body scrolls — the
// pinned head keeps its rows, so they come off the visible budget.
func (m *Model) previewScrollBy(delta int) {
	head, body := m.previewParts()
	over := max(lipgloss.Height(body)-m.previewBodyRows(head), 0) // content fits the pane; nothing to scroll
	m.previewOffset += delta
	if m.previewOffset > over {
		m.previewOffset = over
	}
	if m.previewOffset < 0 {
		m.previewOffset = 0
	}
}

func (m *Model) applyFilter() {
	query := m.filterInput.Value()
	// The PR board splits server qualifiers from bare fuzzy text: bare text
	// flattens the sections (fuzzy rank), while the issue board fuzzes the raw
	// input as-is.
	if ps, ok := m.section.(*PRSection); ok {
		_, bare := parseOmni(query)
		ps.SetForceFlat(bare != "")
		query = bare
	}
	if is, ok := m.section.(*IssueSection); ok {
		is.SetForceFlat(strings.TrimSpace(query) != "")
	}
	if rs, ok := m.section.(*RunSection); ok {
		m.section.SetShown(rs.matchQuery(query))
	} else {
		m.section.SetShown(matchIdx(m.section.Haystacks(), query))
	}
	if m.cursor >= m.section.Len() {
		m.cursor = m.section.Len() - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	m.hdrRepo = "" // the shown set changed; header focus belongs to no row
	m.rowGen++     // the shown set/order/content changed; invalidate the per-row cache
	m.renderList()
}

// cursorDelta maps an omni-mode navigation key to a signed row delta; page keys
// jump a screenful, arrows/ctrl-n/p one row. moveCursor clamps the result.
func cursorDelta(key string) int {
	switch key {
	case "up", "ctrl+p":
		return -1
	case "down", "ctrl+n":
		return 1
	case "pgup":
		return -10
	case "pgdown":
		return 10
	}
	return 0
}

// omniServerCmd re-parses the omni input; when the server-qualifier half changed,
// it repoints m.filter and arms a debounced SWR refetch. Bare text is handled by
// applyFilter (instant), so a pure-text edit arms nothing.
func (m *Model) omniServerCmd() tea.Cmd {
	server, _ := parseOmni(m.filterInput.Value())
	if m.noRepo() {
		if server == m.omniHinted {
			return nil
		}
		if server == "" {
			m.omniHinted = ""
			return nil
		}
		// hint is silent while an action runs; record only a shown hint so the
		// qualifier is hinted again once it can be.
		cmd := m.hint("search qualifiers need " + noRepoHint)
		if cmd != nil {
			m.omniHinted = server
		}
		return cmd
	}
	if server == m.omniServer {
		return nil
	}
	m.omniServer = server
	m.filter = searchFor("pr", m.state, server)
	m.omniSeq++
	seq := m.omniSeq
	return tea.Tick(250*time.Millisecond, func(time.Time) tea.Msg {
		return omniDebounceMsg{seq: seq}
	})
}

// omniActivePartial returns the @-login partial immediately left of the
// cursor, and whether the cursor sits inside such a token. "@" alone yields
// "".
func (m Model) omniActivePartial() (string, bool) {
	r := []rune(m.filterInput.Value())
	pos := min(m.filterInput.Position(), len(r))
	v := string(r[:pos])
	i := strings.LastIndexAny(v, " ")
	tok := v[i+1:]
	if !strings.HasPrefix(tok, "@") {
		return "", false
	}
	return tok[1:], true
}

// omniSuggestions is the active @-partial's member candidates, narrowed by
// fuzzy match; nil outside an @ token or off the PR omni bar.
func (m Model) omniSuggestions() []gh.User {
	if !m.filtering || m.mode != "pr" {
		return nil
	}
	partial, ok := m.omniActivePartial()
	if !ok {
		return nil
	}
	if partial == "" {
		return m.members
	}
	logins := make([]string, len(m.members))
	for i, u := range m.members {
		logins[i] = u.Login
	}
	out := []gh.User{}
	for _, mt := range fuzzy.Find(partial, logins) {
		if mt.Index < 0 || mt.Index >= len(m.members) {
			continue
		}
		out = append(out, m.members[mt.Index])
	}
	return out
}

// completeOmniAt replaces the active @-partial with @<login>, moving the
// cursor past the inserted token.
func (m *Model) completeOmniAt(login string) {
	r := []rune(m.filterInput.Value())
	pos := min(m.filterInput.Position(), len(r))
	left := string(r[:pos])
	i := strings.LastIndexAny(left, " ")
	rewritten := left[:i+1] + "@" + login + string(r[pos:])
	m.filterInput.SetValue(rewritten)
	m.filterInput.SetCursor(i + 1 + len([]rune("@"+login)))
}

// omniSuggestDropdownRows caps how many members the @-mention dropdown lists
// at once; the fuzzy partial narrows the set to reach the rest.
const omniSuggestDropdownRows = 6

// omniSuggestDropdown renders the @-mention candidate list as a panel,
// highlighting m.omniSuggestCursor; "" when no suggestions are active. render()
// composites it over the board, so it displaces no rows.
func (m Model) omniSuggestDropdown() string {
	sug := m.omniSuggestions()
	if len(sug) == 0 {
		// An @-partial with a failed member fetch would otherwise show an empty
		// dropdown indistinguishable from "no such user".
		if m.membersErr != nil && len(m.members) == 0 {
			if _, ok := m.omniActivePartial(); ok {
				return titledBox(dimStyle.Render("member list unavailable"), 30, 3, "members")
			}
		}
		return ""
	}
	frame := 2 // the box's own edges, on both axes
	fit := max(1, m.height-m.omniDropdownY()-frame)
	n := min(len(sug), omniSuggestDropdownRows, fit)
	lines := make([]string, n)
	inner := 0
	for i, u := range sug[:n] {
		cur := "  "
		if i == m.omniSuggestCursor {
			cur = accentStyle.Render("▸ ")
		}
		lines[i] = cur + truncate("@"+u.Login, max(1, m.width-frame-2))
		inner = max(inner, lipgloss.Width(lines[i]))
	}
	// The title is the only place tab is named, so keep it whole: titledBox
	// reserves 4 cells around the label.
	title := "tab completes"
	w := min(max(inner+frame, lipgloss.Width(title)+4), max(4, m.width))
	return titledBox(strings.Join(lines, "\n"), w, n+frame, title)
}

// omniDropdownY is the row the @-mention panel floats at: directly under the
// filter bar's box (3 rows: top border, input, bottom border), not the input
// line itself — landing there would sit on top of the box's bottom border.
func (m Model) omniDropdownY() int {
	return lipgloss.Height(m.header()) + 3
}

// prKey scopes the cached PR list by repo — the shared cache file holds every
// repo's lists, and a filter like "is:open author:@me" is identical across them,
// so without the repo they collide and bleed between repos.
func prKey(repo, filter string, limit int) string {
	return cache.Key("pr", repo+"\x00"+filter, limit, schemaVer)
}

// cachedPRs returns the cached PR list for a filter, if present and parseable.
func (m *Model) cachedPRs(filter string, limit int) ([]gh.PR, bool) {
	e, ok := m.cacheEntry(prKey(m.repo, filter, limit))
	if !ok {
		return []gh.PR{}, false
	}
	var prs []gh.PR
	if err := gh.DecodeCached(e.Rows, &prs); err != nil {
		slog.Debug("cache unmarshal failed", "err", err)
		return []gh.PR{}, false
	}
	if prs == nil { // a cached `null` unmarshals to a nil slice
		prs = []gh.PR{}
	}
	return prs, true
}

// issueSchemaVer is bumped whenever the cached issue field set changes shape.
const issueSchemaVer = "v1"

// issueListLimit caps the issue sections halves. Issue repos are longer-tailed
// than a PR review queue: >20 open issues assigned to or opened by one person
// is ordinary, so the focused halves need the PR board's wide-list depth, not
// its defaultLimit. The flat (closed) issue board keeps defaultLimit.
const issueListLimit = 100

// issueSortRecent pins a deterministic order on every issue sections filter.
// GitHub's default sort for a qualifier-only search is best-match, not
// recency, so without this a truncated page is an arbitrary slice that can
// differ between fetches.
const issueSortRecent = "sort:updated-desc"

// issueSectionFilters is the single source of truth for the three issue
// sections searches — the fetch cmd, hydrate, and the launch gate all call it,
// so the strings cannot drift apart. All three pin the literal "open" rather
// than m.state: at launch m.state is the *PR* state.
func issueSectionFilters() (assigned, authored, wide string) {
	assigned = searchFor("issue", "open", assigneeBody+" "+issueSortRecent)
	authored = searchFor("issue", "open", authorBody+" "+issueSortRecent)
	wide = searchFor("issue", "open", issueSortRecent)
	return assigned, authored, wide
}

// issueKey scopes the cached issue list by repo and limit, kind-prefixed
// "issue" so it can never collide with the "pr" list cache for the same
// filter. The limit is part of the key because the sections halves fetch at
// issueListLimit while the flat board fetches at defaultLimit — without it, a
// hydrate could read back a list fetched at the other depth.
func issueKey(repo, filter string, limit int) string {
	return cache.Key("issue", repo+"\x00"+filter, limit, issueSchemaVer)
}

func (m *Model) cachedIssues(filter string, limit int) ([]gh.Issue, bool) {
	e, ok := m.cacheEntry(issueKey(m.repo, filter, limit))
	if !ok {
		return []gh.Issue{}, false
	}
	var is []gh.Issue
	if err := gh.DecodeCached(e.Rows, &is); err != nil {
		slog.Debug("issue cache unmarshal failed", "err", err)
		return []gh.Issue{}, false
	}
	if is == nil { // a cached `null` unmarshals to a nil slice
		is = []gh.Issue{}
	}
	return is, true
}

// cacheEntry reads a list entry, including Stale-marked ones while hydratePeek
// runs.
func (m *Model) cacheEntry(key string) (cache.Entry, bool) {
	if m.peekStale {
		return m.cache.Peek(key)
	}
	return m.cache.Get(key)
}

// hydratePeek is hydrate for the fetch-error path: it also reads entries a
// mutation marked Stale, and counts as a hit only when it painted a row.
func (m *Model) hydratePeek() bool {
	m.peekStale = true
	defer func() { m.peekStale = false }()
	return m.hydrate() && m.section.Len() > 0
}

// hydrate paints rows for the current view from the cache, reporting whether it
// hit. The mine view combines the two cached searches into its sections.
func (m *Model) hydrate() bool {
	if m.cache == nil {
		return false
	}
	if m.mode == "run" {
		runs, ok := m.cachedRuns()
		if ok {
			m.paintRuns(runs, false)
		}
		return ok
	}
	if m.mode == "issue" {
		if m.issueSectionsDefault() {
			assignedF, authoredF, wideF := issueSectionFilters()
			assigned, ok1 := m.cachedIssues(assignedF, issueListLimit)
			authored, _ := m.cachedIssues(authoredF, issueListLimit)
			wide, ok2 := m.cachedIssues(wideF, issueListLimit)
			if !ok1 && !ok2 {
				return false
			}
			m.setIssueSections(assigned, authored, wide, m.viewerLogin)
			m.hydrateIssueDetail()
			return true
		}
		is, ok := m.cachedIssues(m.filter, defaultLimit)
		if !ok {
			return false
		}
		m.setIssues(is)
		m.hydrateIssueDetail()
		return true
	}
	if m.sectionsDefault() && m.noRepo() {
		cross, ok := m.cachedPRs(crossRepoFilter, crossRepoLimit)
		if !ok {
			return false
		}
		m.crossPRs = cross
		m.setSections(nil, nil, nil, m.viewerLogin)
		m.hydrateDetail()
		return true
	}
	if m.sectionsDefault() {
		rev, ok1 := m.cachedPRs(searchFor("pr", m.state, reviewBody), defaultLimit)
		revd, _ := m.cachedPRs(searchFor("pr", m.state, reviewedBody), defaultLimit)
		open, ok2 := m.cachedPRs("is:open", openListLimit)
		if !ok1 && !ok2 {
			return false
		}
		if m.crossSource != nil {
			m.crossPRs, _ = m.cachedPRs(crossRepoFilter, crossRepoLimit)
		}
		m.setSections(rev, revd, open, m.viewerLogin)
		m.hydrateDetail()
		return true
	}
	prs, ok := m.cachedPRs(m.filter, defaultLimit)
	if !ok {
		return false
	}
	m.setPRs(prs)
	m.hydrateDetail()
	return true
}

// hydrateDetail paints each shown PR's detail from the disk cache (leaving it
// non-fresh, so the live prefetch still revalidates). Without this the side
// preview and ! column show Loading… until the first gh pr view returns.
func (m *Model) hydrateDetail() {
	if m.cache == nil {
		return
	}
	ps, ok := m.section.(*PRSection)
	if !ok {
		return
	}
	for i := 0; i < ps.Len(); i++ {
		if ps.isFoldStop(i) {
			continue
		}
		r := ps.refAt(i)
		if _, ok := m.detail[r]; ok {
			continue
		}
		e, hit := m.cache.Get(detailKey(r.Repo, r.Number))
		if !hit {
			continue
		}
		var d gh.PRDetail
		if err := gh.DecodeCached(e.Rows, &d); err != nil {
			slog.Debug("detail cache unmarshal failed", "err", err)
			continue
		}
		m.detail[r] = d
		delete(m.detailErr, r) // a hydrated detail is a successful detail load
	}
}

// hydrateIssueDetail paints each shown issue's body from the disk cache so the
// preview never opens on a bare Loading… (leaves it non-fresh, so the live
// fetch still revalidates).
func (m *Model) hydrateIssueDetail() {
	if m.cache == nil {
		return
	}
	is, ok := m.section.(*IssueSection)
	if !ok {
		return
	}
	for i := 0; i < is.Len(); i++ {
		num := is.issueAt(i).Number
		if _, ok := m.issueDetail[num]; ok {
			continue
		}
		e, hit := m.cache.Get(issueDetailKey(m.repo, num))
		if !hit {
			continue
		}
		var d gh.IssueDetail
		if err := gh.DecodeCached(e.Rows, &d); err != nil {
			slog.Debug("issue detail cache unmarshal failed", "err", err)
			continue
		}
		m.issueDetail[num] = d
	}
}

// membersSchemaVer is bumped whenever the assignable-users field set changes.
const membersSchemaVer = "v1"

// membersKey scopes the cached assignable-users list by repo.
func membersKey(repo string) string { return cache.Key("members", repo, 0, membersSchemaVer) }

// hydrateMembers paints the launch repo's assignable-users list from disk so
// the author/reviewer picker opens instantly; Init refetches once per launch to
// refresh it.
func (m *Model) hydrateMembers() {
	m.membersRepo = m.repo
	m.loadMembers()
}

// switchMembers points the member list at repo, painting it from disk when
// cached; the caller fetches when it is still empty.
func (m *Model) switchMembers(repo string) {
	if repo == m.membersRepo {
		return
	}
	m.membersRepo, m.members, m.membersErr = repo, nil, nil
	m.loadMembers()
}

func (m *Model) loadMembers() {
	if m.cache == nil {
		return
	}
	e, ok := m.cache.Get(membersKey(m.membersRepo))
	if !ok {
		return
	}
	var users []gh.User
	if err := gh.DecodeCached(e.Rows, &users); err != nil {
		slog.Debug("members cache unmarshal failed", "err", err)
		return
	}
	m.members = users
}

const viewerSchemaVer = "v1"

// viewerKey scopes the cached viewer login globally: `gh api user` returns the
// same login for every repo on a host, so it is neither repo- nor limit-scoped.
func viewerKey() string { return cache.Key("viewer", "", 0, viewerSchemaVer) }

// hydrateViewer paints the cached viewer login onto the model so the sections
// view can split Mine from Others without waiting on a live fetch.
func (m *Model) hydrateViewer() {
	if m.cache == nil {
		return
	}
	e, ok := m.cache.Get(viewerKey())
	if !ok {
		return
	}
	var login string
	if err := gh.DecodeCached(e.Rows, &login); err != nil {
		slog.Debug("viewer cache unmarshal failed", "err", err)
		return
	}
	m.viewerLogin = login
}

func (m *Model) Hydrate() {
	m.hydrateViewer() // must precede hydrate(): setSections partitions Mine/Others by viewerLogin
	m.loaded = m.hydrate()
	m.hydrateMembers()
}

// fetchCmd fetches the PR list for filter through the PR source, tagging the
// result so a background prewarm of a non-current preset lands in the cache
// without repainting the view. replace rides onto prsFetchedMsg.replace,
// marking the result as a requested replace (ctrl+r, filter/tab switch)
// rather than an unrequested background reconcile. A requested replace reads
// through any shared cache (gh.FreshPRSource); a background reconcile accepts
// the cache's answer.
func (m Model) fetchCmd(filter string, replace bool) tea.Cmd {
	return m.fetchCmdMode(filter, modeFor(replace))
}

func (m Model) fetchCmdMode(filter string, mode readMode) tea.Cmd {
	src := m.prSourceFor(mode)
	replace := mode == readFresh
	return func() tea.Msg {
		prs, raw, err := src.FetchPRs(filter, defaultLimit)
		if err != nil {
			return fetchFailedMsg{err: err, mode: "pr", filter: filter, replace: replace}
		}
		return prsFetchedMsg{filter: filter, prs: prs, raw: raw, replace: replace}
	}
}

// issueFetchCmd fetches the issue list for filter through the issue source.
// replace rides onto issuesFetchedMsg.replace; see fetchCmd.
func (m Model) issueFetchCmd(filter string, replace bool) tea.Cmd {
	src := m.issueSource
	return func() tea.Msg {
		is, raw, err := src.FetchIssues(filter, defaultLimit)
		if err != nil {
			return fetchFailedMsg{err: err, mode: "issue", filter: filter, replace: replace}
		}
		return issuesFetchedMsg{filter: filter, issues: is, raw: raw, replace: replace}
	}
}

// half is one fetch's result, kept whole so the cmd can report the first
// failure after all of them ran.
type half struct {
	prs []gh.PR
	raw []byte
	err error
}

// fetchLaunchHalves runs the launch repo's three section searches concurrently.
func fetchLaunchHalves(src gh.PRSource, reviewF, reviewedF string) (review, reviewed, open half) {
	var wg sync.WaitGroup
	wg.Go(func() { review.prs, review.raw, review.err = src.FetchPRs(reviewF, defaultLimit) })
	wg.Go(func() { reviewed.prs, reviewed.raw, reviewed.err = src.FetchPRs(reviewedF, defaultLimit) })
	wg.Go(func() { open.prs, open.raw, open.err = src.FetchPRs("is:open", openListLimit) })
	wg.Wait()
	return review, reviewed, open
}

// sectionsFetchCmd fetches the thirds of the empty-default open view — the
// review-requested search, the reviewed-by-me search (PRs GitHub drops from the
// first search once the viewer submits a review), and the wider is:open list —
// caching each under its own filter+limit key. The fetches run concurrently:
// they're independent, so wall-clock is the slowest of them, not their sum.
// replace rides onto sectionsFetchedMsg.replace; see fetchCmd.
func (m Model) sectionsFetchCmd(replace bool) tea.Cmd {
	return m.sectionsFetchCmdMode(modeFor(replace))
}

func (m Model) sectionsFetchCmdMode(mode readMode) tea.Cmd {
	if m.noRepo() {
		return m.noRepoSectionsFetchCmdMode(mode)
	}
	src := m.prSourceFor(mode)
	replace := mode == readFresh
	state := m.state
	var crossSrc gh.CrossRepoPRSource
	if state == "open" {
		crossSrc = m.crossSourceFor(mode)
	}
	reviewF := searchFor("pr", state, reviewBody)
	reviewedF := searchFor("pr", state, reviewedBody)
	return func() tea.Msg {
		var cross half
		var wg sync.WaitGroup
		if crossSrc != nil {
			wg.Go(func() {
				cross.prs, cross.raw, cross.err = crossSrc.FetchCrossRepoPRs(crossRepoFilter, crossRepoLimit)
			})
		}
		review, reviewed, open := fetchLaunchHalves(src, reviewF, reviewedF)
		wg.Wait()
		// Report the board filter, not the failing half's, so the handler's filter
		// guard accepts it (see issueSectionsFetchCmd).
		boardFilter := searchFor("pr", state, "")
		if review.err != nil {
			return fetchFailedMsg{err: review.err, mode: "pr", filter: boardFilter, replace: replace}
		}
		if reviewed.err != nil {
			return fetchFailedMsg{err: reviewed.err, mode: "pr", filter: boardFilter, replace: replace}
		}
		if open.err != nil {
			return fetchFailedMsg{err: open.err, mode: "pr", filter: boardFilter, replace: replace}
		}
		return sectionsFetchedMsg{state: state,
			review: review.prs, reviewRaw: review.raw,
			reviewed: reviewed.prs, reviewedRaw: reviewed.raw,
			open: open.prs, openRaw: open.raw, replace: replace,
			cross: cross.prs, crossRaw: cross.raw, crossOK: crossSrc != nil && cross.err == nil, crossErr: cross.err}
	}
}

// repoSectionsFetchCmd refetches one repo's rows of the default board through
// the max-age-0 views. The launch repo reruns its three searches (the cross
// search never contains it); any other repo reruns the cross search narrowed
// to it. The cross search ORs repo: with its user:@me qualifier, so rows the
// viewer neither authored nor owns are dropped here, as the full search would.
func (m Model) repoSectionsFetchCmd(repo string) tea.Cmd {
	return m.repoSectionsFetchCmdMode(repo, readFresh)
}

func (m Model) repoSectionsFetchCmdMode(repo string, mode readMode) tea.Cmd {
	state, viewer := m.state, m.viewerLogin
	boardFilter := searchFor("pr", state, "")
	replace := mode == readFresh
	if strings.EqualFold(repo, m.repo) {
		src := m.prSourceFor(mode)
		reviewF := searchFor("pr", state, reviewBody)
		reviewedF := searchFor("pr", state, reviewedBody)
		return func() tea.Msg {
			review, reviewed, open := fetchLaunchHalves(src, reviewF, reviewedF)
			for _, h := range []half{review, reviewed, open} {
				if h.err != nil {
					return fetchFailedMsg{err: h.err, mode: "pr", filter: boardFilter, replace: replace}
				}
			}
			return sectionsFetchedMsg{state: state, replace: replace, repo: repo,
				review: review.prs, reviewed: reviewed.prs, open: open.prs}
		}
	}
	crossSrc := m.crossSourceFor(mode)
	owner, _, _ := strings.Cut(repo, "/")
	owned := strings.EqualFold(owner, viewer)
	return func() tea.Msg {
		prs, _, err := crossSrc.FetchCrossRepoPRs(crossRepoFilter+" repo:"+repo, crossRepoLimit)
		if err != nil {
			return sectionsFetchedMsg{state: state, replace: replace, repo: repo, crossErr: err}
		}
		kept := slices.DeleteFunc(slices.Clone(prs), func(p gh.PR) bool {
			return !strings.EqualFold(p.Repo, repo) || (!owned && p.Author.Login != viewer)
		})
		return sectionsFetchedMsg{state: state, replace: replace, repo: repo, cross: kept, crossOK: true}
	}
}

// headerRefreshRepo is the repo r refreshes alone: the repo whose group header
// the cursor is on, on a default PR board that shows several repos. Anything
// else has no repo scope to narrow to, so r on a header refreshes the whole board.
func (m Model) headerRefreshRepo() (string, bool) {
	ps, ok := m.section.(*PRSection)
	repo, hdr := m.headerRepo()
	if !ok || !hdr || !m.sectionsDefault() || m.viewerLogin == "" {
		return "", false
	}
	if !strings.EqualFold(repo, m.repo) && m.crossSource == nil {
		return "", false
	}
	for _, p := range ps.prs {
		if !strings.EqualFold(p.Repo, repo) {
			return repo, true
		}
	}
	return "", false
}

// headerRefreshCmd is r on a group header: a fresh read of that repo, else refreshCmd(true).
func (m *Model) headerRefreshCmd() tea.Cmd {
	repo, ok := m.headerRefreshRepo()
	if !ok {
		return m.refreshCmd(true)
	}
	m.refreshing = true
	fresh := m.repoSectionsFetchCmd(repo)
	cached := m.cachedRepoSectionsCmd(repo)
	if cached == nil {
		return tea.Batch(fresh, m.startSpinner())
	}
	seq := m.nextRefreshSeq()
	return tea.Batch(asCached(cached, seq), withSeq(fresh, seq), m.startSpinner())
}

// cachedRepoSectionsCmd is the cache-only read of one repo's rows; nil when the
// source that read needs is not backed by the daemon.
func (m Model) cachedRepoSectionsCmd(repo string) tea.Cmd {
	if strings.EqualFold(repo, m.repo) {
		if _, ok := gh.CachedPRSource(m.prSource); !ok {
			return nil
		}
	} else if _, ok := gh.CachedCrossRepoPRSource(m.crossSource); !ok {
		return nil
	}
	return m.repoSectionsFetchCmdMode(repo, readCached)
}

// repoSectionsFetched lands a repoSectionsFetchCmd result. It caches nothing:
// the cache keys hold whole-board responses.
func (m *Model) repoSectionsFetched(msg sectionsFetchedMsg) tea.Cmd {
	if msg.cached {
		if !m.acceptCached(msg.seq) {
			return nil
		}
	} else {
		m.noteFresh(msg.seq)
	}
	if !m.sectionsDefault() || msg.state != m.state {
		return nil
	}
	if !msg.cached {
		m.refreshing = false
	}
	if msg.crossErr != nil {
		return m.hint("Other repos: " + msg.crossErr.Error())
	}
	review, reviewed, open := m.lastReview, m.lastReviewed, m.lastOpen
	if strings.EqualFold(msg.repo, m.repo) {
		review, reviewed, open = msg.review, msg.reviewed, msg.open
	} else {
		rest := slices.DeleteFunc(slices.Clone(m.crossPRs), func(p gh.PR) bool { return strings.EqualFold(p.Repo, msg.repo) })
		m.crossPRs = append(rest, msg.cross...)
	}
	// A cross-repo refresh must not clear the launch repo's failure: its rows still predate it.
	if strings.EqualFold(msg.repo, m.repo) {
		if msg.cached {
			m.err = nil
		} else {
			m.clearFetchErr()
		}
	}
	m.loaded = true
	m.paintSectionsScoped(review, reviewed, open, m.crossPRs, m.viewerLogin, !msg.cached, false, msg.repo)
	if m.expanded && m.section.Len() == 0 {
		m.expanded = false
	}
	m.repaintActive()
	return tea.Batch(m.warmDetailCmd(), m.reviewedDetailCmd(), m.maybeStartPoll())
}

// noRepoSectionsFetchCmd is sectionsFetchCmd outside a repo: the cross-repo
// search is the whole board, so its failure is the board error rather than a
// hint, and a missing cross source lands an empty board.
func (m Model) noRepoSectionsFetchCmd(replace bool) tea.Cmd {
	return m.noRepoSectionsFetchCmdMode(modeFor(replace))
}

func (m Model) noRepoSectionsFetchCmdMode(mode readMode) tea.Cmd {
	crossSrc := m.crossSourceFor(mode)
	replace := mode == readFresh
	state := m.state
	return func() tea.Msg {
		if crossSrc == nil {
			return sectionsFetchedMsg{state: state, crossOK: true, replace: replace}
		}
		cross, raw, err := crossSrc.FetchCrossRepoPRs(crossRepoFilter, crossRepoLimit)
		if err != nil {
			return fetchFailedMsg{err: err, mode: "pr", filter: searchFor("pr", state, ""), replace: replace}
		}
		return sectionsFetchedMsg{state: state, cross: cross, crossRaw: raw, crossOK: true, replace: replace}
	}
}

// issueSectionsFetchCmd fetches the thirds of the issue sections view —
// assigned, authored, and the wider open list — mirroring sectionsFetchCmd.
// All three run through issueSectionFilters at issueListLimit. replace rides
// onto issueSectionsFetchedMsg.replace; see fetchCmd.
func (m Model) issueSectionsFetchCmd(replace bool) tea.Cmd {
	src := m.issueSource
	assignedF, authoredF, wideF := issueSectionFilters()
	return func() tea.Msg {
		type half struct {
			issues []gh.Issue
			raw    []byte
			err    error
		}
		var assigned, authored, wide half
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			assigned.issues, assigned.raw, assigned.err = src.FetchIssues(assignedF, issueListLimit)
		}()
		go func() {
			defer wg.Done()
			authored.issues, authored.raw, authored.err = src.FetchIssues(authoredF, issueListLimit)
		}()
		go func() {
			defer wg.Done()
			wide.issues, wide.raw, wide.err = src.FetchIssues(wideF, issueListLimit)
		}()
		wg.Wait()
		// Report the board filter, not the failing half's: a half's filter never
		// equals m.filter, so the handler's filter guard would bail before the
		// gh.IssuesDisabled branch and a disabled repo would show "Loading…"
		// forever. The error passes through unwrapped so IssuesDisabled still reads.
		boardFilter := searchFor("issue", "open", "")
		if assigned.err != nil {
			return fetchFailedMsg{err: assigned.err, mode: "issue", filter: boardFilter, replace: replace}
		}
		if authored.err != nil {
			return fetchFailedMsg{err: authored.err, mode: "issue", filter: boardFilter, replace: replace}
		}
		if wide.err != nil {
			return fetchFailedMsg{err: wide.err, mode: "issue", filter: boardFilter, replace: replace}
		}
		return issueSectionsFetchedMsg{
			assigned: assigned.issues, assignedRaw: assigned.raw,
			authored: authored.issues, authoredRaw: authored.raw,
			open: wide.issues, openRaw: wide.raw, replace: replace,
		}
	}
}

// spinnerFrames is the braille cycle for the header refresh indicator.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func spinnerTick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return spinnerTickMsg{} })
}

// startSpinner kicks the tick loop unless it is already running (one loop only).
func (m *Model) startSpinner() tea.Cmd {
	if m.spinning {
		return nil
	}
	m.spinning = true
	return spinnerTick()
}

// Poll beats are tiered by whose CI is running. A session waits on its own PRs
// and on whatever row it is sitting on; everything else can lag by minutes. The
// query is one point either way (one aliased request covers every running PR), so
// the tier buys budget by asking less often, not by asking for less.
const (
	pollIntervalHot  = 30 * time.Second
	pollIntervalCold = 2 * time.Minute
)

// launchFreshTTL bounds how recently a cached fetch must have been written for a
// cold launch to reuse it instead of re-hitting the API. Relaunching within this
// window (e.g. spamming the tmux popup) costs zero GraphQL calls; ctrl+r and the
// live-checks poll always force a real refresh regardless.
const launchFreshTTL = 60 * time.Second

// pollIdleBeats bounds how many quiet checks-poll beats pass before the fetch
// pauses. ~4 min hot / ~16 min cold: long enough that someone quietly watching
// their own CI go green (the dominant use of this poll) is never mistaken for
// gone, short enough that an abandoned session stops burning GraphQL budget.
const pollIdleBeats = 8

func (m Model) cacheFresh(key string) bool {
	return m.cacheFreshFor(key, launchFreshTTL)
}

// cacheFreshFor is cacheFresh with an explicit window, for the callers that tier
// freshness by whose PR it is (see detailFreshTTL).
func (m Model) cacheFreshFor(key string, ttl time.Duration) bool {
	return m.cache != nil && m.cache.Fresh(key, ttl)
}

func (m Model) checksPollTick() tea.Cmd {
	gen := m.pollGen
	return tea.Tick(m.checksPollDelay(), func(time.Time) tea.Msg { return checksPollMsg{gen: gen} })
}

// checksPollDelay spaces the next beat: hot while a running check belongs to the
// viewer or to the cursor row, cold when only other people's PRs are churning.
func (m Model) checksPollDelay() time.Duration {
	ps, ok := m.section.(*PRSection)
	if !ok {
		return pollIntervalCold
	}
	if m.watchLive && !m.runningUncovered(ps) {
		return watchBackstop
	}
	cursorRef, _ := m.cursorRef()
	for _, i := range runningCheckRows(ps, m.held) {
		p := ps.prAt(i)
		if p.Ref() == cursorRef || (m.viewerLogin != "" && p.Author.Login == m.viewerLogin) {
			return pollIntervalHot
		}
	}
	return pollIntervalCold
}

// cascadeDispatch turns a cascadeRun decision into the command that carries the
// run forward: the next mutation, the next probe beat, or the settle.
func (m *Model) cascadeDispatch(step cascadeStep) tea.Cmd {
	switch step {
	case cascadeMutate:
		return m.cascadeMutateCmd()
	case cascadeProbe:
		r := m.cascade
		link := r.plan.chains[r.chain][r.link]
		r.stat.run = fmt.Sprintf("Waiting on #%d · %d/%d", link.pr.Number, r.probes+1, cascadeWaitProbes)
		r.probeSeq++
		r.probeAgain = false // a beat queued for an earlier wait says nothing about this one
		seq := r.probeSeq
		tick := tea.Tick(m.cascadeTickEvery(), func(time.Time) tea.Msg { return cascadeProbeMsg{seq: seq} })
		return tea.Batch(tick, m.syncWatchCmd())
	default: // cascadeSettle
		return m.cascadeSettleCmd()
	}
}

func (m Model) cascadeTickEvery() time.Duration {
	if m.watchLive {
		return cascadeLiveSafetyEvery
	}
	return cascadeProbeEvery
}

// cascadeProbeFetchCmd fires the beat's single FetchDetails call. It never
// returns fetchFailedMsg : that path blanks the board when the list is
// empty, which would be wrong mid-run — a probe error is budget spent, not a
// fatal fetch.
func (m *Model) cascadeProbeFetchCmd() tea.Cmd {
	r := m.cascade
	ref := r.plan.chains[r.chain][r.link].pr.Ref()
	seq := r.probeSeq
	src := m.detailSource
	var refresher gh.PRRefresher
	if m.watchLive {
		refresher = m.prRefresher
	}
	return func() tea.Msg {
		if refresher != nil {
			if pr, err := refresher.RefreshPR(ref); err == nil {
				d := gh.PRDetail{Mergeable: pr.Mergeable, MergeStateStatus: pr.MergeStateStatus}
				return cascadeProbedMsg{seq: seq, ref: ref, detail: d, ok: true, forged: true}
			}
		}
		details, raws, err := src.FetchDetails([]gh.PRRef{ref})
		if err != nil {
			return cascadeProbedMsg{seq: seq, ref: ref, err: err}
		}
		d, ok := details[ref]
		return cascadeProbedMsg{seq: seq, ref: ref, detail: d, raw: raws[ref], ok: ok}
	}
}

// cascadeSettleCmd finalizes a finished run. The stat is re-asserted onto
// m.actionStatus so the run's result is what the header shows (and so the
// settle owns the dwell timer), in case a foreign action reachable mid-run
// (expanded/log view — see cascadeRun.stat's doc comment) replaced or nilled it.
// The message itself carries r.stat, so the settle is correct either way.
func (m *Model) cascadeSettleCmd() tea.Cmd {
	r := m.cascade
	partial := r.updated()
	r.stat.partial = partial
	m.actionStatus = r.stat
	if r.failed() {
		m.cascadeReport = r.report()
	}
	// fail is left "" on a fully successful run — statusBadge only ever reads
	// it when s.err != nil, but leaving it set unconditionally would plant a
	// "Stack update failed" string as dead state for the next reader of fail.
	var fail string
	var err error
	if r.errored() {
		fail = r.badge()
		err = errors.New(fail)
	}
	return func() tea.Msg {
		return actionDoneMsg{stat: r.stat, cascade: true, err: err, fail: fail, partial: partial, rerunCI: true}
	}
}

// InitTheme reads the system theme mode, applies the matching palette, and seeds
// the watch mtime. Called from main before the program starts, so the first frame
// paints in the right palette. NOT called from NewModel, so tests keep the default
// Mocha globals regardless of the machine's live theme.
func (m *Model) InitTheme() {
	m.themeMode = themestate.Detect()
	applyTheme(themeFor(m.themeMode))
	preview.SetMode(m.themeMode)
	m.themeModTime, _ = themestate.ModTime(themestate.Path())
}

// themePollMsg fires the theme-watch beat. lastMod is the state-file mtime seen
// when the tick was armed, so the handler skips the read when nothing changed.
type themePollMsg struct{ lastMod time.Time }

// themeWatchTick re-arms ~every second. Unlike the other ticks it runs for the
// program's lifetime — the system theme can change at any time.
func themeWatchTick(lastMod time.Time) tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg {
		return themePollMsg{lastMod: lastMod}
	})
}

// frozenRow reports whether pr's rollup is frozen: held, merged or closed.
func frozenRow(pr gh.PR, held map[gh.PRRef]string) bool {
	_, ok := held[pr.Ref()]
	return ok || pr.State == "MERGED" || pr.State == "CLOSED"
}

// runningCheckRows returns the shown indexes whose PR has an in-flight check.
// It scans individual checks rather than PR.CIState(), which collapses to
// "fail" when any check failed and would hide checks still running behind it.
// A merged, closed or held row is skipped: its rollup is frozen at whatever it
// was when it left the board, and polling it would keep the poll alive forever.
func runningCheckRows(ps *PRSection, held map[gh.PRRef]string) []int {
	var out []int
	for i := 0; i < ps.Len(); i++ {
		p := ps.prAt(i)
		if frozenRow(p, held) {
			continue
		}
		for _, c := range p.Checks() {
			if c.Result() == "pending" {
				out = append(out, i)
				break
			}
		}
	}
	return out
}

// runningRefs is runningCheckRows keyed by PR identity, so a rollup update can
// be diffed for the PRs that stopped running.
func runningRefs(ps *PRSection, held map[gh.PRRef]string) map[gh.PRRef]struct{} {
	out := map[gh.PRRef]struct{}{}
	for _, i := range runningCheckRows(ps, held) {
		out[ps.refAt(i)] = struct{}{}
	}
	return out
}

// focusedHasTimedPending reports whether the focused PR shows an elapsed time.
func (m Model) focusedHasTimedPending() bool {
	ps, ok := m.section.(*PRSection)
	if !ok || ps.Len() == 0 {
		return false
	}
	pr := ps.prAt(m.cursor)
	return !m.liveClock(pr).IsZero() && hasTimedPending(pr)
}

// anyChecksRunning reports whether any shown PR row has an in-flight check.
func (m Model) anyChecksRunning() bool {
	ps, ok := m.section.(*PRSection)
	if !ok {
		return false
	}
	return len(runningCheckRows(ps, m.held)) > 0
}

// pollBusy reports whether a user interaction or an in-flight fetch should defer
// this poll beat, so the background refresh never reorders rows under the user.
func (m Model) pollBusy() bool {
	return m.refreshing || m.filtering || m.showPicker || m.pending != nil || m.actionRunning()
}

// maybeStartPoll kicks the poll loop when a fetch reveals running checks, unless
// it is already running (one loop only, like the spinner).
func (m *Model) maybeStartPoll() tea.Cmd {
	sync := m.syncWatchCmd()
	if m.polling || !m.anyChecksRunning() {
		return sync
	}
	m.polling = true
	m.pollQuietBeats = 0
	return tea.Batch(sync, m.checksPollTick())
}

// pollChecksCmd refetches the rollup for every row with an in-flight check, in
// one aliased request. Deliberately not backgroundRefresh: that refetches both
// list searches (5 points to this one's 1) and re-sorts the board, moving rows
// under the user on a beat they never asked for.
func (m Model) pollChecksCmd() tea.Cmd {
	ps, ok := m.section.(*PRSection)
	if !ok || m.checksSource == nil {
		return nil
	}
	rows := runningCheckRows(ps, m.held)
	if len(rows) == 0 {
		return nil
	}
	refs := make([]gh.PRRef, 0, len(rows))
	for _, i := range rows {
		refs = append(refs, ps.refAt(i))
	}
	src := m.checksSource
	return func() tea.Msg {
		checks, err := src.FetchChecks(refs)
		if err != nil && len(checks) == 0 {
			return fetchFailedMsg{err: err}
		}
		return checksFetchedMsg{checks: checks, err: err}
	}
}

// backgroundRefresh silently reconciles the current view without clearing rows —
// the same fetch path as a filter switch, minus the row reset.
func (m *Model) backgroundRefresh() tea.Cmd {
	if m.rateLimited() {
		return nil
	}
	return m.refreshCmd(false)
}

// rateLimited reports whether a rate-limit failure told background fetches to
// wait; requested refreshes (ctrl+r, filter switch) ignore it.
func (m Model) rateLimited() bool { return m.clock().Before(m.rateUntil) }

// clearFetchErr is for a list fetch that landed: the API answered, so any
// rate-limit backoff is over too.
func (m *Model) clearFetchErr() {
	m.err, m.fetchErr = nil, nil
	m.rateUntil = time.Time{}
}

// rateLimitedUntil is the rate source's own view of the wait, when it keeps one.
func (m Model) rateLimitedUntil() time.Time {
	if s, ok := m.rateSource.(interface{ RateLimitedUntil() time.Time }); ok {
		return s.RateLimitedUntil()
	}
	return time.Time{}
}

func rateRetryTick(until time.Time) tea.Cmd {
	return tea.Tick(time.Until(until), func(time.Time) tea.Msg { return rateRetryMsg{until: until} })
}

// listFetchCmd returns the right fetch cmd for the current PR-mode board:
// sections fetch when sectionsDefault() is true, flat fetch otherwise.
// Issue mode has its own dispatch in refreshCmd — this helper exists so
// assignReviewersCmd in actions.go stays in sync with refreshCmd.
func (m Model) listFetchCmd(replace bool) tea.Cmd {
	fetch := m.fetchCmd(m.filter, replace)
	if m.sectionsDefault() {
		fetch = m.sectionsFetchCmd(replace)
	}
	return fetch
}

// readMode picks which view of the sources a fetch reads through.
type readMode int

const (
	readDefault readMode = iota // the cache's answer, falling back to GitHub
	readFresh                   // through any shared cache (gh.FreshPRSource)
	readCached                  // the daemon's default-max-age answer; never prdash's GraphSource fallback
)

func modeFor(replace bool) readMode {
	if replace {
		return readFresh
	}
	return readDefault
}

func (m Model) prSourceFor(mode readMode) gh.PRSource {
	switch mode {
	case readFresh:
		return gh.FreshPRSource(m.prSource)
	case readCached:
		src, _ := gh.CachedPRSource(m.prSource)
		return src
	case readDefault:
	}
	return m.prSource
}

func (m Model) crossSourceFor(mode readMode) gh.CrossRepoPRSource {
	switch mode {
	case readFresh:
		return gh.FreshCrossRepoPRSource(m.crossSource)
	case readCached:
		src, _ := gh.CachedCrossRepoPRSource(m.crossSource)
		return src
	case readDefault:
	}
	return m.crossSource
}

func (m *Model) nextRefreshSeq() int {
	m.refreshSeq++
	m.cachedSeq = m.refreshSeq
	return m.refreshSeq
}

// acceptCached reports whether a cached result may still paint: seq 0 never
// matches because cachedSeq == 0 means no cached paint is pending.
func (m Model) acceptCached(seq int) bool {
	return seq != 0 && seq == m.cachedSeq && m.mode == "pr"
}

// noteFresh retires the pending cached paint once its fresh result lands.
func (m *Model) noteFresh(seq int) {
	if seq != 0 && seq == m.cachedSeq {
		m.cachedSeq = 0
	}
}

// withSeq stamps a by-name refresh's fresh result with its seq.
func withSeq(cmd tea.Cmd, seq int) tea.Cmd {
	return func() tea.Msg {
		switch msg := cmd().(type) {
		case prsFetchedMsg:
			msg.seq = seq
			return msg
		case sectionsFetchedMsg:
			msg.seq = seq
			return msg
		case fetchFailedMsg:
			msg.seq = seq
			return msg
		default:
			return msg
		}
	}
}

// asCached marks a cache-only read's result as cached. It keeps the raw bytes
// off the message so a cached answer never reaches the disk cache, and
// swallows failures: the fresh read owns error surfacing.
func asCached(cmd tea.Cmd, seq int) tea.Cmd {
	return func() tea.Msg {
		switch msg := cmd().(type) {
		case prsFetchedMsg:
			msg.cached, msg.seq, msg.raw = true, seq, nil
			return msg
		case sectionsFetchedMsg:
			if msg.repo != "" && msg.crossErr != nil {
				return nil
			}
			msg.cached, msg.seq = true, seq
			msg.reviewRaw, msg.reviewedRaw, msg.openRaw, msg.crossRaw = nil, nil, nil, nil
			return msg
		}
		return nil
	}
}

// landCachedPRs paints the daemon's cached flat list ahead of the fresh read.
// It leaves refreshing and the stale marker to the fresh result.
func (m *Model) landCachedPRs(msg prsFetchedMsg) tea.Cmd {
	if !m.acceptCached(msg.seq) || msg.filter != m.filter {
		return nil
	}
	m.err = nil
	m.loaded = true
	m.paintPRs(msg.prs, false)
	if m.expanded && m.section.Len() == 0 {
		m.expanded = false
	}
	m.repaintActive()
	return tea.Batch(m.warmDetailCmd(), m.maybeStartPoll())
}

// landCachedSections is landCachedPRs for the sections board.
func (m *Model) landCachedSections(msg sectionsFetchedMsg) tea.Cmd {
	if !m.acceptCached(msg.seq) || !m.sectionsDefault() || msg.state != m.state {
		return nil
	}
	if msg.crossOK {
		m.crossPRs = msg.cross
	}
	m.err = nil
	m.loaded = true
	m.paintSections(msg.review, msg.reviewed, msg.open, m.crossPRs, m.viewerLogin, false, false)
	if m.expanded && m.section.Len() == 0 {
		m.expanded = false
	}
	m.repaintActive()
	return tea.Batch(m.warmDetailCmd(), m.reviewedDetailCmd(), m.maybeStartPoll())
}

// refreshCmd reconciles the current view: replace true is a requested replace
// (ctrl+r), replace false an unrequested background reconcile (post-action,
// CI poll, delayedRefreshMsg) that must not drop held rows.
func (m *Model) refreshCmd(replace bool) tea.Cmd {
	m.refreshing = true
	if m.mode == "run" {
		m.runsFetchSeq++
		return tea.Batch(m.runsFetchCmd(replace, false), m.startSpinner())
	}
	if m.mode == "issue" {
		fetch := m.issueFetchCmd(m.filter, replace)
		if m.issueSectionsDefault() {
			fetch = m.issueSectionsFetchCmd(replace)
		}
		return tea.Batch(fetch, m.startSpinner())
	}
	fetch := m.listFetchCmd(replace)
	if !replace {
		return tea.Batch(fetch, m.startSpinner())
	}
	cached := m.cachedListCmd()
	if cached == nil {
		return tea.Batch(fetch, m.startSpinner())
	}
	seq := m.nextRefreshSeq()
	return tea.Batch(asCached(cached, seq), withSeq(fetch, seq), m.startSpinner())
}

// cachedListCmd is the cache-only read of the current PR board; nil when a
// source it needs is not backed by the daemon.
func (m Model) cachedListCmd() tea.Cmd {
	switch {
	case !m.sectionsDefault():
		if _, ok := gh.CachedPRSource(m.prSource); !ok {
			return nil
		}
		return m.fetchCmdMode(m.filter, readCached)
	case m.noRepo():
		if _, ok := gh.CachedCrossRepoPRSource(m.crossSource); !ok {
			return nil
		}
	default:
		if _, ok := gh.CachedPRSource(m.prSource); !ok {
			return nil
		}
	}
	return m.sectionsFetchCmdMode(readCached)
}

// switchToFilter repoints the model at m.filter: it paints cached rows instantly
// when the preset is warm (else clears stale rows), flags a refresh, and returns
// the live fetch to reconcile. The previous preset's rows are dropped before
// hydrating, so they are neither held nor used as a cursor anchor.
func (m *Model) switchToFilter() tea.Cmd {
	m.cachedSeq = 0
	m.cursor = 0
	m.cursorPinnedTop = true
	m.sel.clear()
	m.clearHeld()
	switch s := m.section.(type) {
	case *PRSection:
		s.SetPRs(nil)
	case *IssueSection:
		s.SetIssues(nil)
	case *RunSection:
		s.SetRuns(nil, nil)
		s.resetView()
	}
	m.emptyNotice = ""
	m.refreshing = true
	hit := m.hydrate()
	m.loaded = hit // warm cache shows data/empty-state; a miss shows Loading…
	if m.mode == "run" {
		if !hit {
			m.applyFilter() // drop the previous board's rows while the fetch is in flight
		}
		m.runsFetchSeq++
		return tea.Batch(m.runsFetchCmd(true, false), m.startSpinner())
	}
	if m.mode == "issue" {
		if !hit {
			if m.issueSectionsDefault() {
				m.setIssueSections(nil, nil, nil, m.viewerLogin) // drop stale rows while the fetch is in flight
			} else {
				m.setIssues(nil)
			}
		}
		fetch := m.issueFetchCmd(m.filter, true)
		if m.issueSectionsDefault() {
			fetch = m.issueSectionsFetchCmd(true)
		}
		return tea.Batch(fetch, m.startSpinner())
	}
	if !hit {
		if m.sectionsDefault() {
			m.setSections(nil, nil, nil, m.viewerLogin) // drop stale rows while the fetch is in flight
		} else {
			m.setPRs(nil) // drop the previous preset's rows while the fetch is in flight
		}
	}
	fetch := m.fetchCmd(m.filter, true)
	if m.sectionsDefault() {
		fetch = m.sectionsFetchCmd(true)
	}
	return tea.Batch(fetch, m.startSpinner())
}

// boardCycle is the order Tab walks the boards in.
var boardCycle = []string{"pr", "issue", "run"}

// cycleBoard moves to the next board (step 1) or the previous one (step -1): it
// saves the active board's selection, restores the target's, swaps the section +
// action set, resets all per-item/preview view state, and re-fetches (cached → instant).
func (m *Model) cycleBoard(step int) tea.Cmd {
	m.boards[m.mode] = boardView{state: m.state, body: m.body, filter: m.filter, hideDrafts: m.hideDrafts}
	m.mode = boardCycle[(slices.Index(boardCycle, m.mode)+step+len(boardCycle))%len(boardCycle)]
	next := m.boards[m.mode]
	m.state, m.body, m.filter, m.hideDrafts = next.state, next.body, next.filter, next.hideDrafts

	switch m.mode {
	case "issue":
		m.section = NewIssueSection(m.filter)
		m.actions = action.DefaultIssueActions()
	case "run":
		m.section = NewRunSection(m.filter, m.state)
		m.actions = action.DefaultRunActions()
	default:
		m.section = NewPRSection(m.filter)
		m.actions = action.DefaultPRActions()
		if ps, ok := m.section.(*PRSection); ok {
			ps.SetHideDrafts(m.hideDrafts)
			ps.SetByAuthor(m.byAuthor)
		}
	}

	// Reset view state so nothing from the other board leaks through.
	m.previewExpanded = false
	m.previewMax = false
	m.previewOffset = 0
	m.expanded = false
	m.err, m.fetchErr = nil, nil
	m.detailSeq++ // cancel any in-flight detail debounce/fetch for the old board

	return m.switchToFilter() // resets cursor + selection, hydrates, fetches
}

// openPicker shows the member picker in the given mode, pre-checking the right
// set, and fetches the member list if it isn't cached yet.
func (m *Model) openPicker(mode string) tea.Cmd {
	checked := map[string]bool{}
	title := "Filter by author"
	repo := m.repo // author: terms filter the launch repo's search
	if mode == "reviewer" {
		title = "Assign reviewers"
		if v, ok := m.cursorVars(); ok {
			repo = v.Repo
			if d, cached := m.detail[gh.PRRef{Repo: v.Repo, Number: v.Number}]; cached {
				for _, r := range d.ReviewRequests {
					if r.Login != "" {
						checked[r.Login] = true
					}
				}
			}
		}
	}
	m.switchMembers(repo)
	m.showPicker = true
	m.pickerMode = mode
	m.pick = newPicker(title, m.members, checked)
	if len(m.members) == 0 || m.membersErr != nil {
		return m.fetchMembersCmd(repo)
	}
	return nil
}

// fetchMembersCmd fetches repo's assignable-users list through the members source.
func (m Model) fetchMembersCmd(repo string) tea.Cmd {
	src := m.membersSource
	return func() tea.Msg {
		users, raw, err := src.FetchAssignableUsers(repo)
		if err != nil {
			return membersFailedMsg{repo: repo, err: err}
		}
		return membersFetchedMsg{repo: repo, users: users, raw: raw}
	}
}

// fetchViewerCmd fetches the authenticated user's login through the viewer source.
func (m Model) fetchViewerCmd() tea.Cmd {
	src := m.viewerSource
	return func() tea.Msg {
		login, err := src.FetchViewer()
		if err != nil {
			return fetchFailedMsg{err: err}
		}
		return viewerFetchedMsg{login: login}
	}
}

// confirmPicker applies the picker result based on the active mode.
func (m *Model) confirmPicker() tea.Cmd {
	checked := m.pick.checked
	switch m.pickerMode {
	case "author":
		var terms []string
		for login, on := range checked {
			if on {
				terms = append(terms, "author:"+login)
			}
		}
		if len(terms) == 0 {
			return nil // empty selection: keep the current filter
		}
		slices.Sort(terms)
		m.body = strings.Join(terms, " ")
		m.filter = searchFor(m.mode, m.state, m.body)
		return m.switchToFilter()
	case "reviewer":
		v, ok := m.cursorVars()
		if !ok {
			return nil
		}
		ref := gh.PRRef{Repo: v.Repo, Number: v.Number}
		var current []string
		if d, cached := m.detail[ref]; cached {
			for _, rr := range d.ReviewRequests {
				if rr.Login != "" {
					current = append(current, rr.Login)
				}
			}
		}
		add, remove := reviewerDiff(current, checked)
		return m.assignReviewersCmd(ref, v.ID, add, remove, checked)
	}
	return nil
}

func (m Model) Init() tea.Cmd {
	cmds := append([]tea.Cmd{spinnerTick(), themeWatchTick(m.themeModTime)}, m.launchFetchCmds()...)
	return tea.Batch(cmds...)
}

// launchGateKeys are the cache keys launchFetchCmds treats as an all-or-nothing
// gate: launch skips the list fetch entirely only when every one is fresh.
// invalidateLaunchCache marks these same keys Stale at mutation dispatch, so
// the gate can never trust a snapshot a mutation has since made questionable.
func (m Model) launchGateKeys() []string {
	if m.noRepo() {
		// Gated even without a cross source: the key is then never written, so
		// it is never fresh and the fetch lands the empty board.
		return []string{prKey("", crossRepoFilter, crossRepoLimit)}
	}
	keys := []string{
		prKey(m.repo, searchFor("pr", m.state, reviewBody), defaultLimit),
		prKey(m.repo, searchFor("pr", m.state, reviewedBody), defaultLimit),
		prKey(m.repo, "is:open", openListLimit),
	}
	if m.crossSource != nil {
		keys = append(keys, prKey(m.repo, crossRepoFilter, crossRepoLimit))
	}
	return keys
}

// issueLaunchGateKeys are launchGateKeys' issue-side counterpart. Kept
// separate because the two gates govern different fetches: merging them would
// let a stale issue cache force a redundant PR refetch, and a stale PR cache
// suppress the issue prewarm.
func (m Model) issueLaunchGateKeys() []string {
	assignedF, authoredF, wideF := issueSectionFilters()
	return []string{
		issueKey(m.repo, assignedF, issueListLimit),
		issueKey(m.repo, authoredF, issueListLimit),
		issueKey(m.repo, wideF, issueListLimit),
	}
}

// invalidateLaunchCache marks the launch-gate keys and the given PRs' detail
// keys Stale. Call it when a mutation is dispatched — not on success — so a
// quit while the mutation is still in flight leaves the pre-mutation snapshot
// unpainted and untrusted at next launch (hydrate withholds a Stale entry,
// and Fresh reports false for one regardless of age).
func (m Model) invalidateLaunchCache(refs ...gh.PRRef) {
	if m.cache == nil {
		return
	}
	keys := m.launchGateKeys()
	for _, r := range refs {
		keys = append(keys, detailKey(r.Repo, r.Number))
	}
	m.cache.Invalidate(keys...)
}

// launchFetchCmds returns the startup reconcile fetches — the sections default
// view plus the prewarmed issue board, member list, and viewer login — omitting
// any whose cache is still fresh. When the current view is reused, it emits
// fetchSkippedMsg so the refresh spinner still clears. Split out so the
// freshness gating is unit-testable without the ticker commands. The list
// fetches are requested replaces: Hydrate painted a disk cache that can be
// days old, and nothing on it was shown live this session. The one exception
// is a PR merged this session, which the sections paint keeps (see
// paintSections), hence the launch tag on the sections fetch.
func (m Model) launchFetchCmds() []tea.Cmd {
	var cmds []tea.Cmd
	sectionsFresh := true
	for _, key := range m.launchGateKeys() {
		if !m.cacheFresh(key) {
			sectionsFresh = false
			break
		}
	}
	if sectionsFresh {
		cmds = append(cmds, func() tea.Msg { return fetchSkippedMsg{} })
	} else {
		fetch := m.sectionsFetchCmd(true)
		cmds = append(cmds, func() tea.Msg {
			msg := fetch()
			if sf, ok := msg.(sectionsFetchedMsg); ok {
				sf.launch = true
				return sf
			}
			return msg
		})
	}
	if m.noRepo() {
		// Issues, members and runs are repo-scoped; only the viewer (grouping,
		// Mine) still applies.
		if m.viewerLogin == "" {
			cmds = append(cmds, m.fetchViewerCmd())
		}
		return cmds
	}
	// All-or-nothing, like the PR gate above: a fresh assigned half plus a
	// missing wide half paints a board with no Others at all, so any one
	// stale key re-fetches all three.
	issueSectionsFresh := true
	for _, key := range m.issueLaunchGateKeys() {
		if !m.cacheFresh(key) {
			issueSectionsFresh = false
			break
		}
	}
	if !issueSectionsFresh {
		cmds = append(cmds, m.issueSectionsFetchCmd(true))
	}
	if !m.cacheFresh(membersKey(m.repo)) {
		cmds = append(cmds, m.fetchMembersCmd(m.repo))
	}
	if m.viewerLogin == "" {
		cmds = append(cmds, m.fetchViewerCmd())
	}
	if m.runsSource != nil && !m.cacheFresh(runsKey(m.repo)) {
		cmds = append(cmds, m.runsFetchCmd(true, false))
	}
	return cmds
}

// debounceDetailCmd schedules a detail fetch ~150ms out, tagged with the current
// seq so a later move cancels it (the stale tick is ignored on arrival).
func (m Model) debounceDetailCmd() tea.Cmd {
	seq := m.detailSeq
	return tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg {
		return detailDebounceMsg{seq: seq}
	})
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.updateMsg(msg)
	nm := next.(Model)
	nm.reconcileRunPreview()
	return nm, cmd
}

func (m Model) updateMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case previewMouseScrollMsg:
		if _, _, _, _, ok := m.previewMouseBounds(); !ok {
			return m, nil
		}
		m.previewScrollBy(msg.delta)
		return m, nil
	case prsFetchedMsg:
		if msg.cached {
			return m, m.landCachedPRs(msg)
		}
		m.noteFresh(msg.seq)
		if m.cache != nil && msg.raw != nil {
			m.cache.Set(prKey(m.repo, msg.filter, defaultLimit), msg.raw)
		}
		if msg.filter != "" && msg.filter != m.filter {
			return m, nil // background prewarm of another preset: cache only
		}
		m.refreshing = false
		m.clearFetchErr()
		m.loaded = true
		m.paintPRs(msg.prs, msg.replace) // the paint carries the selection over by number
		if m.expanded && m.section.Len() == 0 {
			m.expanded = false
		}
		m.repaintActive() // keep the log/expanded box painted; don't bleed list rows in
		cmds := []tea.Cmd{m.warmDetailCmd(), m.maybeStartPoll()}
		if !msg.replace {
			cmds = append(cmds, m.heldStatesCmd())
		}
		return m, tea.Batch(cmds...)
	case issuesFetchedMsg:
		if m.cache != nil && msg.raw != nil {
			m.cache.Set(issueKey(m.repo, msg.filter, defaultLimit), msg.raw)
		}
		if msg.filter != "" && msg.filter != m.filter {
			return m, nil // background prewarm of another issue filter
		}
		m.refreshing = false
		m.clearFetchErr()
		m.loaded = true
		m.paintIssues(msg.issues, msg.replace)
		if m.expanded && m.section.Len() == 0 {
			m.expanded = false
		}
		m.repaintActive()
		if msg.replace {
			return m, m.detailCmdForCursor()
		}
		return m, tea.Batch(m.detailCmdForCursor(), m.heldStatesCmd())
	case sectionsFetchedMsg:
		if msg.repo != "" {
			return m, m.repoSectionsFetched(msg)
		}
		if msg.cached {
			return m, m.landCachedSections(msg)
		}
		m.noteFresh(msg.seq)
		if m.cache != nil && m.noRepo() {
			if msg.crossOK && msg.crossRaw != nil {
				m.cache.Set(prKey(m.repo, crossRepoFilter, crossRepoLimit), msg.crossRaw)
			}
		} else if m.cache != nil {
			m.cache.Set(prKey(m.repo, searchFor("pr", msg.state, reviewBody), defaultLimit), msg.reviewRaw)
			m.cache.Set(prKey(m.repo, searchFor("pr", msg.state, reviewedBody), defaultLimit), msg.reviewedRaw)
			m.cache.Set(prKey(m.repo, "is:open", openListLimit), msg.openRaw)
			if msg.crossOK {
				m.cache.Set(prKey(m.repo, crossRepoFilter, crossRepoLimit), msg.crossRaw)
			}
		}
		if !m.sectionsDefault() || msg.state != m.state {
			return m, nil // a server qualifier became active, or state changed: cache only
		}
		if msg.crossOK {
			m.crossPRs = msg.cross
		}
		m.refreshing = false
		m.clearFetchErr()
		m.loaded = true
		m.paintSections(msg.review, msg.reviewed, msg.open, m.crossPRs, m.viewerLogin, msg.replace, msg.launch)
		if m.expanded && m.section.Len() == 0 {
			m.expanded = false
		}
		m.repaintActive()
		cmds := []tea.Cmd{m.warmDetailCmd(), m.reviewedDetailCmd(), m.maybeStartPoll()}
		if msg.crossErr != nil {
			cmds = append(cmds, m.hint("Other repos: "+msg.crossErr.Error()))
		}
		if !msg.replace {
			cmds = append(cmds, m.heldStatesCmd())
		}
		return m, tea.Batch(cmds...)
	case issueSectionsFetchedMsg:
		if m.cache != nil {
			assignedF, authoredF, wideF := issueSectionFilters()
			if msg.assignedRaw != nil {
				m.cache.Set(issueKey(m.repo, assignedF, issueListLimit), msg.assignedRaw)
			}
			if msg.authoredRaw != nil {
				m.cache.Set(issueKey(m.repo, authoredF, issueListLimit), msg.authoredRaw)
			}
			if msg.openRaw != nil {
				m.cache.Set(issueKey(m.repo, wideF, issueListLimit), msg.openRaw)
			}
		}
		if !m.issueSectionsDefault() {
			return m, nil // launch prewarm while on the PR board: cache only
		}
		m.refreshing = false
		m.clearFetchErr()
		m.loaded = true
		m.paintIssueSections(msg.assigned, msg.authored, msg.open, m.viewerLogin, msg.replace)
		if m.expanded && m.section.Len() == 0 {
			m.expanded = false
		}
		m.repaintActive()
		if msg.replace {
			return m, m.detailCmdForCursor()
		}
		return m, tea.Batch(m.detailCmdForCursor(), m.heldStatesCmd())
	case runsFetchedMsg:
		if m.cache != nil && msg.raw != nil {
			m.cache.Set(runsKey(m.repo), msg.raw)
		}
		if m.mode != "run" || (msg.poll && msg.seq != m.runsFetchSeq) {
			return m, nil // launch prewarm off the board, or a beat a ctrl+r overtook: cache only
		}
		if !msg.poll {
			m.refreshing = false
		}
		if m.logView {
			cmd := m.maybeStartRunPoll() // painting would overwrite the viewport the log view owns
			return m, cmd
		}
		m.emptyNotice = ""
		m.loaded = true
		m.paintRuns(msg.runs, msg.replace)
		m.repaintActive() // paintRuns rendered before the cursor moved back
		cmd := tea.Batch(m.detailCmdForCursor(), m.maybeStartRunPoll())
		return m, cmd
	case runsFailedMsg:
		if m.mode != "run" || (msg.poll && msg.seq != m.runsFetchSeq) {
			return m, nil
		}
		if !msg.poll {
			m.refreshing = false
		}
		switch {
		case gh.ActionsDisabled(msg.err) && m.section.Len() > 0:
			cmd := tea.Batch(m.hint("Runs unavailable: "+msg.err.Error()), m.maybeStartRunPoll())
			return m, cmd
		case gh.ActionsDisabled(msg.err):
			m.loaded = true
			m.emptyNotice = "GitHub Actions is disabled or unavailable for this repository."
		case m.section.Len() == 0:
			m.loaded = true
			m.emptyNotice = "Couldn't load runs: " + msg.err.Error()
		default:
			cmd := tea.Batch(m.hint("Runs refresh failed: "+msg.err.Error()), m.maybeStartRunPoll())
			return m, cmd
		}
		m.repaintActive()
		cmd := m.maybeStartRunPoll()
		return m, cmd
	case runJobsMsg:
		entry := m.runJobs[msg.runID]
		if msg.err != nil {
			entry.err, entry.runUpdated = msg.err, time.Time{}
		} else {
			entry = runJobsEntry{jobs: msg.jobs, total: msg.total, runUpdated: msg.runUpdated}
		}
		m.runJobs[msg.runID] = entry
		m.runJobsRev++
		m.repaintActive()
		return m, nil
	case runsPollMsg:
		if m.mode != "run" {
			m.runPolling = false
			return m, nil
		}
		tick := runsPollTick(m.runsPollDelay())
		if m.pollBusy() || m.logView || runPollPaused(m.rate, m.clock()) {
			return m, tick // skip this beat, keep the loop alive
		}
		return m, tea.Batch(m.runsFetchCmd(false, true), tick)
	case heldStatesMsg:
		if msg.gen != m.heldGen {
			return m, nil // a clearHeld (ctrl+r, filter switch) fired since this lookup was sent
		}
		if msg.err != nil {
			slog.Debug("held-state lookup failed", "err", msg.err)
		}
		m.applyHeldStates(msg.states)
		m.rowGen++
		m.repaintActive()
		return m, nil
	case fetchFailedMsg:
		m.noteFresh(msg.seq)
		if m.mode == "run" {
			if msg.mode != "" {
				return m, nil // wrong board entirely
			}
			cmd := m.hint("Background fetch failed: " + msg.err.Error())
			return m, cmd
		}
		if msg.mode != "" && msg.mode != m.mode {
			return m, nil // wrong board entirely
		}
		if msg.filter != "" && msg.filter != m.filter {
			return m, nil // a background prewarm failed; the current view is unaffected
		}
		m.refreshing = false
		if msg.replace {
			// The launch or switch replace failed, so nothing will land to release the pin.
			m.cursorPinnedTop = false
		}
		if gh.IssuesDisabled(msg.err) {
			// Not an error: this repo tracks issues elsewhere. Show an empty board.
			m.loaded = true
			m.emptyNotice = "Issues are disabled for this repository."
			m.renderList() // repaint the viewport; the m.err path skips it via board()
			return m, nil
		}
		failure := msg.err
		var cmd tea.Cmd
		if until, limited := gh.RateLimitRetry(msg.err, m.rateLimitedUntil(), m.clock()); limited {
			if !until.Equal(m.rateUntil) {
				cmd = rateRetryTick(until)
			}
			m.rateUntil = until
			if msg.filter != "" {
				failure = errors.New(rateLimitText(until))
			}
		}
		if msg.filter == "" {
			m.err = msg.err
			return m, cmd
		}
		if m.section.Len() == 0 && !m.hydratePeek() {
			m.err = failure
			return m, cmd
		}
		m.err, m.fetchErr, m.loaded = nil, msg.err, true
		return m, cmd
	case rateRetryMsg:
		if !msg.until.Equal(m.rateUntil) {
			return m, nil // a later backoff superseded this one
		}
		m.rateUntil = time.Time{}
		return m, m.backgroundRefresh()
	case membersFetchedMsg:
		if m.cache != nil {
			m.cache.Set(membersKey(msg.repo), msg.raw)
		}
		if msg.repo != m.membersRepo {
			return m, nil // the list was switched to another repo while this was in flight
		}
		m.members = msg.users
		m.membersErr = nil
		if m.showPicker {
			m.pick.cands = msg.users
		}
		return m, nil
	case membersFailedMsg:
		if msg.repo == m.membersRepo {
			m.membersErr = msg.err
		}
		return m, nil
	case detailFailedMsg:
		if m.detailErr == nil {
			m.detailErr = map[gh.PRRef]error{}
		}
		for _, r := range msg.refs {
			m.detailErr[r] = msg.err
		}
		m.repaintActive() // paint the failure beside the detail that is missing
		return m, nil
	case viewerFetchedMsg:
		m.viewerLogin = msg.login
		if m.cache != nil {
			if raw, err := json.Marshal(msg.login); err == nil {
				m.cache.Set(viewerKey(), raw)
			}
		}
		if m.sectionsDefault() && m.noRepo() {
			if m.loaded {
				// The cross rows already live in m.crossPRs; regroup them under the viewer.
				m.setSections(nil, nil, nil, m.viewerLogin)
			}
		} else if m.sectionsDefault() {
			rev, _ := m.cachedPRs(searchFor("pr", m.state, reviewBody), defaultLimit)
			revd, _ := m.cachedPRs(searchFor("pr", m.state, reviewedBody), defaultLimit)
			open, ok := m.cachedPRs("is:open", openListLimit)
			if ok {
				m.setSections(rev, revd, open, m.viewerLogin)
			}
		}
		if m.issueSectionsDefault() {
			assignedF, authoredF, wideF := issueSectionFilters()
			assigned, _ := m.cachedIssues(assignedF, issueListLimit)
			authored, _ := m.cachedIssues(authoredF, issueListLimit)
			wide, ok := m.cachedIssues(wideF, issueListLimit)
			if ok {
				m.setIssueSections(assigned, authored, wide, m.viewerLogin)
			}
		}
		m.repaintActive() // the re-partition above moved rows; match the cursor focus and selection bars to it
		return m, nil
	case prDetailMsg:
		m.detail[msg.ref] = msg.detail
		delete(m.detailErr, msg.ref)
		m.fresh[msg.ref] = true
		if m.cache != nil && msg.raw != nil {
			m.cache.Set(detailKey(msg.ref.Repo, msg.ref.Number), msg.raw)
		}
		m.repaintActive() // fold the fresh detail into the active view without losing place
		return m, nil
	case detailsBatchMsg:
		for r, d := range msg.details {
			m.detail[r] = d
			delete(m.detailErr, r)
			// GitHub computes mergeability lazily, so a settle refetch can read a
			// stale state; keep it unfresh (and drop the older disk entry) for one retry.
			if m.settling[r] {
				delete(m.settling, r)
				switch d.MergeStateStatus {
				case "UNKNOWN", "", "UNSTABLE":
					if m.cache != nil {
						m.cache.Invalidate(detailKey(r.Repo, r.Number))
					}
					continue
				}
			}
			m.fresh[r] = true
			if m.cache != nil {
				if raw := msg.raws[r]; raw != nil {
					m.cache.Set(detailKey(r.Repo, r.Number), raw)
				}
			}
		}
		m.repaintActive()
		return m, nil
	case logFetchedMsg:
		if !m.logView || msg.job != m.logJobID || msg.all != m.logShowAll {
			return m, nil // stale: view closed or variant switched
		}
		m.logLoading = false
		if msg.err != nil {
			m.logErr = msg.err
			m.setLogContent()
			return m, nil
		}
		m.logErr = nil
		steps := parseJobLog(msg.raw, !msg.all)
		m.logCache[logCacheKey(msg.job, msg.all)] = steps
		m.setLogSteps(steps)
		return m, nil
	case issueDetailMsg:
		m.issueDetail[msg.number] = msg.detail
		delete(m.detailErr, m.launchRef(msg.number))
		m.issueFresh[msg.number] = true
		if m.cache != nil && msg.raw != nil {
			m.cache.Set(issueDetailKey(m.repo, msg.number), msg.raw)
		}
		m.renderList()
		return m, nil
	case detailDebounceMsg:
		if msg.seq != m.detailSeq {
			return m, nil
		}
		return m, m.warmDetailCmd()
	case omniDebounceMsg:
		if msg.seq != m.omniSeq || !m.filtering {
			return m, nil // superseded by a later keystroke, or already committed
		}
		return m, m.switchToFilter() // SWR: hydrate cached instant, fetch to reconcile
	case fetchSkippedMsg:
		// Current view served from a fresh cache: no fetch ran, so settle the
		// state the hydrated rows were painted under and warm detail/poll. The
		// fresh cache stands in for the live load, so the cursor anchors from here.
		m.refreshing = false
		m.loaded = true
		m.cursorPinnedTop = false
		return m, tea.Batch(m.warmDetailCmd(), m.reviewedDetailCmd(), m.maybeStartPoll())
	case spinnerTickMsg:
		if !m.refreshing && !m.actionRunning() && !m.logLoading && !m.switchChecking {
			m.spinning = false // fetch/action settled; let the loop die
			return m, nil
		}
		m.spinning = true
		m.spinnerFrame++
		if m.logView && m.logLoading {
			m.setLogContent() // advance the spinner frame in the log body
		}
		return m, spinnerTick()
	case checksPollMsg:
		if msg.gen != m.pollGen {
			return m, nil
		}
		if !m.anyChecksRunning() {
			m.polling = false
			return m, nil
		}
		if m.pollBusy() {
			return m, m.checksPollTick() // skip this beat, keep the loop alive
		}
		if m.pollQuietBeats >= pollIdleBeats {
			// Idle: keep ticking so a key resumes us, but skip the fetch. The loop no
			// longer self-retires while paused — anyChecksRunning() only goes false via
			// a fetch that lands — so it re-arms until a backgroundRefresh settles it.
			return m, m.checksPollTick()
		}
		if m.rateLimited() {
			return m, m.checksPollTick()
		}
		m.pollQuietBeats++
		return m, tea.Batch(m.pollChecksCmd(), m.checksPollTick())
	case checksFetchedMsg:
		ps, ok := m.section.(*PRSection)
		if !ok {
			return m, nil
		}
		// No reschedule: the tick armed alongside this fetch is still in flight, and
		// it retires the loop itself once nothing is pending.
		refetch := m.applyRollups(ps, func() { ps.ApplyChecks(msg.checks) })
		if msg.err != nil {
			return m, tea.Batch(m.hint("Checks: "+msg.err.Error()), refetch)
		}
		return m, refetch
	case themePollMsg:
		// This is the only tick that runs for the whole session, so the header's
		// budget countdown rides it rather than arming a second one-second loop.
		if m.rateSource != nil {
			if s, ok := m.rateSource.RateLimit(); ok {
				m.rate = s
			}
		}
		// The expanded body is stored viewport content, so a running check's
		// elapsed time only advances if this beat re-renders it. The side preview
		// is rebuilt every View and needs nothing.
		if m.expanded && !m.logView && (m.expandedTab == tabOverview || m.expandedTab == tabChecks) && m.focusedHasTimedPending() {
			m.reflowExpanded()
		}
		// A live run's elapsed time lives in the cached row text, so it advances
		// only if this beat re-renders the list.
		if rs, ok := m.section.(*RunSection); ok && !m.logView && rs.anyLive() {
			m.rowGen++
			m.renderList()
		}
		mod, err := themestate.ModTime(themestate.Path())
		if err != nil || mod.Equal(msg.lastMod) {
			return m, themeWatchTick(msg.lastMod) // gone or unchanged: keep watching
		}
		m.themeModTime = mod
		if mode := themestate.Detect(); mode != m.themeMode {
			m.themeMode = mode
			applyTheme(themeFor(mode))
			preview.SetMode(mode)
			switch {
			case m.logView:
				m.setLogContent() // re-tint the log under the new theme
			case m.expanded:
				m.reflowExpanded()
			default:
				m.renderList()
			}
		}
		return m, themeWatchTick(mod)
	case switchPreflightMsg:
		m.switchChecking = false
		if msg.notice != "" {
			m.switchNotice = msg.notice
			return m, nil
		}
		for _, argv := range msg.queue {
			m.queueExit(msg.key, argv)
		}
		m.writeRemote(msg.remote)
		if msg.exitsTUI {
			return m, tea.Quit
		}
		return m, nil
	case actionDoneMsg:
		// Before the status guard: a merge that landed after its status was
		// replaced and cleared still merged, and still needs reconciling.
		m.markSessionMerged(msg.merged)
		for _, p := range msg.merged {
			delete(m.fresh, p.Ref()) // force the detail/summary to revalidate
		}
		// m.actionStatus may belong to another action by now, so a merge's
		// reconcile is keyed off the result.
		refetch := len(msg.merged) > 0
		if msg.stackMerge {
			// Before the status guard too: a settle landing on a nil status must
			// still free the run, or every later S press is silently ignored.
			m.stackMerge = nil
		}
		if msg.cascade {
			// Other actions (rerun-failed, cleanup-branch, native clipboard copy)
			// stay reachable mid-cascade and emit this same message; clearing
			// m.cascade on their settle would strand the run with every later
			// beat hitting the nil-guard.
			m.cascade = nil
		}
		if msg.stat == nil {
			if len(msg.merged) > 0 || len(msg.partial) > 0 {
				return m, m.backgroundRefresh()
			}
			return m, nil
		}
		// Scope the error to the status line rather than m.err, which blanks the board.
		stat := msg.stat
		stat.settled = true
		stat.err = msg.err
		if msg.ok != "" {
			stat.ok = msg.ok
		}
		if msg.fail != "" {
			stat.fail = msg.fail
		}
		var cmds []tea.Cmd
		// A superseded status is never displayed again, so it is owed no dwell timer.
		if m.actionStatus == stat {
			cmds = append(cmds, clearStatusCmd(stat))
		}
		if msg.err == nil {
			m.applyOptimisticAction(stat)
		}
		if msg.err == nil && stat.refresh {
			for _, r := range stat.refs {
				delete(m.fresh, r) // force the detail/summary to revalidate
			}
			refetch = true
		}
		if msg.err != nil && (stat.native == "merge-squash" || stat.native == "merge-stack") {
			for _, r := range stat.refs {
				delete(m.fresh, r)
			}
			cmds = append(cmds, m.batchDetailCmd(stat.refs))
		}
		if msg.err != nil && stat.native == "merge-stack" {
			// A poll that ran out of budget may still land server-side; the list
			// refresh is what shows the layers merged once it does.
			refetch = true
		}
		if msg.err == nil && stat.rerunCI {
			stamp := time.Now()
			for _, r := range stat.refs {
				m.ciRerun[r] = stamp
			}
			cmds = append(cmds, m.delayedRefreshCmd())
		}
		// A partial cascade still landed merge commits and re-triggered CI on the
		// links that succeeded, even though the run as a whole failed — those
		// rows need the same invalidation an all-success settle would give them.
		if msg.err != nil && len(msg.partial) > 0 {
			for _, r := range msg.partial {
				delete(m.fresh, r) // force the detail/summary to revalidate
			}
			refetch = true
		}
		if refetch {
			cmds = append(cmds, m.backgroundRefresh())
		}
		if msg.err != nil && len(msg.partial) > 0 && msg.rerunCI {
			merged := make(map[gh.PRRef]bool, len(msg.merged))
			for _, p := range msg.merged {
				merged[p.Ref()] = true
			}
			stamp := time.Now()
			var stamped bool
			for _, r := range msg.partial {
				if merged[r] {
					continue // already landed as a merge above; not a CI re-trigger
				}
				m.ciRerun[r] = stamp
				stamped = true
			}
			if stamped {
				cmds = append(cmds, m.delayedRefreshCmd())
			}
		}
		return m, tea.Batch(cmds...)
	case cascadeUpdatedMsg:
		if m.cascade == nil {
			return m, nil // a beat already in flight when the settle cleared the run
		}
		return m, m.cascadeDispatch(m.cascade.onUpdated(msg.err))
	case cascadeProbeMsg:
		if m.cascade == nil || (msg.seq != 0 && msg.seq != m.cascade.probeSeq) {
			return m, nil
		}
		return m, m.cascadeProbeNow()
	case cascadeProbedMsg:
		if m.cascade == nil {
			return m, nil
		}
		r := m.cascade
		if msg.seq != 0 && msg.seq != r.probeSeq {
			return m, nil
		}
		r.probeInflight = false
		var mergeable, mss string
		if msg.err == nil && msg.ok {
			// Take the probe verbatim, UNKNOWN included — do NOT run this through
			// mergeState. mergeState prefers a resolved cached value over an
			// unresolved one, which is backwards for a live probe: it would keep
			// the plan-time snapshot's (commonly already-resolved) Mergeable and
			// only take MergeStateStatus from the fresh read, so a snapshot of
			// (MERGEABLE, BEHIND) reads as "settled" on the very first beat and
			// the wait this whole mechanism exists for never happens.
			mergeable, mss = msg.detail.Mergeable, msg.detail.MergeStateStatus
			if !msg.forged {
				m.detail[msg.ref] = msg.detail
				delete(m.detailErr, msg.ref) // a live probe is a successful detail load
				m.fresh[msg.ref] = true
				if m.cache != nil && msg.raw != nil {
					m.cache.Set(detailKey(msg.ref.Repo, msg.ref.Number), msg.raw)
				}
			}
		}
		again := r.probeAgain
		step := r.onProbed(mergeable, mss, msg.err)
		next := m.cascadeDispatch(step)
		if step == cascadeProbe && again {
			return m, tea.Batch(next, m.cascadeProbeNow())
		}
		return m, next
	case stackPlanLoadedMsg:
		if msg.seq != m.stackLoadSeq {
			return m, nil
		}
		load := m.stackLoad
		m.stackLoad = nil
		if msg.err != nil {
			return m, m.settleStackLoad(load, msg.err.Error())
		}
		// A plan landing over another surface or a live cascade is dropped rather
		// than stacking a second prompt on it, or opening one away from the board
		// it was asked on. So is one landing after any later key: the prompt would
		// open under the user's typing, and a stray y would confirm it unread.
		if m.pending != nil || m.cascade != nil || msg.keys != m.keyPresses || m.showPicker || m.showActions || m.showLegend || m.logView || m.expanded || m.filtering || m.mode != "pr" {
			return m, m.settleStackLoad(load, fmt.Sprintf("Stack merge cancelled — press %s again", msg.a.Key))
		}
		if m.actionStatus == load {
			m.actionStatus = nil
		}
		a := msg.a
		m.pending = &a
		m.pendingTargets = nil
		m.pendingCascade = nil
		m.pendingStackMerge = msg.plan
		return m, nil
	case stackMergeSubmittedMsg:
		if m.stackMerge == nil || msg.id != m.stackMerge.id {
			return m, nil // a beat from a run that already settled
		}
		return m, m.stackMergeDispatch(m.stackMerge.onSubmitted(msg.res, msg.err))
	case stackMergeProbeMsg:
		if m.stackMerge == nil || msg.id != m.stackMerge.id {
			return m, nil
		}
		return m, m.stackMergeProbeCmd()
	case stackMergePolledMsg:
		if m.stackMerge == nil || msg.id != m.stackMerge.id {
			return m, nil
		}
		return m, m.stackMergeDispatch(m.stackMerge.onPolled(msg.res, msg.err))
	case actionClearMsg:
		if msg.stat != nil && m.actionStatus == msg.stat && m.actionStatus.settled {
			m.actionStatus = nil
		}
		return m, nil
	case watchEventMsg:
		return m, m.handleWatchEvent(msg.ev)
	case watchChecksMsg:
		return m, m.handleWatchChecks(msg)
	case prRefreshedMsg:
		return m, m.handlePRRefreshed(msg)
	case watchRetryMsg:
		if !m.onBoard(msg.ref) {
			return m, nil
		}
		return m, m.startWatchRead(msg.ref, msg.kind)
	case watchStateDoneMsg:
		var zero gh.PRRef
		delete(m.watchInflight, zero)
		if _, queued := m.watchDirty[zero]; queued {
			delete(m.watchDirty, zero)
			return m, m.startStateRefresh()
		}
		return m, nil
	case delayedRefreshMsg, ciRerunSweepMsg:
		return m, m.backgroundRefresh()
	case tea.WindowSizeMsg:
		m.termW, m.termH = msg.Width, msg.Height
		m.width, m.height = msg.Width, msg.Height
		if m.outerFrame {
			m.width = max(1, msg.Width-2)
			m.height = max(1, msg.Height-2)
		}
		m.filterInput.SetWidth(m.filterInputWidth()) // keep the box's own View() from wrapping open
		m.repaintActive()                            // reflow whichever view owns the viewport to the new size
		return m, nil
	case tea.KeyMsg:
		m.pollQuietBeats = 0 // any handled key resumes a paused checks poll
		m.keyPresses++
		m.lastKeyAt = m.clock()
		if msg.String() == "ctrl+c" {
			return m, tea.Quit // hard quit, ahead of every overlay that would read it as input
		}
		if m.switchNotice != "" {
			m.switchNotice = ""
			return m, nil
		}
		if m.logView {
			return m.updateLogView(msg)
		}
		if m.expanded {
			return m.updateExpanded(msg)
		}
		if m.pending != nil {
			if msg.String() == "y" {
				return m, m.confirmAnswer(true)
			}
			return m, m.confirmAnswer(false)
		}
		if m.filtering {
			if m.mode != "pr" {
				// Issue board: plain local fuzzy filter, untouched by the omni
				// server-qualifier machinery.
				switch msg.String() {
				case "esc", "enter":
					m.filtering = false
					m.filterInput.Blur() // keep the query applied so actions work on the filtered set
					return m, nil
				}
				var cmd tea.Cmd
				m.filterInput, cmd = m.filterInput.Update(msg)
				m.sel.clear() // editing the query reorders the shown set
				m.applyFilter()
				if m.mode == "run" {
					m.detailSeq++ // the cursor row changed; polling is deferred while filtering
					return m, tea.Batch(cmd, m.debounceDetailCmd())
				}
				return m, cmd
			}
			switch msg.String() {
			case "esc":
				m.filtering = false
				m.filterInput.Blur() // keep the query applied so actions work on the filtered set
				m.revealCursorRepo()
				if m.omniServer != "" {
					return m, m.switchToFilter() // reconcile in case the debounce never fired
				}
				return m, nil
			case "tab":
				if sug := m.omniSuggestions(); len(sug) > 0 {
					m.completeOmniAt(sug[m.omniSuggestCursor].Login)
					m.omniSuggestCursor = 0
					m.applyFilter()
					return m, m.omniServerCmd()
				}
				return m, nil // no suggestion active: tab is unbound in omni mode
			case "enter":
				// Always commits, dropdown or not: a completed @login still matches
				// itself, so accepting a suggestion here would trap the user.
				m.filtering = false
				m.filterInput.Blur()
				m.revealCursorRepo()
				if m.omniServer != "" {
					return m, m.switchToFilter() // committed a server query: reconcile now, in case the debounce never fired
				}
				return m, nil // bare-text/empty commit: rows already local, no refetch
			case "up", "down", "ctrl+n", "ctrl+p", "pgup", "pgdown":
				if sug := m.omniSuggestions(); len(sug) > 0 && (msg.String() == "up" || msg.String() == "down") {
					m.omniSuggestCursor = max(0, min(m.omniSuggestCursor+cursorDelta(msg.String()), min(len(sug), omniSuggestDropdownRows)-1))
					return m, nil
				}
				m.moveCursor(cursorDelta(msg.String())) // pass through to the list
				m.detailSeq++
				return m, m.debounceDetailCmd()
			case "backspace":
				if m.filterInput.Value() == "" {
					m.filtering = false
					m.filterInput.Blur()
					return m, nil
				}
			}
			var cmd tea.Cmd
			m.filterInput, cmd = m.filterInput.Update(msg)
			m.omniSuggestCursor = 0 // the edit reshapes the @-partial; re-narrow from the top
			m.sel.clear()
			m.applyFilter() // bare text: instant, local
			return m, tea.Batch(cmd, m.omniServerCmd())
		}
		if m.showPicker {
			switch msg.String() {
			case "esc":
				m.showPicker = false
				return m, nil
			case "enter":
				m.showPicker = false
				return m, m.confirmPicker()
			case "space":
				m.pick.toggleCursor()
				return m, nil
			case "up", "ctrl+p":
				if m.pick.cursor > 0 {
					m.pick.cursor--
				}
				return m, nil
			case "down", "ctrl+n":
				if m.pick.cursor < len(m.pick.visible())-1 {
					m.pick.cursor++
				}
				return m, nil
			default:
				var cmd tea.Cmd
				m.pick.filter, cmd = m.pick.filter.Update(msg)
				m.pick.cursor = 0
				return m, cmd
			}
		}
		if m.showActions {
			switch msg.String() {
			case "esc":
				m.showActions = false
				m.actionFilter.SetValue("")
				m.actionFilter.Blur()
				m.actionCursor = 0
				return m, nil
			case "enter":
				acts := filterActions(m.actions, m.actionFilter.Value())
				m.showActions = false
				m.actionFilter.Blur()
				m.actionFilter.SetValue("")
				i := m.actionCursor
				m.actionCursor = 0
				if i >= 0 && i < len(acts) {
					a := acts[i]
					if a.Scope == "per-selected" {
						return m, m.startBulk(a)
					}
					if a.Confirm {
						m.pending = &a
						m.pendingCascade = nil // this path never builds a cascade plan
						m.pendingStackMerge = nil
						return m, nil
					}
					return m, m.runAction(a)
				}
				return m, nil
			case "up", "ctrl+k":
				if m.actionCursor > 0 {
					m.actionCursor--
				}
				return m, nil
			case "down", "ctrl+j":
				if m.actionCursor < len(filterActions(m.actions, m.actionFilter.Value()))-1 {
					m.actionCursor++
				}
				return m, nil
			}
			var cmd tea.Cmd
			m.actionFilter, cmd = m.actionFilter.Update(msg)
			m.actionCursor = 0
			return m, cmd
		}
		if m.showLegend {
			switch msg.String() {
			case "esc", "?", "f1":
				m.showLegend = false
				m.legendQuery = ""
			case "backspace":
				if r := []rune(m.legendQuery); len(r) > 0 {
					m.legendQuery = string(r[:len(r)-1])
				}
			default:
				if s := msg.String(); len(s) == 1 {
					m.legendQuery += s
				}
			}
			return m, nil
		}
		// After every other surface's own key handling: a report waiting behind an
		// opened prompt/picker/menu must not steal the key that surface expects.
		if len(m.cascadeReport) > 0 {
			m.cascadeReport = nil
			return m, nil
		}
		switch msg.String() {
		case "a":
			if repo, stop := m.foldStop(); stop {
				return m.stopHint(repo)
			}
			m.showActions = true
			return m, m.actionFilter.Focus()
		case "e":
			if m.mode != "pr" {
				return m.prOnly("Folding", "e")
			}
			if ps, ok := m.section.(*PRSection); !ok || !ps.repoGrouped() {
				return m.statusHint("Repo groups only fold on the default board")
			}
			if ps, _ := m.section.(*PRSection); m.cursor >= 0 && m.cursor < ps.Len() && ps.repoAt(m.cursor) == ps.launch {
				return m.statusHint(ps.launch + " stays expanded")
			}
			m.toggleFold()
			return m, nil
		case "s":
			if m.noRepo() {
				return m.statusHint("merged and closed need " + noRepoHint)
			}
			if m.mode == "run" {
				cmd := m.cycleRunState()
				return m, cmd
			}
			m.state = nextState(m.state, statesFor(m.mode))
			body := m.body
			if m.mode == "pr" && m.omniServer != "" {
				body = m.omniServer // a committed omni qualifier lives here, not in m.body
			}
			m.filter = searchFor(m.mode, m.state, body)
			return m, m.switchToFilter()
		case "tab", "shift+tab":
			if m.noRepo() {
				return m.statusHint("Issues and Runs need " + noRepoHint)
			}
			if msg.String() == "tab" {
				return m, m.cycleBoard(1)
			}
			return m, m.cycleBoard(-1)
		case "ctrl+r", "f5":
			// A refresh the user asked for by name: held rows go once its result
			// lands. Every other refresh (post-action, CI poll) keeps them.
			return m, m.refreshCmd(true)
		case "ctrl+e":
			m.panelUnfolded = !m.panelUnfolded
			m.repaintActive() // the list's height moves with the panel's rows
			return m, nil
		case "z":
			m.previewMax = !m.previewMax
			return m, nil
		case "alt+j":
			m.previewScrollBy(1)
			return m, nil
		case "alt+k":
			m.previewScrollBy(-1)
			return m, nil
		case "D":
			if m.mode != "pr" {
				return m.prOnly("Hiding drafts", "D")
			}
			m.hideDrafts = !m.hideDrafts
			if ps, ok := m.section.(*PRSection); ok {
				ps.SetHideDrafts(m.hideDrafts)
			}
			m.sel.clear() // the shown set changes; stale indexes would point elsewhere
			m.applyFilter()
			return m, nil
		case "g":
			if m.mode != "pr" {
				return m.prOnly("Grouping", "g")
			}
			if m.noRepo() {
				return m.statusHint("Grouping by author needs " + noRepoHint)
			}
			if !m.sectionsDefault() {
				return m.statusHint("Already grouped by author in this view")
			}
			m.byAuthor = !m.byAuthor
			if ps, ok := m.section.(*PRSection); ok {
				num, order := m.cursorAnchor() // anchor even a pinned row 0: the user chose this repaint
				selNums, wasHeld := m.selectedRows()
				ps.SetByAuthor(m.byAuthor)
				m.applyFilter()
				m.restoreCursor(num, order)
				m.restoreSelection(selNums, wasHeld)
				m.repaintActive() // applyFilter rendered before the cursor and marks moved
				if ps.forceFlat {
					return m.statusHint("Grouping applies once the search is cleared")
				}
			}
			return m, nil
		case "R":
			if m.mode != "pr" {
				return m.prOnly("Assigning reviewers", "R")
			}
			if repo, stop := m.foldStop(); stop {
				return m.stopHint(repo)
			}
			if _, ok := m.cursorVars(); ok {
				if ps, ok := m.section.(*PRSection); ok {
					if err := m.mutable(ps.prAt(m.cursor)); err != nil {
						m.actionStatus = &actionStat{fail: err.Error(), err: err, settled: true}
						return m, clearStatusCmd(m.actionStatus)
					}
				}
				return m, m.openPicker("reviewer")
			}
			return m, nil
		case "/":
			m.filtering = true
			cmds := []tea.Cmd{m.filterInput.Focus()}
			if m.mode == "pr" && !m.noRepo() {
				m.switchMembers(m.repo) // @-completion names the launch repo's users
				if m.members == nil {
					cmds = append(cmds, m.fetchMembersCmd(m.repo))
				}
			}
			return m, tea.Batch(cmds...)
		case "?", "f1":
			m.showLegend = true
			return m, nil
		case "esc":
			if m.filterInput.Value() == "" {
				return m, tea.Quit
			}
			m.filterInput.SetValue("")
			m.omniHinted = ""
			m.sel.clear()
			anchor, order := m.cursorAnchor()
			m.revealCursorRepo()
			if m.mode == "pr" && m.omniServer != "" {
				m.omniServer = ""
				m.omniSuggestCursor = 0
				m.filter = searchFor("pr", m.state, "")
				return m, m.switchToFilter() // restore the sections default
			}
			m.applyFilter()
			m.restoreCursor(anchor, order)
			m.repaintActive()
			if m.mode == "run" {
				m.detailSeq++
				return m, m.debounceDetailCmd()
			}
			return m, nil
		case "q":
			return m, tea.Quit
		case "space":
			if m.mode == "run" {
				return m.statusHint("Runs can't be multi-selected")
			}
			if repo, stop := m.foldStop(); stop {
				return m.stopHint(repo)
			}
			m.sel.toggle(m.cursor)
			m.renderList()
			return m, nil
		case "V":
			if m.mode == "run" {
				return m.statusHint("Runs can't be multi-selected")
			}
			if repo, stop := m.foldStop(); stop {
				return m.stopHint(repo)
			}
			m.advanceSelection()
			m.renderList()
			return m, nil
		case "p":
			if m.mode != "pr" {
				return m, nil // the fold is only read by the PR Overview timeline
			}
			if repo, stop := m.foldStop(); stop {
				return m.stopHint(repo)
			}
			m.previewExpanded = !m.previewExpanded
			m.detailSeq++
			return m, m.debounceDetailCmd()
		case "down", "j", "ctrl+j":
			m.stepCursor(1)
			m.detailSeq++
			return m, m.debounceDetailCmd()
		case "up", "k", "ctrl+k":
			m.stepCursor(-1)
			m.detailSeq++
			return m, m.debounceDetailCmd()
		case "right", "l":
			if m.mode == "run" {
				m.moveRunJobFocus(1)
				return m, nil
			}
			if m.mode != "pr" {
				return m, nil // tabs/expanded view are PR-only in v1
			}
			if repo, hdr := m.headerRepo(); hdr {
				// The expanded tabs belong to a PR, and expandedTab outlives the
				// cursor, so a header must not move it.
				return m.stopHint(repo)
			}
			if m.layout().ShowSide {
				m.expandedTab = (m.expandedTab + 1) % len(expandedTabs)
				m.checkCursor = 0
				return m, nil
			}
			m.enterExpanded() // narrow: no pane, open full-screen tabs
			m.detailSeq++
			return m, m.debounceDetailCmd()
		case "left", "h":
			if m.mode == "run" {
				m.moveRunJobFocus(-1)
				return m, nil
			}
			if m.mode != "pr" || !m.layout().ShowSide {
				return m, nil
			}
			if repo, hdr := m.headerRepo(); hdr {
				return m.stopHint(repo)
			}
			m.expandedTab = (m.expandedTab + len(expandedTabs) - 1) % len(expandedTabs)
			m.checkCursor = 0
			return m, nil
		case "1", "2", "3", "4", "5", "6":
			if m.mode != "pr" || !m.layout().ShowSide {
				return m, nil
			}
			if repo, hdr := m.headerRepo(); hdr {
				return m.stopHint(repo)
			}
			m.expandedTab = int(msg.String()[0] - '1')
			m.checkCursor = 0
			return m, nil
		default:
			if a, ok := m.actions[msg.String()]; ok {
				if repo, hdr := m.headerRepo(); hdr {
					if msg.String() == "enter" {
						if ps, ok := m.section.(*PRSection); ok && ps.isFoldStop(m.cursor) {
							m.toggleFold() // a folded group is revealed before it is switched to
							return m, nil
						}
						return m, m.switchRepoSession(repo)
					}
					if msg.String() == "r" {
						return m, m.headerRefreshCmd()
					}
					return m.statusHint(m.headerHint(repo))
				}
				if a.Scope == "per-selected" {
					return m, m.startBulk(a)
				}
				if a.Confirm {
					m.pending = &a
					m.pendingCascade = nil // this path never builds a cascade plan
					m.pendingStackMerge = nil
					return m, nil
				}
				cmd := m.runAction(a) // openJobLog mutates m; read it after the call
				return m, cmd
			}
			if m.mode != "pr" {
				if a, ok := action.DefaultPRActions()[msg.String()]; ok {
					return m.prOnly(a.Label, a.Key)
				}
			}
		}
	}
	return m, nil
}

// prOnly surfaces a PR-only key pressed on the issue board as a transient
// status instead of a silent no-op. An in-flight action keeps its badge.
func (m Model) prOnly(label, key string) (tea.Model, tea.Cmd) {
	return m.statusHint(fmt.Sprintf("%s is PR-only (%s)", label, key))
}

// foldStop reports whether the cursor sits on a group header with no PR behind
// it — a folded group's stop, or an unfolded header the cursor moved onto — and
// that group's repo. Every PR-only key guards on it.
func (m *Model) foldStop() (repo string, ok bool) { return m.headerRepo() }

// headerRepo reports the repo whose group header the cursor is on, either a
// folded group's stop or the first row of an unfolded group while header focus
// is on it. The focus is tied to the index it was earned on, so a cursor move
// that skips the clears (a restore, a jump) drops it rather than re-arming it.
func (m *Model) headerRepo() (repo string, ok bool) {
	ps, isPR := m.section.(*PRSection)
	if !isPR || m.mode != "pr" || m.cursor < 0 || m.cursor >= ps.Len() {
		return "", false
	}
	if ps.isFoldStop(m.cursor) {
		return ps.repoAt(m.cursor), true
	}
	if m.hdrRepo == "" || m.hdrAt != m.cursor || ps.isFolded(m.hdrRepo) || ps.repoAt(m.cursor) != m.hdrRepo {
		return "", false
	}
	i, found := ps.firstRowIndex(m.hdrRepo)
	return m.hdrRepo, found && i == m.cursor
}

// headerHint is the answer to a PR-only key pressed on a group header.
func (m Model) headerHint(repo string) string {
	if ps, ok := m.section.(*PRSection); ok && ps.isFolded(repo) {
		return "unfold " + repo + " with e first"
	}
	return repo + " header: pick a PR first"
}

// headerKeys is what a focused group header answers to: the worktree switch (or
// the unfold of a folded group) and the fold, which the launch group never has.
func (m Model) headerKeys(repo string) (enter, fold string) {
	ps, ok := m.section.(*PRSection)
	switch {
	case ok && ps.isFolded(repo):
		return "unfold", "unfold"
	case ok && repo == ps.launch:
		return "session", ""
	default:
		return "session", "fold"
	}
}

// stopHint is the answer to a row key pressed on a group header.
func (m Model) stopHint(repo string) (tea.Model, tea.Cmd) {
	return m.statusHint(m.headerHint(repo))
}

// toggleFold folds or unfolds the cursor's repo group. Folding drops that
// repo's selected rows (they leave the shown set); the cursor lands on the
// group's stop when folding and on its first row when unfolding.
func (m *Model) toggleFold() {
	ps, ok := m.section.(*PRSection)
	if !ok || !ps.repoGrouped() || m.cursor < 0 || m.cursor >= ps.Len() {
		return
	}
	repo := ps.repoAt(m.cursor)
	m.hdrRepo = "" // the shown set is about to change; focus belongs to no row
	if repo == ps.launch {
		return
	}
	fold := !ps.isFolded(repo)
	m.repoFold[repo] = fold
	refs, wasHeld := m.selectedRows()
	refs = slices.DeleteFunc(refs, func(r gh.PRRef) bool { return r.Repo == repo })
	m.applyFilter()
	m.restoreSelection(refs, wasHeld)
	if i, found := ps.stopIndex(repo); fold && found {
		m.cursor = i
	} else if i, found := ps.firstRowIndex(repo); !fold && found {
		m.cursor = i
	}
	m.repaintActive() // the cursor and marks moved after applyFilter rendered
}

// revealCursorRepo unfolds the repo of the row under the cursor, so a board
// that regroups after a filter keeps the matched row visible.
func (m *Model) revealCursorRepo() {
	ps, ok := m.section.(*PRSection)
	if !ok || m.mode != "pr" || m.cursor < 0 || m.cursor >= ps.Len() || ps.isFoldStop(m.cursor) {
		return
	}
	if repo := ps.repoAt(m.cursor); ps.isFolded(repo) {
		m.repoFold[repo] = false
	}
}

// statusHint shows msg as a transient status. An in-flight action keeps its badge.
func (m Model) statusHint(msg string) (tea.Model, tea.Cmd) {
	cmd := m.hint(msg)
	return m, cmd
}

// hint is statusHint for a caller already holding *Model.
func (m *Model) hint(msg string) tea.Cmd {
	if m.actionRunning() {
		return nil
	}
	m.actionStatus = &actionStat{err: errors.New(msg), fail: msg, settled: true}
	return clearStatusCmd(m.actionStatus)
}

func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.OnMouse = m.previewMouseHandler()
	return v
}

// previewMouseHandler translates wheel gestures over the rendered preview pane
// into the same message path used by the keyboard scroll bindings.
func (m Model) previewMouseHandler() func(tea.MouseMsg) tea.Cmd {
	x, y, w, h, ok := m.previewMouseBounds()
	if !ok {
		return nil
	}
	return func(msg tea.MouseMsg) tea.Cmd {
		wheel, ok := msg.(tea.MouseWheelMsg)
		if !ok {
			return nil
		}
		mouse := wheel.Mouse()
		if mouse.X < x || mouse.X >= x+w || mouse.Y < y || mouse.Y >= y+h {
			return nil
		}
		var delta int
		switch mouse.Button {
		case tea.MouseWheelDown:
			delta = 1
		case tea.MouseWheelUp:
			delta = -1
		default:
			return nil
		}
		return func() tea.Msg { return previewMouseScrollMsg{delta: delta} }
	}
}

// previewMouseBounds reports the preview box's terminal-cell bounds when it is
// visible and unobscured. The outer frame shifts the inner board by one cell.
func (m Model) previewMouseBounds() (x, y, w, h int, ok bool) {
	if m.logView || m.expanded || m.pending != nil || m.showPicker || m.showLegend || m.showActions || len(m.cascadeReport) > 0 || m.omniSuggestDropdown() != "" || (m.err != nil && m.section.Len() == 0) {
		return 0, 0, 0, 0, false
	}
	l := m.layout()
	y = lipgloss.Height(m.header()) + 1
	switch {
	case m.previewMax:
		y += m.filterBarRows()
		w, h = m.width, m.previewHeight(l)
	case l.ShowSide:
		x, w, h = l.ListWidth+l.Gap, l.SideWidth, m.previewHeight(l)
	default:
		return 0, 0, 0, 0, false
	}
	if m.outerFrame && m.termW >= 4 && m.termH >= 4 {
		x++
		y++
	}
	return x, y, w, h, w > 0 && h > 0
}

// SetOuterFrame enables the float chrome: a mauve-titled rounded border around
// the whole app. Lazytmux sets PRDASH_FRAME=1 on the floating-pane bind.
func (m *Model) SetOuterFrame(on bool) { m.outerFrame = on }

func (m Model) render() string {
	body := m.renderInner()
	if !m.outerFrame || m.termW < 4 || m.termH < 4 {
		return body
	}
	return titledBoxTinted(body, m.termW, m.termH, "prdash", headerStyle)
}

func (m Model) renderInner() string {
	if m.switchNotice != "" {
		body := m.switchNotice
		if m.width > 0 && m.height > 0 {
			lines := strings.Split(body, "\n")
			for i, l := range lines {
				if strings.HasPrefix(l, "path: ") || strings.HasPrefix(l, "worktrunk remedy: ") {
					prefix, rest, _ := strings.Cut(l, ": ")
					lines[i] = prefix + ": " + truncateLeft(rest, max(1, m.width-len(prefix)-2))
				} else {
					lines[i] = truncate(l, m.width)
				}
			}
			body = clipLines(strings.Join(lines, "\n"), max(1, m.height-4))
		}
		block := lipgloss.JoinVertical(lipgloss.Left,
			headerStyle.Render("Cannot switch worktree"), "",
			failStyle.Render(body), "", dimStyle.Render("press any key to return"))
		if m.width > 0 && m.height > 0 {
			// The chrome around body (header/spacers/footer) is fixed-size and
			// was never clipped, so at m.height<=4 the block still overflows
			// even with body capped above. lipgloss.Place is a no-op past its
			// bounds, so clip the whole block here: ansi.Truncate per line (the
			// chrome is already styled; plain truncate would slice an escape
			// code), then clipLines for height.
			blockLines := strings.Split(block, "\n")
			for i, l := range blockLines {
				blockLines[i] = ansi.Truncate(l, m.width, "")
			}
			block = clipLines(strings.Join(blockLines, "\n"), m.height)
		}
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, block)
	}
	if m.logView {
		base := m.logViewRender()
		if m.showLegend {
			return overlayTop(base, renderLegendGroups("Log keys", m.logLegendGroups(), m.width, m.height), m.width, m.height)
		}
		return base
	}
	if m.expanded {
		base := m.expandedView()
		if m.showLegend {
			return overlayTop(base, renderLegendGroups("Keys", m.expandedLegendGroups(), m.width, m.height), m.width, m.height)
		}
		return base
	}
	// Overlays float over the live board so the layout stays put behind them.
	board := m.board()
	if dd := m.omniSuggestDropdown(); dd != "" {
		return overlayAt(board, dd, 0, m.omniDropdownY(), m.width, m.height)
	}
	switch {
	case m.pending != nil:
		return overlayTop(board, m.confirmPanel(), m.width, m.height)
	case m.showPicker:
		return overlayTop(board, m.pickerView(), m.width, m.height)
	case m.showLegend:
		return overlayTop(board, m.legendView(), m.width, m.height)
	case m.showActions:
		return overlayTop(board, m.actionsPanel(), m.width, m.height)
	// Last: a report the user hasn't dismissed yet must never cover a surface
	// they deliberately opened.
	case len(m.cascadeReport) > 0:
		return overlayTop(board, m.cascadePanel(), m.width, m.height)
	}
	return board
}

// contentWidth is the width of the filter bar and the list column below it: the
// bar belongs to that column, and the preview beside it spans the bar's rows.
// Zoom is the exception — no list column, so the bar sits over the full-width
// preview.
func (m Model) contentWidth() int {
	if m.previewMax {
		return m.width
	}
	return m.layout().ListWidth
}

// filterInputWidth is the textinput's own width budget: the box interior
// minus the leading search glyph, its separator, the input's prompt, and
// (conservatively, since it's shown for any non-empty query) the match-count
// segment. Without this, bubbles renders the whole value unbounded and
// filterBar's lipgloss.Width word-wraps it open past three rows.
func (m Model) filterInputWidth() int {
	inner := max(1, m.contentWidth()-4)
	reserved := lipgloss.Width(filterGlyph) + 1 + lipgloss.Width(m.filterInput.Prompt)
	if total := len(m.section.Haystacks()); total > 0 {
		reserved += lipgloss.Width(fmt.Sprintf("%d→%d", total, total)) // total→total upper-bounds the real total→shown width
	}
	return max(1, inner-reserved)
}

// filterBar renders the omni-filter as a bordered box. It is three rows in every
// state — the primary surface should not change height as it gains and loses
// focus, and filterBarRows measures off this render so contentHeight follows.
func (m Model) filterBar() string {
	barW := m.contentWidth()
	inner := max(1, barW-4) // border (2) + one cell of padding each side

	var body string
	switch {
	case m.filtering:
		body = m.filterInput.View()
	case m.filterInput.Value() != "":
		tail := "  esc clears"
		if server, _ := parseOmni(m.filterInput.Value()); m.noRepo() && server != "" {
			tail = "  qualifiers need a repo · esc clears"
		}
		body = accentStyle.Render(truncate(m.filterInput.Value(), inner)) +
			dimStyle.Render(tail)
	case m.mode == "run":
		body = dimStyle.Render("filter — branch: · workflow: · event: · @actor · text")
	case m.noRepo():
		body = dimStyle.Render("filter — text")
	default:
		body = dimStyle.Render("filter — @user · is: · text")
	}
	body = accentStyle.Render(filterGlyph) + " " + body

	// body is already styled, so clamping it must use ansi.Truncate, not
	// truncate — that walks runes and would slice an ANSI escape. This is the
	// hard guarantee behind the three-row invariant: filterInputWidth bounds
	// the common case, but this clamp holds even when it's stale or unset
	// (e.g. a model built without ever seeing a WindowSizeMsg).
	body = ansi.Truncate(body, inner, "")

	// The match count is the lowest-priority element and drops first. Len() is
	// post-filter (SetShown narrows it) and Haystacks() covers the whole set, so
	// the pair is total→shown without storing anything on the model.
	if m.filterInput.Value() != "" {
		total, shown := len(m.section.Haystacks()), m.section.Len()
		count := dimStyle.Render(fmt.Sprintf("%d→%d", total, shown))
		if pad := inner - lipgloss.Width(body) - lipgloss.Width(count); pad > 0 {
			body += strings.Repeat(" ", pad) + count
		}
	}
	// lipgloss's Width + MaxWidth clamp the final line safely; body is already
	// bounded to inner above so this can't trigger a word-wrap.
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(theme.Rule)).
		Width(barW).
		MaxWidth(barW).
		Padding(0, 1).
		Render(body)
}

// filterBarRows is the row-height of filterBar() in its current state, measured
// off the render so contentHeight can't drift from it.
func (m Model) filterBarRows() int {
	return lipgloss.Height(m.filterBar())
}

// board renders the full PR board — the base layer under any overlay. The
// empty/loading state paints inside the boxed chrome (via the list viewport)
// so the layout stays solid while a fetch is in flight instead of collapsing
// to a bare line.
func (m Model) board() string {
	if m.err != nil && m.section.Len() == 0 {
		return m.header() + "\n\n" + failStyle.Render("  Error: "+m.err.Error()) + "\n" + m.statusBar()
	}
	l := m.layout()
	// The filter bar is stacked by renderMain/renderDocked — it lives in the
	// list column, not across the frame.
	if m.previewMax {
		return m.header() + "\n" + m.renderMain() // zoom fills the frame; action folded into the title
	}
	if l.ShowSide && l.ShowPanel {
		return m.header() + "\n" + m.renderDocked(l)
	}
	if !l.ShowFooter {
		// Small window: the footer's key hints are dropped (press ? for them), but
		// the filter bar stays — it's the primary surface, not chrome.
		return m.header() + "\n" + m.renderMain()
	}
	foot := m.statusBar()
	if l.ShowPanel {
		// Past listInnerMax the list column is capped and the surplus is right
		// margin, so a full-width panel would overhang it.
		foot = m.keysActionsPanel(l.ListWidth)
	}
	return m.header() + "\n" + m.renderMain() + "\n" + foot
}

// confirmQuestion is the y/n prompt text for the pending action. A single target
// the viewer didn't author names its author (so an accidental keystroke on
// someone else's PR is obvious); a bulk fan-out shows the count.
func (m Model) confirmQuestion() string {
	if m.pendingStackMerge != nil {
		return m.pendingStackMerge.question()
	}
	if m.pendingCascade.cascades() {
		return fmt.Sprintf("Update branch for %d PRs in stack?", m.pendingCascade.count())
	}
	a := m.pending
	if a == nil {
		return ""
	}
	if a.Scope != "per-selected" {
		n, branch := 0, ""
		if v, ok := m.cursorVars(); ok {
			n, branch = v.Number, v.HeadRefName
		}
		// A force-delete prompt has to say what it deletes; a PR number alone
		// doesn't identify the branch about to go.
		if a.Command.Builtin == "cleanup-branch" && branch != "" {
			return fmt.Sprintf("%s %s (#%d)?", a.Label, branch, n)
		}
		return fmt.Sprintf("%s #%d?", a.Label, n)
	}
	targets := m.pendingTargets
	if len(targets) == 0 {
		return fmt.Sprintf("%s?", a.Label)
	}
	dependabot := a.Command.Native == "update-branch" && m.pendingDependabot(targets)
	if len(targets) > 1 {
		if dependabot {
			return fmt.Sprintf("%s for %d PRs (includes Dependabot — breaks its rebasing)?", a.Label, len(targets))
		}
		return fmt.Sprintf("%s for %d PRs?", a.Label, len(targets))
	}
	r := targets[0]
	if dependabot {
		return fmt.Sprintf("%s #%d (Dependabot — breaks its rebasing; d rebases instead)?", a.Label, r.Number)
	}
	if author, ok := m.authorOfRef(r); ok && a.ConfirmOthers && author != "" && author != m.viewerLogin {
		return fmt.Sprintf("%s #%d by %s?", a.Label, r.Number, author)
	}
	return fmt.Sprintf("%s #%d?", a.Label, r.Number)
}

// pendingDependabot reports whether any pending target is a Dependabot PR.
func (m Model) pendingDependabot(targets []gh.PRRef) bool {
	for _, r := range targets {
		if author, ok := m.authorOfRef(r); ok && gh.IsDependabot(author) {
			return true
		}
	}
	return false
}

// authorOfRef returns the author of the shown row r; ok is false once that row
// has left the section.
func (m Model) authorOfRef(r gh.PRRef) (author string, ok bool) {
	i, shown := m.shownRefs()[r]
	if !shown {
		return "", false
	}
	return m.section.VarsAt(i).Author, true
}

// confirmPanel is the y/n dialog for a pending action.
func (m Model) confirmPanel() string {
	q := m.confirmQuestion()
	hint := accentStyle.Render("y") + statusBarStyle.Render(" confirm   ") +
		accentStyle.Render("n") + statusBarStyle.Render(" cancel")
	// A stack merge names every layer, so the question can outgrow the
	// terminal: the box is capped to it and the question wraps inside.
	w := min(max(lipgloss.Width(q)+6, 34), max(4, m.width))
	body := titleStyle.Render(ansi.Wrap(q, max(1, w-4), "")) + "\n\n" + ansi.Truncate(hint, max(1, w-2), "")
	return titledBox(body, w, lipgloss.Height(body)+2, "Confirm")
}

// actionsPanel is the floating action menu.
func (m Model) actionsPanel() string {
	acts := filterActions(m.actions, m.actionFilter.Value())
	var b strings.Builder
	b.WriteString(m.actionFilter.View() + "\n")
	for i, a := range acts {
		cursor := "  "
		line := fmt.Sprintf("%-6s %s", a.Key, a.Label)
		if i == m.actionCursor {
			cursor = accentStyle.Render("▸ ")
			line = accentStyle.Render(line)
		} else {
			line = statusBarStyle.Render(line)
		}
		b.WriteString(cursor + line + "\n")
	}
	// Height keys off the full action count, not the filtered one, so the pane
	// stays a constant size as you type instead of shrinking per keystroke.
	return titledBox(strings.TrimRight(b.String(), "\n"), 40, len(m.actions)+3, "Actions")
}

// statusDwell is how long a settled action badge stays up.
var statusDwell = 3 * time.Second

// clearStatusCmd wipes stat after its dwell time, if it is still the status shown.
func clearStatusCmd(stat *actionStat) tea.Cmd {
	return tea.Tick(statusDwell, func(time.Time) tea.Msg { return actionClearMsg{stat: stat} })
}

// prGlyph / issueGlyph mark each board. Set to your Nerd Font's glyphs.
var (
	prGlyph    = "\uf407" // nerd: nf-oct-git_pull_request
	issueGlyph = "\uf41b" // nerd: nf-oct-issue_opened
)

// modeGlyph returns the board's marker glyph.
func modeGlyph(mode string) string {
	switch mode {
	case "issue":
		return issueGlyph
	case "run":
		return runGlyph
	}
	return prGlyph
}

// accentFor is the per-board accent: mauve for PRs, teal for Issues, blue for
// Runs. Used for the active header segment and the list/preview box titles so
// each board reads as a distinct color at a glance.
func accentFor(mode string) lipgloss.Style {
	switch mode {
	case "issue":
		return issueAccentStyle
	case "run":
		return runAccentStyle
	}
	return accentStyle
}

// modeSegments renders the "PRs │ Issues │ Runs" board switch: each segment
// carries its board glyph, and the active one is lit in that board's accent color.
func modeSegments(active string) string {
	return boardSegments(active, false, false)
}

// modeSegmentsCompact is modeSegments with the inactive boards reduced to their
// glyph, for a header too narrow to fit all three names beside the repo.
func modeSegmentsCompact(active string) string {
	return boardSegments(active, true, false)
}

// boardSegments renders every board, or only PRs when noRepo: Issues and Runs
// are repo-scoped.
func boardSegments(active string, compact, noRepo bool) string {
	seg := func(name, mode string) string {
		if mode == active {
			return accentFor(mode).Bold(true).Render(modeGlyph(mode) + " " + name)
		}
		if compact {
			return dimStyle.Render(modeGlyph(mode))
		}
		return dimStyle.Render(modeGlyph(mode) + " " + name)
	}
	if noRepo {
		return seg("PRs", "pr")
	}
	sep := dimStyle.Render(" │ ")
	return seg("PRs", "pr") + sep + seg("Issues", "issue") + sep + seg("Runs", "run")
}

// minRepoCells is the least repo name worth showing — roughly "…/short-name".
// Below it the header sheds the spinner instead of shaving the name further.
const minRepoCells = 12

// header is the global top line: repo · board segments · (spinner) · (badge) ·
// (selection). The current view (preset/state/count) lives on the list title.
func (m Model) header() string {
	boards := "  " + boardSegments(m.mode, false, m.noRepo())
	sel := ""
	if n := m.sel.count(); n > 0 {
		sel = "  " + selMarkStyle.Render(fmt.Sprintf("%d selected", n))
	}
	spin := ""
	if m.refreshing {
		frame := spinnerFrames[m.spinnerFrame%len(spinnerFrames)]
		spin = dimStyle.Render(" · ") + refreshStyle.Render(frame+" refreshing")
	}
	// org/repo is unbounded and can run past 50 cells, so it takes what the
	// fixed segments leave, keeping its tail — the half that identifies it.
	// Under minRepoCells the inactive board names collapse to glyphs first, then
	// the spinner yields: transient chrome, where the repo is identity.
	// While rows are stale, the marker's room comes off the repo's budget so a
	// long name can't push it off the line; the retry time is reserved too
	// unless that would squeeze the repo below minRepoCells.
	staleMin := m.staleMin(true)
	budget := func(spin string) int {
		return m.width - lipgloss.Width(boards) - lipgloss.Width(sel) - lipgloss.Width(spin) - 2 - staleMin
	}
	if budget("") < minRepoCells {
		boards = "  " + boardSegments(m.mode, true, m.noRepo())
	}
	if budget("") < minRepoCells {
		staleMin = m.staleMin(false)
	}
	if budget(spin) < minRepoCells {
		spin = ""
	}
	repo := truncateLeft(m.repoLabel(), budget(spin))
	h := headerStyle.Render("  "+repo) + boards + spin
	h += m.statusBadge(m.width - lipgloss.Width(h) - lipgloss.Width(sel) - staleMin)
	h += sel
	h += m.staleSegment(m.width - lipgloss.Width(h))
	// Last, right-aligned, and out of whatever the badge and selection count left
	// over: the API budget is the header's lowest-priority element and the first
	// to go when the terminal narrows.
	if seg := rateSegment(m.rate, time.Now(), m.width-lipgloss.Width(h)-rateGap); seg != "" {
		h += strings.Repeat(" ", m.width-lipgloss.Width(h)-lipgloss.Width(seg)) + seg
	}
	return h
}

func rateLimitText(until time.Time) string {
	return "rate limited, retrying at " + until.Format("15:04")
}

// staleMin is the room the stale marker needs: the bare marker, or with
// retry set the compact retry form too. It is 0 when no fetch has failed.
func (m Model) staleMin(retry bool) int {
	if m.fetchErr == nil {
		return 0
	}
	if retry && m.rateLimited() {
		return lipgloss.Width("  " + m.staleRetryText())
	}
	return lipgloss.Width("  " + warnGlyph + " stale")
}

func (m Model) staleRetryText() string {
	return warnGlyph + " stale · retry " + m.rateUntil.Format("15:04")
}

// staleSegment warns that the rows shown predate a failed fetch, on the one
// header line: it is clipped to avail, never wrapped. Under a rate limit the
// retry time outranks the long reason, so it is the last thing to be cut.
func (m Model) staleSegment(avail int) string {
	if m.fetchErr == nil || avail < 3 {
		return ""
	}
	w := avail - 2
	bare := warnGlyph + " stale"
	full := bare + " · " + strings.Join(strings.Fields(m.fetchErr.Error()), " ")
	if m.rateLimited() {
		full = bare + " · " + rateLimitText(m.rateUntil)
		if retry := m.staleRetryText(); lipgloss.Width(full) > w && lipgloss.Width(retry) <= w {
			full = retry
		}
	}
	// A cut at exactly the bare width would eat the marker's last letter for the ellipsis.
	if w <= lipgloss.Width(bare) {
		full = bare
	}
	return "  " + failStyle.Render(truncate(full, w))
}

// statusBadge renders the transient inline-action badge (spinner while running,
// ✓/✗ once settled), or "" when idle. Shared by the list header and the
// expanded view, which otherwise wouldn't surface a rerun's outcome. avail is
// the caller's remaining line budget; a failed single-target batch surfaces
// the underlying error verbatim (runBulkNative), which can be an arbitrarily
// long network/GraphQL message, so the fail text is clamped to fit.
func (m Model) statusBadge(avail int) string {
	s := m.actionStatus
	if s == nil {
		return ""
	}
	if avail < 6 {
		return "" // not even the bare glyph fits without overflowing the line
	}
	// 6 = the "  " prefix (2) + badgeBase's Padding(0, 1) (2) + the glyph and
	// its space (2), all fixed cells around the truncated text within avail.
	switch {
	case !s.settled:
		spin := spinnerFrames[m.spinnerFrame%len(spinnerFrames)]
		return "  " + runBadgeStyle.Render(spin+" "+truncate(s.run+"…", avail-6))
	case s.err != nil:
		return "  " + failBadgeStyle.Render("✗ "+truncate(s.fail, avail-6))
	default:
		return "  " + passBadgeStyle.Render("✓ "+truncate(s.ok, avail-6))
	}
}

// titleGlyph is the list-title marker: the terminal-state glyph for merged/closed
// PRs, else the board glyph. Issues have no merged state, so they always use theirs.
func (m Model) titleGlyph() string {
	switch m.mode {
	case "issue":
		return issueGlyph
	case "run":
		return runGlyph
	}
	switch m.state {
	case "merged":
		return mergedGlyph
	case "closed":
		return closedGlyph
	default:
		return prGlyph
	}
}

// listTitle is the list pane's border title — the current view: state glyph +
// label (the active omni query, else "all") + state + shown count.
func (m Model) listTitle() string {
	label := "all"
	if m.mode == "pr" && m.omniServer != "" { // omni is PR-only; the issue board's / is local fuzzy
		label = m.omniServer
	}
	if m.mode == "run" {
		label = "runs"
	}
	return fmt.Sprintf("%s %s · %s · %d", m.titleGlyph(), label, m.state, m.section.Len())
}

// sectionsDefault reports whether the board is the empty-default open PR view —
// the sole state that shows the Review/Mine/Others sections. Any active server
// qualifier or a non-open state drops to the flat setPRs path.
func (m Model) sectionsDefault() bool {
	return m.mode == "pr" && m.state == "open" && m.omniServer == ""
}

// issueSectionsDefault reports whether the issue board is the empty-default
// open view — the sole state that shows the Mine/Others sections. The mode
// term is load-bearing: the launch prewarm lands while the user is still on
// the PR board, and this reading false is what keeps that handler cache-only.
func (m Model) issueSectionsDefault() bool {
	return m.mode == "issue" && m.state == "open"
}

// cursorCard is the triage card for the focused PR, when its detail is cached.
func (m Model) cursorCard() (triage.Card, bool) {
	ps, ok := m.section.(*PRSection)
	if !ok || m.section.Len() == 0 {
		return triage.Card{}, false
	}
	d, cached := m.detail[ps.refAt(m.cursor)]
	if !cached {
		return triage.Card{}, false
	}
	return triage.Compute(ps.prAt(m.cursor), d, m.viewerLogin, ps.stackParentNumber(m.cursor)), true
}

// legendView is the ?-toggled glyph + key reference, as a centered modal. It
// lists every board-view key; expanded-view keys live in that view's own footer.
// legendGroup is one titled, column-aligned section of the legend (glyphs are
// modeled as keyHint{key, label, style?} entries so they share the same gridHints
// alignment as real key bindings).
type legendGroup struct {
	title string
	hints []keyHint
}

// glyphPanes is the left modal pane: one group per gutter column, in the order
// renderItemRow draws them, then the whole-row cues. Splitting per column is
// what makes the board's two silent encodings legible — a glyph's meaning
// depends on which column it sits in (red ✗ is a failed check in `status` and
// changes requested in `review`) and on its hue (red vs yellow warnGlyph). A
// single flat list can express neither.
//
// Issue rows draw an empty gutter (IssueSection.RenderRow passes "" for ci,
// review and auto), so in issue mode none of these columns describe anything
// that appears and only the row cues survive.
func (m Model) glyphPanes() []legendGroup {
	// The bar is gutter column 0, so it is a column group like the rest — and
	// keeping it apart from the word-keyed cues below matters for more than
	// tidiness: gridHints pads every key in a group to the widest, so a
	// one-cell glyph filed beside "faint row" renders with an eight-space gap.
	//
	// Selection and focus share that one cell and selection wins it, so a
	// selected row cannot also show the focus bar — say so, rather than let a
	// reader conclude the focus was lost.
	bar := legendGroup{"bar", []keyHint{
		{key: focusBarGlyph, label: "focus", style: &focusBarStyle},
		{key: selBarGlyph, label: "selected (hides focus)", style: &selMarkStyle},
	}}
	if m.mode == "run" {
		// Multi-select is off on this board, so the shared bar group's
		// "selected" line would describe a state that cannot occur.
		return []legendGroup{
			{"bar", []keyHint{{key: focusBarGlyph, label: "focus", style: &focusBarStyle}}},
			{"status", []keyHint{
				{key: ciRunningGlyph, label: "running", style: &pendStyle},
				{key: runQueuedGlyph, label: "queued", style: &pendStyle},
				{key: "✓", label: "success", style: &passStyle},
				{key: "✗", label: "failed", style: &failStyle},
				{key: runCancelledGlyph, label: "cancelled", style: &dimStyle},
				{key: "·", label: "skipped", style: &dimStyle},
			}},
			{"row", []keyHint{
				{key: "time", label: "elapsed while running, else age", style: &dimStyle},
				heldHint("ended"),
			}},
		}
	}
	if m.mode != "pr" {
		return []legendGroup{bar, {"row", []keyHint{
			{key: "age", label: "last update", style: &dimStyle},
			heldHint("closed"),
		}}}
	}
	row := legendGroup{"row", []keyHint{
		{key: "faint row", label: "draft", style: &dimStyle},
		heldHint("merged"),
		{key: "age", label: "last update; merged/closed age from landing", style: &dimStyle},
	}}
	return []legendGroup{
		bar,
		// Draft and the terminal states are cell-1 overrides, not markers of their
		// own: PRSection.RenderRow replaces the CI glyph with them, which is why
		// they belong to `status` rather than to a general marker list.
		{"status", []keyHint{
			{key: "✓", label: "checks passing", style: &passStyle},
			{key: "✗", label: "checks failed", style: &failStyle},
			{key: ciRunningGlyph, label: "checks running", style: &pendStyle},
			{key: "·", label: "no checks", style: &dimStyle},
			{key: draftGlyph, label: "draft", style: &dimStyle},
			{key: mergedGlyph, label: "merged", style: &mergedStyle},
			{key: closedGlyph, label: "closed", style: &dimStyle},
		}},
		{"review", []keyHint{
			{key: reviewApprovedGlyph, label: "approved", style: &passStyle},
			{key: "●", label: "review required", style: &pendStyle},
			{key: "✗", label: "changes requested", style: &failStyle},
			{key: reviewCommentedGlyph, label: "commented by me", style: &pendStyle},
			{key: "·", label: "no decision yet", style: &dimStyle},
		}},
		{"auto", []keyHint{
			{key: autoMergeGlyphRune, label: "auto-merge armed", style: &mergedStyle},
		}},
		// Each flag names its remedy, not just its state: the column exists to
		// prompt an action, and "conflict" alone is what sent a reader here.
		{"flag", []keyHint{
			{key: warnGlyph, label: "conflicts with base → resolve in a worktree (↵)", style: &failStyle},
			{key: warnGlyph, label: "behind base → u update", style: &pendStyle},
		}},
		{"stack", []keyHint{
			{key: stackRootGlyph, label: "stack root", style: &dimStyle},
			{key: stackMidGlyph + " " + stackLastGlyph, label: "stacked on the row above", style: &dimStyle},
			{key: stackRootGlyph + "+N", label: "members hidden by the filter", style: &dimStyle},
		}},
		row,
	}
}

// heldHint is the legend's held-row entry, keyed by an example tag the board
// can actually show (issues close, they never merge).
func heldHint(example string) keyHint {
	return keyHint{key: example, label: "dim: gone from refresh; ctrl+r clears", style: &dimStyle}
}

// keyPanes is the right modal pane: what the operator can press, as against the
// left pane's what the row is telling them.
func (m Model) keyPanes() []legendGroup {
	refresh := []keyHint{{"ctrl+r", "refresh", nil}}
	if m.mode == "pr" {
		refresh = []keyHint{{"ctrl+r / F5", "refresh all", nil}, {"r", "refresh repo (on header)", nil}}
	}
	palette := legendGroup{"", slices.Concat([]keyHint{{"a", "actions", nil}, {"ctrl+e", "actions panel", nil}}, refresh,
		[]keyHint{{"? / F1", "legend", nil}, {"q", "quit", nil}})}
	if m.mode == "run" {
		return []legendGroup{
			{"navigation", []keyHint{{"↑↓/jk", "move", nil}, {"←→/hl", "job", nil}, {"⇥", "PRs/Issues/Runs", nil}}},
			{"filters", []keyHint{{"/", "filter (branch:, workflow:, event:, @actor, text)", nil}, {"s", "state", nil}}},
			{"view", []keyHint{{"z", "maximize", nil}, {"alt+j/k", "scroll", nil}}},
			{"actions", []keyHint{{"↵", "logs", nil}, {"r", "rerun failed", nil}, {"o", "open", nil}, {"Y", "url", nil}, {"b", "branch", nil}}},
			palette,
		}
	}
	var groups []legendGroup

	nav := []keyHint{{"↑↓/jk", "move", nil}}
	if m.mode == "pr" {
		nav = append(nav, keyHint{"→/l", "expand", nil}, keyHint{"e", "fold repo group", nil})
	}
	if !m.noRepo() {
		nav = append(nav, keyHint{"⇥", "PRs/Issues/Runs", nil})
	}
	nav = append(nav, keyHint{"space", "select", nil}, keyHint{"V", "cluster", nil})
	groups = append(groups, legendGroup{"navigation", nav})

	filterLabel := "filter (@user, is:, text)"
	if m.noRepo() {
		filterLabel = "filter (text)"
	}
	filters := []keyHint{{"/", filterLabel, nil}}
	if !m.noRepo() {
		filters = append(filters, keyHint{"s", "state", nil})
	}
	if m.mode == "pr" {
		filters = append(filters, keyHint{"R", "reviewers", nil}, keyHint{"D", "drafts", nil})
		if !m.noRepo() {
			filters = append(filters, keyHint{"g", "group by author", nil})
		}
	}
	groups = append(groups, legendGroup{"filters", filters})

	view := []keyHint{}
	if m.mode == "pr" {
		view = append(view, keyHint{"p", "all comments", nil}) // only the PR preview renders the timeline p unfolds
		if m.layout().ShowSide {
			view = append(view, keyHint{"h/l", "switch tab", nil}, keyHint{"1-6", "jump tab", nil})
		}
	}
	view = append(view, keyHint{"z", "maximize", nil}, keyHint{"alt+j/k", "scroll", nil})
	groups = append(groups, legendGroup{"view", view})

	actions := []keyHint{
		{"↵", "worktree", nil}, {"W", "bulk", nil}, {"y", "#", nil}, {"Y", "url", nil}, {"b", "branch", nil}, {"o", "open", nil},
	}
	if m.mode == "pr" {
		actions = append(actions, keyHint{"O", "issue", nil}, keyHint{"m", "merge", nil}, keyHint{"S", "stack merge", nil}, keyHint{"r", "rerun", nil},
			keyHint{"u", "update", nil}, keyHint{"d", "dependabot rebase", nil}, keyHint{"x", "dependabot recreate", nil}, keyHint{"M", "ready", nil}, keyHint{"L", "approve", nil},
			keyHint{"X", "cleanup branch", nil})
	}
	groups = append(groups, legendGroup{"actions", actions})

	groups = append(groups, palette)
	return groups
}

// legendGroups is both panes as one list, in reading order — the single-column
// form used when filtering, in issue mode, and on a terminal too narrow to
// split. It is also the surface the glyph tests assert completeness against.
func (m Model) legendGroups() []legendGroup {
	glyphs := m.glyphPanes()
	return append(glyphs[:len(glyphs):len(glyphs)], m.keyPanes()...)
}

// renderLegendGroups lays out grouped keyHints as a titled, column-aligned
// float: each group gets its own gridHints-aligned block (so a wide glyph
// column doesn't force every key elsewhere to the same gutter width), wrapped
// in a titledBox clamped to the terminal size. Below titledBox's own 4x2
// floor the box can exceed a terminal that's smaller still, but every call
// site composites through overlayTop, whose canvas crops any overflow.
func renderLegendGroups(title string, groups []legendGroup, termW, termH int) string {
	lines := legendBlock(groups, max(20, termW-4))
	body := strings.Join(lines, "\n")
	w := min(lipgloss.Width(body)+4, termW)
	h := min(len(lines)+2, max(2, termH))
	return titledBox(body, w, h, title)
}

// legendBlock is the group stack both legend forms are built from: a blank line
// between groups, an optional header, then the group's own gridHints-aligned
// packing at width w.
func legendBlock(groups []legendGroup, w int) []string {
	var lines []string
	for i, g := range groups {
		if i > 0 {
			lines = append(lines, "")
		}
		if g.title != "" {
			lines = append(lines, panelHeader(g.title))
		}
		lines = append(lines, gridHints(g.hints, w, true)...)
	}
	return lines
}

// legendView is the ?-toggled glyph + key reference, as a centered modal. It
// lists every board-view key; expanded-view keys live in that view's own
// legend (see expandedLegendView/logLegendView).
// Three cases take the single-column form. A filtered legend is a handful of
// hints, where two panes of two entries would be absurd and every empty-pane
// case would exist for that path alone. Issue mode has an empty gutter, so the
// left pane would be the row cues alone against the full key list. And a narrow
// terminal cannot give both panes their widest cell.
func (m Model) legendView() string {
	if m.legendQuery != "" {
		q := strings.ToLower(m.legendQuery)
		var filtered []legendGroup
		for _, g := range m.legendGroups() {
			var hints []keyHint
			for _, h := range g.hints {
				if strings.Contains(strings.ToLower(h.key+" "+h.label), q) {
					hints = append(hints, h)
				}
			}
			if len(hints) > 0 {
				filtered = append(filtered, legendGroup{g.title, hints})
			}
		}
		return renderLegendGroups("Legend: "+m.legendQuery, filtered, m.width, m.height)
	}
	// listInnerMax, not a legend-specific cap: past it a wider window only
	// stretches the box, and no pane gains a grid column until far beyond it.
	innerW := min(m.width-4, listInnerMax)
	left, right := m.glyphPanes(), m.keyPanes()
	if m.mode != "pr" || !legendSplits(left, right, innerW) {
		return renderLegendGroups("Legend", m.legendGroups(), m.width, m.height)
	}
	return renderLegendPanes("Legend", left, right, legendExampleRow(innerW, m.mode), innerW, m.height)
}

// legendExampleRow is the specimen above the panes: one board row carrying a
// glyph in every gutter column at once, so the column blocks below are read
// against a live example rather than an invented column index.
//
// Drawn by renderItemRow, not hand-assembled, so it cannot drift from the
// grammar it documents. Focused is load-bearing rather than decorative — the
// leftmost cell stays blank unless a row is focused or selected, so without it
// the focus bar is never demonstrated. Held is deliberately left off: its tag
// shares the title budget with the stack-missing marker, and crowding both
// teaches nothing the row block does not already say.
func legendExampleRow(w int, mode string) string {
	o := RowOpts{Width: w, Focused: true, NumWidth: 5, TicketWidth: 7, AuthorWidth: 6, DiffWidth: 8}
	if mode != "pr" {
		return renderItemRow(o, issueAccentStyle, "#123", "example row", "", "you", "2h", "", "", "", "")
	}
	o.Tree, o.StackMissing, o.Flag = stackMidGlyph, stackRootGlyph+"+2", flagGlyph("", "DIRTY")
	return renderItemRow(o, accentStyle, "#123", "example row", "ENG-1", "you", "2h",
		diffstat(120, 8), ciGlyph("fail"), reviewDot("REVIEW_REQUIRED"), autoMergeGlyph(true))
}

// legendPaneSplit divides an interior into two panes and the 3-wide separator
// between them (space · rule · space).
func legendPaneSplit(innerW int) (leftW, rightW int) {
	const sepW = 3
	leftW = (innerW - sepW) / 2
	return leftW, innerW - sepW - leftW
}

// legendSplits reports whether the two-pane form fits: every group must pack
// without renderLegendPanes' Width().Render soft-wrapping its widest cell.
// Derived from the content rather than pinned to a width constant, so adding a
// longer hint moves the threshold instead of silently producing a wrapped cell.
func legendSplits(left, right []legendGroup, innerW int) bool {
	lw, rw := legendPaneSplit(innerW)
	fits := func(groups []legendGroup, w int) bool {
		if w < 1 {
			return false
		}
		for _, g := range groups {
			if gridLayout(g.hints, w, true).cellW-hintGutter > w {
				return false
			}
		}
		return true
	}
	return fits(left, lw) && fits(right, rw)
}

// renderLegendPanes is the board legend's two-pane form: the example row across
// the top, then "what the row is telling you" beside "what you can press".
func renderLegendPanes(title string, left, right []legendGroup, example string, innerW, termH int) string {
	lw, rw := legendPaneSplit(innerW)
	col := func(groups []legendGroup, w int) string {
		return lipgloss.NewStyle().Width(w).Render(strings.Join(legendBlock(groups, w), "\n"))
	}
	l, r := col(left, lw), col(right, rw)
	// Each separator line carries its own padding: wrapping the whole multi-line
	// rule in " "+…+" " pads only the first and last rows, jagging the divider
	// and the right border. Same reasoning as panelBody.
	sepLine := " " + sepStyle.Render("│") + " "
	sep := strings.TrimSuffix(strings.Repeat(sepLine+"\n", max(lipgloss.Height(l), lipgloss.Height(r))), "\n")
	body := example + "\n\n" + lipgloss.JoinHorizontal(lipgloss.Top, l, sep, r)
	return titledBox(body, innerW+2, min(lipgloss.Height(body)+2, max(2, termH)), title)
}

// actionOrder is the display order for the docked panel's actions section, so
// it doesn't jump around with Go's random map iteration.
var actionOrder = []string{"enter", "m", "S", "A", "r", "u", "d", "x", "M", "L", "W", "y", "Y", "b", "o", "O", "X"}

type keyHint struct {
	key, label string
	style      *lipgloss.Style // nil → accentStyle
}

func (h keyHint) renderKey() string {
	if h.style != nil {
		return h.style.Render(h.key)
	}
	return accentStyle.Render(h.key)
}

const hintGutter = 3

// hintCellWidth is the display width of the cell gridHints renders for h, given
// the key-column width keyW. Styles add only SGR sequences, which carry zero
// display width, so this is computed rather than measured — rendering the cell
// and passing it to lipgloss.Width would strip the ANSI Style.Render just added.
//
// The +1 is the leading space in statusBarStyle.Render(" "+h.label).
func hintCellWidth(h keyHint, keyW int) int {
	return max(keyW, lipgloss.Width(h.key)) + 1 + lipgloss.Width(h.label)
}

// gridGeom is a hint grid's geometry. cellW includes the gutter; cellWidths holds
// each hint's own unpadded width, in hints order.
type gridGeom struct {
	cols, cellW, keyW int
	cellWidths        []int
}

// gridLayout computes the geometry without building any strings, so gridHints and
// panelContentRows can share it.
func gridLayout(hints []keyHint, width int, alignKeys bool) gridGeom {
	g := gridGeom{cellWidths: make([]int, len(hints))}
	// alignKeys pads every key to the widest so the labels line up in a column.
	if alignKeys {
		for _, h := range hints {
			g.keyW = max(g.keyW, lipgloss.Width(h.key))
		}
	}
	for i, h := range hints {
		g.cellWidths[i] = hintCellWidth(h, g.keyW)
		g.cellW = max(g.cellW, g.cellWidths[i])
	}
	g.cellW += hintGutter
	g.cols = max(1, (width+hintGutter)/g.cellW)
	return g
}

// gridRows is how many rows gridHints emits for n hints packed cols wide — zero
// for no hints, matching gridHints' nil return.
func gridRows(n, cols int) int {
	if n == 0 {
		return 0
	}
	return (n + cols - 1) / cols
}

// gridHints lays hints into aligned columns: every cell is padded to the widest
// hint's width so columns line up vertically across rows (a greedy pack leaves
// a ragged, cramped-looking grid). Reflows to as many columns as fit in width.
func gridHints(hints []keyHint, width int, alignKeys bool) []string {
	if len(hints) == 0 {
		return nil
	}
	g := gridLayout(hints, width, alignKeys)
	cells := make([]string, len(hints))
	for i, h := range hints {
		key := h.renderKey()
		if pad := g.keyW - lipgloss.Width(h.key); pad > 0 {
			key += strings.Repeat(" ", pad)
		}
		cells[i] = key + statusBarStyle.Render(" "+h.label)
	}
	lines := make([]string, 0, gridRows(len(hints), g.cols))
	for i := 0; i < len(hints); i += g.cols {
		var b strings.Builder
		for j := i; j < i+g.cols && j < len(hints); j++ {
			b.WriteString(cells[j])
			if j < i+g.cols-1 && j < len(hints)-1 { // pad every cell but the row's last
				b.WriteString(strings.Repeat(" ", g.cellW-g.cellWidths[j]))
			}
		}
		lines = append(lines, b.String())
	}
	return lines
}

// panelHeader is a column heading: just the uppercase label — the box already
// frames the panel, so no trailing rule.
func panelHeader(label string) string {
	return sectionLabelStyle.Render(strings.ToUpper(label))
}

// panelMetaHints close the panel's grid. They are the only static keys that
// belong in it; the rest of the keymap is the legend's.
var panelMetaHints = []keyHint{{"?", "all keys", nil}, {"ctrl+e", "fold", nil}}

// panelHints is the panel's full grid: what the focused row can do, then the
// meta keys. One builder so the rendered grid and the reserved height are
// measured against the same cells.
func panelHints(acts []keyHint) []keyHint {
	hints := make([]keyHint, 0, len(acts)+len(panelMetaHints))
	hints = append(hints, acts...)
	return append(hints, panelMetaHints...)
}

// panelBody is the panel interior: one full-width, column-aligned grid of the
// available actions.
func panelBody(innerW int, acts []keyHint) string {
	return strings.Join(gridHints(panelHints(acts), innerW, true), "\n")
}

// panelContentRows is the actions grid's height at a given interior width.
// Reserved against the full PR action set — the widest labels and the most
// cells either board can show — so the panel keeps its height when batch mode
// hides the single-only actions or the shorter issue board takes over.
func panelContentRows(innerW int) int {
	hints := panelHints(defaultActionHints())
	return gridRows(len(hints), gridLayout(hints, innerW, true).cols)
}

// defaultActionHints is the action list computeLayout reserves space for,
// without needing a Model.
func defaultActionHints() []keyHint {
	acts := action.DefaultPRActions()
	hs := make([]keyHint, 0, len(actionOrder))
	for _, k := range actionOrder {
		if a, ok := acts[k]; ok {
			hs = append(hs, keyHint{a.Key, a.Label, nil})
		}
	}
	return hs
}

// panelRowsFor is the panel's outer height (border + tallest column) at a given
// interior width.
func panelRowsFor(innerW int) int {
	return panelContentRows(innerW) + 2
}

// batchCapable reports whether an action operates over the whole selection —
// the copy builtins and the per-selected worktree fan-out.
func batchCapable(a action.Action) bool {
	return a.Scope == "per-selected" || strings.HasPrefix(a.Command.Builtin, "copy-")
}

// actionHints is the actions shown in the panel, with a column header. With a
// selection active the panel enters batch mode: only batch-capable actions show
// (the single-only ones act on the cursor, not the selection, so they'd mislead).
func (m Model) actionHints() (label string, hints []keyHint) {
	if repo, hdr := m.headerRepo(); hdr {
		enter, fold := m.headerKeys(repo)
		hs := []keyHint{{"↵", enter, nil}}
		if fold != "" {
			// The panel's own ctrl+e cell is labelled "fold" (it folds the panel),
			// so this one names the object it folds.
			hs = append(hs, keyHint{"e", fold + " group", nil})
		}
		return repo + " header", append(hs, keyHint{"r", "refresh repo", nil})
	}
	batch := m.sel.count() > 0
	for _, k := range actionOrder {
		a, ok := m.actions[k]
		if !ok || (batch && !batchCapable(a)) {
			continue
		}
		hints = append(hints, keyHint{a.Key, m.resolvePRAction(a).Label, nil})
	}
	if batch {
		return fmt.Sprintf("batch · %d", m.sel.count()), hints
	}
	return "actions", hints
}

// keysActionsPanel is the unfolded footer: a bordered box of what the focused
// row can do right now, sized to the given outer width. Its title is the
// actions label, so batch mode announces itself on the border.
func (m Model) keysActionsPanel(w int) string {
	label, acts := m.actionHints()
	return titledBox(panelBody(w-2, acts), w, panelRowsFor(w-2), label)
}

// statusCell is one hint in the status bar, paired with the order it sheds in
// when the bar is wider than the terminal.
type statusCell struct {
	text string
	shed int
}

// Shed order for the status bar's optional hints, least load-bearing first —
// the bar's counterpart to the row's columnLadder. Every escape hatch stays at
// shedNever.
const (
	shedNever    = 0
	shedComments = 5 // a preview toggle, and only offered when the preview shows
	shedDrafts   = 4
	shedSelect   = 3 // batch work needs room to see the rows anyway
	shedExpand   = 2 // the arrow keys are guessable
	shedBoard    = 1
	shedRunExtra = 6 // r and o are also in the actions panel
)

// shedToFit drops the least load-bearing cells until the bar fits width. The
// bar's own hints run to ~95 cells while footerMinWidth is 70, so without this
// the line wraps and pushes the frame's last row off-screen.
func shedToFit(cells []statusCell, width int) []string {
	for barCellsWidth(cells) > width {
		worst := -1
		for i, c := range cells {
			if c.shed > shedNever && (worst < 0 || c.shed > cells[worst].shed) {
				worst = i
			}
		}
		if worst < 0 {
			break // only escape hatches left; a terminal this narrow gets the overrun
		}
		cells = append(cells[:worst], cells[worst+1:]...)
	}
	parts := make([]string, len(cells))
	for i, c := range cells {
		parts[i] = c.text
	}
	return parts
}

// barCellsWidth is the rendered width of the bar's hint row: the line's 2-cell
// indent plus every cell and the 2-cell gaps between them.
func barCellsWidth(cells []statusCell) int {
	w := 2
	for i, c := range cells {
		if i > 0 {
			w += 2
		}
		w += lipgloss.Width(c.text)
	}
	return w
}

// statusBar is the bottom keybinding line, in the lazytmux picker style:
// accent key + dim ":label", space-separated. It leads with the focused PR's
// recommended action, and a live toggle (drafts) highlights its label when
// active — the indication lives on the key itself, not as floating status text.
func (m Model) statusBar() string {
	hint := func(k, desc string) string {
		return accentStyle.Render(k) + statusBarStyle.Render(":"+desc)
	}
	keep := func(k, desc string) statusCell { return statusCell{hint(k, desc), shedNever} }

	// On a group header the bar carries that row's own keys and nothing that
	// operates on a PR.
	hdrRepo, hdr := m.headerRepo()
	cells := []statusCell{}
	if hdr {
		enter, fold := m.headerKeys(hdrRepo)
		cells = append(cells, keep("↵", enter))
		if fold != "" {
			cells = append(cells, keep("e", fold))
		}
		cells = append(cells, statusCell{hint("r", "refresh repo"), shedRunExtra}, keep("/", "find"))
	} else {
		if card, ok := m.cursorCard(); ok && card.ActionKey != "" {
			cells = append(cells, keep(card.ActionKey, card.ActionLabel))
		}
		enter := "worktree"
		if m.mode == "run" {
			enter = "logs"
		}
		cells = append(cells, keep("↵", enter), keep("a", "actions"))
		if !m.noRepo() {
			cells = append(cells, statusCell{hint("⇥", "PRs/Issues/Runs"), shedBoard})
		}
		if m.mode == "run" {
			cells = append(cells, statusCell{hint("r", "rerun"), shedRunExtra}, statusCell{hint("o", "open"), shedRunExtra})
		}
		if m.mode == "pr" {
			cells = append(cells, statusCell{hint("→", "expand"), shedExpand})
			if m.layout().ShowSide {
				// only unfolds the side preview's timeline
				cells = append(cells, statusCell{hint("p", "all comments"), shedComments})
			}
		}
		cells = append(cells, keep("/", "find"))
		if m.mode != "run" {
			cells = append(cells, statusCell{hint("space", "select"), shedSelect})
		}
		if m.mode == "pr" {
			drafts := draftTagStyle.Render("drafts") // peach while drafts are on the board
			if m.hideDrafts {
				drafts = statusBarStyle.Render("drafts") // dimmed once they're hidden
			}
			cells = append(cells, statusCell{accentStyle.Render("D") + statusBarStyle.Render(":") + drafts, shedDrafts})
		}
	}
	// ? never sheds: it is how you find whatever the bar just shed.
	cells = append(cells, keep("?", "keys"), keep("q", "quit"))

	parts := shedToFit(cells, m.width)
	// Below the preview threshold the branch has nowhere else to live, and it is
	// what the copy and worktree actions operate on.
	if !hdr && !m.layout().ShowSide {
		if v, ok := m.cursorVars(); ok && v.HeadRefName != "" {
			bar := strings.Join(parts, "  ")
			// 6 = the line's 2-cell indent, the 2-cell gap before this segment,
			// and the glyph plus its space, which render outside the budget.
			if room := m.width - lipgloss.Width(bar) - 6; room > 8 {
				parts = append(parts, dimStyle.Render(headBranchGlyph+" "+truncateLeft(v.HeadRefName, room)))
			}
		}
	}
	rule := sepStyle.Render(strings.Repeat("─", max(m.width, 1)))
	return rule + "\n  " + strings.Join(parts, "  ")
}

// schemaVer is bumped whenever the requested gh --json field set changes.
// v5 adds additions/deletions/changedFiles and the stack fields; a v4 cache
// entry has none of them and would paint "+0 -0". v6 adds mergeable and
// mergeStateStatus; a v5 cache entry has neither and would paint a blank
// board "!" column for a conflicted PR until its detail happens to be fetched.
// v7 adds repo; a v6 row has none and would route to the launch repo.
const schemaVer = "v7"

// defaultLimit caps the PR list fetch. The fetch, cache write, and cache
// hydrate must all key on the same value or hydration silently misses.
const defaultLimit = 20

// openListLimit is the tail depth for the empty-default open list; the 3-section
// partition needs more than the focused review/terminal boards' defaultLimit.
const openListLimit = 100

// crossRepoFilter and crossRepoLimit are the default board's cross-repo
// search (PRs you authored plus PRs in repos you own; the source adds the
// author:/user: scopes); the fetch, cache write, hydrate and launch gate all
// key on them.
const (
	crossRepoFilter = "is:open archived:false sort:updated-desc"
	crossRepoLimit  = 100
)
