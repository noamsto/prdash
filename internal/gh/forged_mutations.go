package gh

import (
	"context"
	"sync"
	"time"

	"github.com/noamsto/forged/forge"
)

// forgedInvalidateTimeout bounds each key's invalidate call.
const forgedInvalidateTimeout = 5 * time.Second

var _ MutationSource = ForgedSource{}

// Each mutation runs on GraphSource, then drops the changed PR from the
// daemon's cache so the caller's follow-up refresh reads the new state.
// Invalidation is best-effort: it never changes the mutation's result.

func (s ForgedSource) MergePR(prID string) error {
	return s.mutate(prID, s.graph.MergePR)
}

func (s ForgedSource) EnableAutoMerge(prID string) error {
	return s.mutate(prID, s.graph.EnableAutoMerge)
}

func (s ForgedSource) DisableAutoMerge(prID string) error {
	return s.mutate(prID, s.graph.DisableAutoMerge)
}

func (s ForgedSource) MarkReady(prID string) error {
	return s.mutate(prID, s.graph.MarkReady)
}

func (s ForgedSource) ConvertToDraft(prID string) error {
	return s.mutate(prID, s.graph.ConvertToDraft)
}

func (s ForgedSource) UpdateBranch(prID string) error {
	return s.mutate(prID, s.graph.UpdateBranch)
}

func (s ForgedSource) ApprovePR(prID string) error {
	return s.mutate(prID, s.graph.ApprovePR)
}

func (s ForgedSource) AddComment(prID, body string) error {
	return s.mutate(prID, func(id string) error { return s.graph.AddComment(id, body) })
}

func (s ForgedSource) RequestReviews(prID string, logins []string) error {
	return s.mutate(prID, func(id string) error { return s.graph.RequestReviews(id, logins) })
}

// MergeStack lands every stack member up to pr, so all of them are invalidated.
func (s ForgedSource) MergeStack(pr PRRef, mergeQueue bool) (StackMergeResult, error) {
	res, err := s.graph.MergeStack(pr, mergeQueue)
	if err == nil {
		s.invalidate(append(s.stackPeers(pr), pr)...)
	}
	return res, err
}

func (s ForgedSource) StackMergeStatus(pr PRRef, uuid string) (StackMergeResult, error) {
	return s.graph.StackMergeStatus(pr, uuid)
}

func (s ForgedSource) mutate(prID string, do func(string) error) error {
	err := do(prID)
	if err != nil {
		return err
	}
	s.idx.mu.Lock()
	ref, ok := s.idx.byID[prID]
	s.idx.mu.Unlock()
	if ok {
		s.invalidate(ref)
	}
	return nil
}

// stackPeers returns the memoized refs in pr's repo and stack at a lower
// position.
func (s ForgedSource) stackPeers(pr PRRef) []PRRef {
	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	var target stackMemo
	for id, m := range s.idx.stacks {
		if s.idx.byID[id] == pr {
			target = m
			break
		}
	}
	if target.stack == nil {
		return nil
	}
	var peers []PRRef
	for id, m := range s.idx.stacks {
		ref := s.idx.byID[id]
		if ref.Repo == pr.Repo && m.stack != nil && m.stack.Number == target.stack.Number && m.position < target.position {
			peers = append(peers, ref)
		}
	}
	return peers
}

// invalidate drops each ref's change from the daemon cache concurrently and
// waits for all, discarding errors.
func (s ForgedSource) invalidate(refs ...PRRef) {
	var wg sync.WaitGroup
	for _, ref := range refs {
		repo, err := forgeRepo(ref.Repo)
		if err != nil {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), forgedInvalidateTimeout)
			defer cancel()
			_ = s.fc.Invalidate(ctx, forge.ChangeKey(repo, ref.Number))
		})
	}
	wg.Wait()
}
