package ui

import (
	"slices"
	"sync"

	"github.com/noamsto/prdash/internal/gh"
)

// fakeWatch is a channel-backed gh.WatchSource that records every SetRefs.
type fakeWatch struct {
	mu   sync.Mutex
	sets [][]gh.PRRef
	ch   chan gh.WatchEvent
}

func newFakeWatch() *fakeWatch { return &fakeWatch{ch: make(chan gh.WatchEvent, 16)} }

func (f *fakeWatch) SetRefs(refs []gh.PRRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets = append(f.sets, slices.Clone(refs))
}

func (f *fakeWatch) Events() <-chan gh.WatchEvent { return f.ch }

func (f *fakeWatch) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sets)
}

func (f *fakeWatch) last() []gh.PRRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sets) == 0 {
		return nil
	}
	return slices.Clone(f.sets[len(f.sets)-1])
}

// fakeRefresher is a counting gh.PRRefresher.
type fakeRefresher struct {
	mu  sync.Mutex
	got []gh.PRRef
	prs map[gh.PRRef]gh.PR
	err error
}

func (f *fakeRefresher) RefreshPR(ref gh.PRRef) (gh.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, ref)
	if f.err != nil {
		return gh.PR{}, f.err
	}
	return f.prs[ref], nil
}

func (f *fakeRefresher) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}
