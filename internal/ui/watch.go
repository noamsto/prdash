package ui

import (
	"maps"
	"slices"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/noamsto/forged/forge"

	"github.com/noamsto/prdash/internal/gh"
)

// watchBackstop spaces the checks poll while change events are flowing: a
// safety net for an event the daemon never sent, not the way updates arrive.
const watchBackstop = 10 * time.Minute

// watchStateWindow is how long a state.changed list refresh absorbs further
// state events before one more refresh may run.
const watchStateWindow = 2 * time.Second

// watchRetryDelay spaces the retry of an event-triggered read that failed;
// watchMaxFails consecutive failures on one ref end the retries and leave that
// ref to the timer.
const (
	watchRetryDelay = 15 * time.Second
	watchMaxFails   = 3
)

// watchState is the part of the watch wiring the model's value copies and the
// SetRefs commands share.
type watchState struct {
	mu      sync.Mutex
	applied uint64
}

// setRefs applies refs unless a newer set already went through: commands run
// on their own goroutines and may land out of order.
func (s *watchState) setRefs(src gh.WatchSource, seq uint64, refs []gh.PRRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq < s.applied {
		return
	}
	s.applied = seq
	src.SetRefs(refs)
}

// watchRead is the read an event asks for. A PR read covers checks too, so it
// outranks a checks read when both are asked for in one burst.
type watchRead int

const (
	readChecks watchRead = iota + 1
	readPR
)

// watchSet is the refs the watch source should stream: every PR row on the
// board, held ones included, plus the PR a cascade is waiting on.
func (m Model) watchSet() map[gh.PRRef]bool {
	want := map[gh.PRRef]bool{}
	if ps, ok := m.section.(*PRSection); ok {
		for _, p := range ps.prs {
			want[p.Ref()] = true
		}
	}
	if r := m.cascade; r != nil && r.step == cascadeProbe {
		want[r.plan.chains[r.chain][r.link].pr.Ref()] = true
	}
	return want
}

// syncWatchCmd hands the watch source the current ref set when it changed and
// arms the single event reader when none is outstanding.
func (m *Model) syncWatchCmd() tea.Cmd {
	src := m.watchSource
	if src == nil {
		return nil
	}
	var cmds []tea.Cmd
	if want := m.watchSet(); !maps.Equal(want, m.watchRefs) {
		m.watchRefs = want
		refs := slices.Collect(maps.Keys(want))
		m.watchSeq++
		seq, st := m.watchSeq, m.watch
		cmds = append(cmds, func() tea.Msg {
			st.setRefs(src, seq, refs)
			return nil
		})
	}
	if !m.watchReading {
		m.watchReading = true
		cmds = append(cmds, func() tea.Msg {
			ev, ok := <-src.Events()
			if !ok {
				return nil
			}
			return watchEventMsg{ev: ev}
		})
	}
	return tea.Batch(cmds...)
}

// cascadeWaitsOn reports whether a live cascade run is waiting on ref.
func (m Model) cascadeWaitsOn(ref gh.PRRef) bool {
	r := m.cascade
	return r != nil && r.step == cascadeProbe && r.plan.chains[r.chain][r.link].pr.Ref() == ref
}

func (m Model) onBoard(ref gh.PRRef) bool {
	ps, ok := m.section.(*PRSection)
	if !ok {
		return false
	}
	return slices.ContainsFunc(ps.prs, func(p gh.PR) bool { return p.Ref() == ref })
}

// runningUncovered reports whether a running row is one the watch source
// cannot stream, so only the timer will notice it finishing.
func (m Model) runningUncovered(ps *PRSection) bool {
	for r := range runningRefs(ps, m.held) {
		if m.uncovered[r] {
			return true
		}
	}
	return false
}

// restartPoll retires the current poll loop's ticks and starts a loop whose
// delay reflects the watch health as it is now.
func (m *Model) restartPoll() tea.Cmd {
	m.pollGen++
	m.polling = false
	return m.maybeStartPoll()
}

func (m *Model) handleWatchEvent(ev gh.WatchEvent) tea.Cmd {
	m.watchReading = false
	cmds := []tea.Cmd{m.syncWatchCmd()}
	switch ev.Type {
	case gh.WatchUp, gh.WatchDown:
		m.watchLive = ev.Type == gh.WatchUp
		cmds = append(cmds, m.restartPoll())
	case gh.WatchUncovered:
		if !m.onBoard(ev.Ref) {
			break
		}
		m.uncovered[ev.Ref] = true
		if m.watchLive {
			cmds = append(cmds, m.restartPoll())
		}
	default:
		if !m.onBoard(ev.Ref) && !m.cascadeWaitsOn(ev.Ref) {
			break
		}
		cmds = append(cmds, m.watchRefEvent(ev))
	}
	return tea.Batch(cmds...)
}

func (m *Model) watchRefEvent(ev gh.WatchEvent) tea.Cmd {
	var cmds []tea.Cmd
	if ev.Type == gh.WatchResync {
		delete(m.uncovered, ev.Ref)
	}
	if m.cascadeWaitsOn(ev.Ref) {
		switch ev.Type {
		case string(forge.EventHeadChanged), string(forge.EventMergeableChanged), string(forge.EventStateChanged), gh.WatchResync:
			cmds = append(cmds, m.cascadeProbeNow())
		}
	}
	if !m.onBoard(ev.Ref) { // the board switched under the run: no row to read
		return tea.Batch(cmds...)
	}
	switch ev.Type {
	case string(forge.EventChecksStarted), string(forge.EventChecksCompleted), gh.WatchResync:
		cmds = append(cmds, m.startWatchRead(ev.Ref, readChecks))
	case string(forge.EventHeadChanged), string(forge.EventMergeableChanged), string(forge.EventReviewDecisionChanged):
		cmds = append(cmds, m.startWatchRead(ev.Ref, readPR))
	case string(forge.EventStateChanged):
		// The list read may be served from cache with the row still OPEN, so
		// the PR itself is read at max age 0 as well.
		cmds = append(cmds, m.startStateRefresh(), m.startWatchRead(ev.Ref, readPR))
	}
	return tea.Batch(cmds...)
}

// startWatchRead runs one read of ref unless one is in flight, in which case
// the next one is queued; a burst of events costs at most two reads.
func (m *Model) startWatchRead(ref gh.PRRef, kind watchRead) tea.Cmd {
	if m.watchInflight[ref] {
		m.watchDirty[ref] = max(m.watchDirty[ref], kind)
		return nil
	}
	var cmd tea.Cmd
	switch {
	case kind == readChecks && m.checksSource != nil:
		src := gh.FreshChecksSource(m.checksSource)
		cmd = func() tea.Msg {
			checks, err := src.FetchChecks([]gh.PRRef{ref})
			return watchChecksMsg{ref: ref, checks: checks, err: err}
		}
	case kind == readPR && m.prRefresher != nil:
		src := m.prRefresher
		cmd = func() tea.Msg {
			pr, err := src.RefreshPR(ref)
			return prRefreshedMsg{ref: ref, pr: pr, err: err}
		}
	}
	if cmd != nil {
		m.watchInflight[ref] = true
	}
	return cmd
}

// finishWatchRead frees ref's read slot and runs the read queued behind it.
func (m *Model) finishWatchRead(ref gh.PRRef) tea.Cmd {
	delete(m.watchInflight, ref)
	kind, queued := m.watchDirty[ref]
	if !queued {
		return nil
	}
	delete(m.watchDirty, ref)
	return m.startWatchRead(ref, kind)
}

// startStateRefresh re-reads the whole board, since a state change can add or
// drop rows. State events inside the window collapse into one trailing refresh.
func (m *Model) startStateRefresh() tea.Cmd {
	var zero gh.PRRef
	if m.watchInflight[zero] {
		m.watchDirty[zero] = readPR
		return nil
	}
	m.watchInflight[zero] = true
	return tea.Batch(m.backgroundRefresh(), tea.Tick(watchStateWindow, func(time.Time) tea.Msg { return watchStateDoneMsg{} }))
}

// applyRollups runs apply, which changes rollups on ps's rows, then repaints
// and returns the detail refetch for every PR whose last running check just
// settled.
func (m *Model) applyRollups(ps *PRSection, apply func()) tea.Cmd {
	before := runningRefs(ps, m.held)
	apply()
	after := runningRefs(ps, m.held)
	var settled []gh.PRRef
	for r := range before {
		if _, still := after[r]; !still {
			settled = append(settled, r)
			delete(m.fresh, r)
			m.settling[r] = true
		}
	}
	m.rowGen++ // rowKey omits CI state, review decision and title
	m.repaintActive()
	return m.batchDetailCmd(settled)
}

// applyWatchChecks stores each ref's fresh rollup through the rerun overlay, so
// a stamped PR keeps its in-progress paint until a check started after the
// stamp appears.
func (m *Model) applyWatchChecks(ps *PRSection, checks map[gh.PRRef][]gh.Check) {
	for ref, c := range checks {
		ps.updatePR(ref, func(p *gh.PR) {
			next := *p
			next.StatusCheckRollup = c
			p.StatusCheckRollup = m.applyCIRerun([]gh.PR{next})[0].StatusCheckRollup
		})
	}
}

// watchReadFailed reports a failed event-triggered read and queues one retry,
// until the ref has failed watchMaxFails times in a row: then the timer takes
// over, which the uncovered mark tells checksPollDelay.
func (m *Model) watchReadFailed(ref gh.PRRef, kind watchRead, label string, err error) tea.Cmd {
	hint := m.hint(label + err.Error())
	m.watchFails[ref]++
	if m.watchFails[ref] < watchMaxFails {
		return tea.Batch(hint, tea.Tick(watchRetryDelay, func(time.Time) tea.Msg { return watchRetryMsg{ref: ref, kind: kind} }))
	}
	delete(m.watchFails, ref)
	m.uncovered[ref] = true
	if m.watchLive {
		return tea.Batch(hint, m.restartPoll())
	}
	return hint
}

func (m *Model) handleWatchChecks(msg watchChecksMsg) tea.Cmd {
	next := m.finishWatchRead(msg.ref)
	ps, ok := m.section.(*PRSection)
	if !ok {
		return next
	}
	if msg.err != nil {
		return tea.Batch(m.watchReadFailed(msg.ref, readChecks, "Checks: ", msg.err), next)
	}
	delete(m.watchFails, msg.ref)
	return tea.Batch(m.applyRollups(ps, func() { m.applyWatchChecks(ps, msg.checks) }), next)
}

func (m *Model) handlePRRefreshed(msg prRefreshedMsg) tea.Cmd {
	next := m.finishWatchRead(msg.ref)
	ps, ok := m.section.(*PRSection)
	if !ok {
		return next
	}
	if msg.err != nil {
		return tea.Batch(m.watchReadFailed(msg.ref, readPR, "PR refresh: ", msg.err), next)
	}
	delete(m.watchFails, msg.ref)
	prs := m.overlaySessionMerged(m.applyCIRerun(m.stampRepo([]gh.PR{msg.pr})))
	if len(prs) != 1 {
		return next
	}
	pr := prs[0]
	delete(m.fresh, msg.ref)            // the head or review state moved under the cached detail
	if d, ok := m.detail[msg.ref]; ok { // mergeState prefers a resolved cached detail over the row
		d.Mergeable, d.MergeStateStatus = pr.Mergeable, pr.MergeStateStatus
		m.detail[msg.ref] = d
	}
	return tea.Batch(m.applyRollups(ps, func() { ps.ReplacePR(pr) }), next)
}

// cascadeProbeNow reads the waited-on link's merge state now. Bumping probeSeq
// retires the safety tick still pending; a beat while a read is out only
// queues the next one, so two events cost one read.
func (m *Model) cascadeProbeNow() tea.Cmd {
	r := m.cascade
	if r.probeInflight {
		r.probeAgain = true
		return nil
	}
	r.probeInflight = true
	r.probeSeq++
	return m.cascadeProbeFetchCmd()
}
