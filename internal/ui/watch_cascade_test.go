package ui

import (
	"errors"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/noamsto/prdash/internal/gh"
)

// cascadeWaitRig is a two-link stack whose first link has been updated, so the
// run waits on #2's merge state.
func cascadeWaitRig(t *testing.T, detail gh.DetailSource) (*watchRig, *fakeMutationSource) {
	t.Helper()
	pr1 := stackedPR(1, 1, 2)
	pr1.ID, pr1.Mergeable, pr1.MergeStateStatus = "n1", "MERGEABLE", "BEHIND"
	pr2 := stackedPR(1, 2, 2)
	pr2.ID = "n2"

	mut := &fakeMutationSource{}
	r := newWatchRig(t, pr2, pr1)
	r.m.SetMutationSource(mut)
	r.m.SetDetailSource(detail)
	r.m.sel.toggle(0) // #1, the bottom of the stack

	if cmd := r.m.startBulk(r.m.actions["u"]); cmd != nil || !r.m.pendingCascade.cascades() {
		t.Fatalf("expected a stacked cascade prompt, got cmd=%v", cmd)
	}
	batch, ok := r.m.confirmAnswer(true)().(tea.BatchMsg)
	if !ok {
		t.Fatal("runCascade should return a batch")
	}
	r.send(t, batch[0]()) // link 1's mutation
	if r.m.cascade == nil || r.m.cascade.step != cascadeProbe {
		t.Fatalf("run is not waiting: %+v", r.m.cascade)
	}
	return r, mut
}

func TestCascadeWaitWatchesTheLinkPR(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{}}})
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	if !r.m.watchRefs[link] {
		t.Errorf("the waited-on link %v is not in the watch set %v", link, r.m.watchRefs)
	}
	if !slices.Contains(r.fw.last(), link) {
		t.Errorf("SetRefs last got %v, want it to include %v", r.fw.last(), link)
	}
}

func TestCascadeDoubleEventFiresOneProbe(t *testing.T) {
	fd := &sequencedDetailSource{readings: []gh.PRDetail{{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}}}
	r, mut := cascadeWaitRig(t, fd)
	r.live(t)
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	r.fr.prs[link] = gh.PR{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}

	// The first event reads the row and probes; the second finds both in flight.
	first := r.event(t, link, "head.changed")
	r.event(t, link, "mergeable.changed")
	if r.fr.calls() != 2 {
		t.Fatalf("two events before the results landed read %d times, want 2 (row + probe)", r.fr.calls())
	}
	probed := msgsOfType[cascadeProbedMsg](first)
	if len(probed) != 1 || !probed[0].forged {
		t.Fatalf("the event probe should answer from the refresher: %v", first)
	}
	if fd.calls != 0 {
		t.Errorf("FetchDetails called %d times though the refresher answered", fd.calls)
	}
	before := len(r.m.detail)

	// the first read resolves the wait, so the queued second event adds no probe
	r.send(t, probed[0])
	if len(r.m.detail) != before {
		t.Error("a refresher probe must not write m.detail")
	}
	if r.m.fresh[link] {
		t.Error("a refresher probe must not mark the PR fresh")
	}
	if r.fr.calls() != 2 {
		t.Errorf("a resolved wait must not probe again: %d reads", r.fr.calls())
	}
	if !slices.Equal(mut.updateBranchCalls, []string{"n1", "n2"}) {
		t.Errorf("updateBranchCalls = %v, want each link updated once", mut.updateBranchCalls)
	}
}

func TestCascadeEventForOtherPRFiresNoProbe(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{}}})
	r.live(t)
	other := r.m.launchRef(1)
	r.fr.prs[other] = gh.PR{}
	seq := r.m.cascade.probeSeq
	r.event(t, other, "mergeable.changed")
	if r.m.cascade.probeSeq != seq || r.m.cascade.probeInflight {
		t.Error("an event for a PR the run is not waiting on must not probe")
	}
}

func TestCascadeEventRetiresPendingTick(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}}})
	r.live(t)
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	r.fr.prs[link] = gh.PR{Mergeable: "UNKNOWN", MergeStateStatus: "BEHIND"}
	armed := r.m.cascade.probeSeq

	r.event(t, link, "head.changed")
	if u, cmd := r.m.Update(cascadeProbeMsg{seq: armed}); cmd != nil {
		t.Error("the tick armed before the event must be stale")
	} else {
		r.m = u.(Model)
	}
}

func TestCascadeProbeFallsBackWhenRefresherFails(t *testing.T) {
	fd := &sequencedDetailSource{readings: []gh.PRDetail{{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}}}
	r, _ := cascadeWaitRig(t, fd)
	r.live(t)
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	r.fr.err = errors.New("daemon dead")

	msgs := r.event(t, link, "head.changed")
	probed := msgsOfType[cascadeProbedMsg](msgs)
	if len(probed) != 1 || probed[0].forged || !probed[0].ok || fd.calls != 1 {
		t.Fatalf("a dead refresher must fall back to FetchDetails: %+v calls=%d", probed, fd.calls)
	}
}

func TestCascadeProbeSkipsRefresherWhenNotLive(t *testing.T) {
	fd := &sequencedDetailSource{readings: []gh.PRDetail{{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}}}
	r, _ := cascadeWaitRig(t, fd)
	msgs := r.send(t, cascadeProbeMsg{})
	if r.fr.calls() != 0 || fd.calls != 1 || len(msgsOfType[cascadeProbedMsg](msgs)) != 1 {
		t.Errorf("not live: refresher %d, FetchDetails %d", r.fr.calls(), fd.calls)
	}
}

func TestCascadeQueuedEventProbesAgainWhileUnresolved(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{}}})
	r.live(t)
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	r.fr.prs[link] = gh.PR{Mergeable: "UNKNOWN", MergeStateStatus: "BEHIND"}

	first := r.event(t, link, "head.changed")
	r.event(t, link, "mergeable.changed")
	reads := r.fr.calls()
	r.send(t, msgsOfType[cascadeProbedMsg](first)[0])
	if r.fr.calls() != reads+1 {
		t.Errorf("an unresolved wait with a queued event must probe once more: %d -> %d", reads, r.fr.calls())
	}
}

func TestCascadeEventStillProbesWhenBoardSwitched(t *testing.T) {
	fd := &sequencedDetailSource{readings: []gh.PRDetail{{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}}}
	r, _ := cascadeWaitRig(t, fd)
	r.live(t)
	link := r.m.cascade.plan.chains[0][r.m.cascade.link].pr.Ref()
	r.m.paintPRs([]gh.PR{{Number: 9, Author: author("me")}}, true)
	if r.m.onBoard(link) {
		t.Fatal("setup: the link must be off the board")
	}
	r.fr.prs[link] = gh.PR{Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"}

	msgs := r.event(t, link, "head.changed")
	if len(msgsOfType[cascadeProbedMsg](msgs)) != 1 {
		t.Fatalf("an event for the waited-on link must probe even off the board: %v", msgs)
	}
	if r.fr.calls() != 1 {
		t.Errorf("refresher calls = %d, want the probe only (no row read off the board)", r.fr.calls())
	}
}

func TestCascadeTickLongerWhileLive(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{}}})
	if got := r.m.cascadeTickEvery(); got != cascadeProbeEvery {
		t.Errorf("not live tick = %v, want %v", got, cascadeProbeEvery)
	}
	r.live(t)
	if got := r.m.cascadeTickEvery(); got != cascadeLiveSafetyEvery {
		t.Errorf("live tick = %v, want %v", got, cascadeLiveSafetyEvery)
	}
}

func TestCascadeNewWaitDropsQueuedProbe(t *testing.T) {
	r, _ := cascadeWaitRig(t, &sequencedDetailSource{readings: []gh.PRDetail{{}}})
	r.m.cascade.probeAgain = true
	r.m.cascadeDispatch(cascadeProbe)
	if r.m.cascade.probeAgain {
		t.Error("starting a wait must clear a probe queued for an earlier one")
	}
}
