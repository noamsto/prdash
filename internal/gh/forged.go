package gh

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"
)

const (
	// forgedReadTimeout sits below the client's own 15s bound so a hung daemon
	// costs at most this long before the GraphSource fallback.
	forgedReadTimeout = 10 * time.Second
	forgedSearchMax   = 100 // the daemon rejects a larger search limit
	forgedWorkers     = 8   // concurrent per-ref Change calls
)

// ForgedSource reads PR lists, checks and held-row states through the local
// forged daemon's shared cache, falling back to its GraphSource per call (per
// ref for checks and states) on any daemon error. Stacks come from
// forge.Change.Stack; an older daemon that omits it is indistinguishable from
// "not stacked" and is not guarded against. A value type: copies share idx.
type ForgedSource struct {
	graph  GraphSource
	fc     *client.Client
	maxAge *time.Duration // nil: daemon default; a fresh view points at zero
	idx    *forgedIndex
	// cacheOnly marks a cached view: it only skips prdash's GraphSource
	// fallback, so a daemon error surfaces instead; the daemon may still
	// search GitHub itself for a cold key.
	cacheOnly bool
}

var errNoCache = errors.New("forged: no cached read for this request")

var errChecksOmitted = errors.New("forged: checks not fetched")

type forgedIndex struct {
	mu    sync.Mutex
	byID  map[string]PRRef      // node ID → ref, from every list served
	known map[PRRef]bool        // refs seen as PRs in any served list
	stack map[string]stackEntry // node ID → stack membership, for MergeStack peers
}

type stackEntry struct {
	stack    *PRStack
	position int
}

var (
	_ PRSource          = ForgedSource{}
	_ CrossRepoPRSource = ForgedSource{}
	_ ChecksSource      = ForgedSource{}
	_ StateSource       = ForgedSource{}
	_ DetailSource      = ForgedSource{}
	_ PRRefresher       = ForgedSource{}
)

func NewForgedSource(graph GraphSource, fc *client.Client) ForgedSource {
	return ForgedSource{graph: graph, fc: fc, idx: &forgedIndex{
		byID:  map[string]PRRef{},
		known: map[PRRef]bool{},
		stack: map[string]stackEntry{},
	}}
}

// fresh returns a view that forces upstream reads, sharing s's index.
func (s ForgedSource) fresh() ForgedSource {
	s.maxAge = new(time.Duration(0))
	return s
}

// FreshPRSource returns a max-age-0 view of a ForgedSource; any other source
// passes through unchanged.
func FreshPRSource(s PRSource) PRSource {
	if fs, ok := s.(ForgedSource); ok {
		return fs.fresh()
	}
	return s
}

// FreshCrossRepoPRSource is FreshPRSource for the cross-repo search.
func FreshCrossRepoPRSource(s CrossRepoPRSource) CrossRepoPRSource {
	if fs, ok := s.(ForgedSource); ok {
		return fs.fresh()
	}
	return s
}

// FreshChecksSource is FreshPRSource for the checks poll.
func FreshChecksSource(s ChecksSource) ChecksSource {
	if fs, ok := s.(ForgedSource); ok {
		return fs.fresh()
	}
	return s
}

func (s ForgedSource) cached() ForgedSource {
	s.cacheOnly = true
	return s
}

// CachedPRSource returns a cache-only view of a ForgedSource; ok is false for
// any other source.
func CachedPRSource(s PRSource) (PRSource, bool) {
	if fs, ok := s.(ForgedSource); ok {
		return fs.cached(), true
	}
	return nil, false
}

// CachedCrossRepoPRSource is CachedPRSource for the cross-repo search.
func CachedCrossRepoPRSource(s CrossRepoPRSource) (CrossRepoPRSource, bool) {
	if fs, ok := s.(ForgedSource); ok {
		return fs.cached(), true
	}
	return nil, false
}

// miss answers a list read the daemon could not serve: GraphSource's result,
// or err on a cached view.
func (s ForgedSource) miss(err error, fallback func() ([]PR, []byte, error)) ([]PR, []byte, error) {
	if s.cacheOnly {
		return nil, nil, err
	}
	return fallback()
}

// opts asks the daemon for check data on every list read: without include=checks
// it omits the rollup (checks.omitted, no runs), matching GraphSource's list
// queries, which already fetch it.
func (s ForgedSource) opts() client.ReadOptions {
	return client.ReadOptions{MaxAge: s.maxAge, Checks: true}
}

func (s ForgedSource) FetchPRs(filter string, limit int) ([]PR, []byte, error) {
	if s.graph.repo == "" {
		return nil, nil, ErrNoRepo
	}
	fallback := func() ([]PR, []byte, error) { return s.graphServed(s.graph.FetchPRs(filter, limit)) }
	if limit > forgedSearchMax {
		return s.miss(errNoCache, fallback)
	}
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	q := repoPRQuery(s.graph.repo, filter)
	changes, err := s.fc.Search(ctx, "github", q, limit, s.opts())
	if err != nil {
		return s.miss(err, fallback)
	}
	return s.serve(mapForgedPRs(changes))
}

// FetchCrossRepoPRs runs GraphSource's two cross-repo searches through the
// daemon concurrently; either failing falls the whole call back, never a half
// result.
func (s ForgedSource) FetchCrossRepoPRs(filter string, limit int) ([]PR, []byte, error) {
	fallback := func() ([]PR, []byte, error) { return s.graphServed(s.graph.FetchCrossRepoPRs(filter, limit)) }
	if limit > forgedSearchMax {
		return s.miss(errNoCache, fallback)
	}
	authoredQ, ownedQ := crossRepoQueries(s.graph.repo, filter)
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	var (
		authored, owned       []forge.Change
		authoredErr, ownedErr error
		wg                    sync.WaitGroup
	)
	wg.Go(func() { authored, authoredErr = s.fc.Search(ctx, "github", authoredQ, limit, s.opts()) })
	wg.Go(func() { owned, ownedErr = s.fc.Search(ctx, "github", ownedQ, limit, s.opts()) })
	wg.Wait()
	if authoredErr != nil || ownedErr != nil {
		return s.miss(errors.Join(authoredErr, ownedErr), fallback)
	}
	return s.serve(mergeCrossRepo(limit, append(mapForgedPRs(authored), mapForgedPRs(owned)...)))
}

func mapForgedPRs(changes []forge.Change) []PR {
	prs := make([]PR, 0, len(changes))
	for _, c := range changes {
		prs = append(prs, mapForgedPR(c))
	}
	return prs
}

func (s ForgedSource) serve(prs []PR) ([]PR, []byte, error) {
	raw, err := json.Marshal(prs)
	if err != nil {
		return nil, nil, err
	}
	s.record(prs)
	return prs, raw, nil
}

// graphServed indexes a GraphSource list result, passing it through.
func (s ForgedSource) graphServed(prs []PR, raw []byte, err error) ([]PR, []byte, error) {
	if err == nil {
		s.record(prs)
	}
	return prs, raw, err
}

func (s ForgedSource) record(prs []PR) {
	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	for _, p := range prs {
		s.idx.byID[p.ID] = p.Ref()
		s.idx.known[p.Ref()] = true
		s.idx.stack[p.ID] = stackEntry{stack: p.Stack, position: p.StackPosition}
	}
}

// FetchChecks reads each ref's rollup from the daemon, which keeps the
// focused PRs hot-polled; refs it doesn't answer go to GraphSource. A
// truncated rollup is used as-is: GraphSource reads the same first-100 window.
func (s ForgedSource) FetchChecks(refs []PRRef) (map[PRRef][]Check, error) {
	out := make(map[PRRef][]Check, len(refs))
	var mu sync.Mutex
	o := client.ReadOptions{MaxAge: s.maxAge, Focus: true, Checks: true}
	missed := forEachRef(refs, func(ctx context.Context, ref PRRef) error {
		c, err := s.change(ctx, ref, o)
		if err != nil {
			return err
		}
		// Omitted means not fetched, not "no checks": storing its empty rollup would blank the row's CI.
		if c.Checks.Omitted {
			return errChecksOmitted
		}
		mu.Lock()
		out[ref] = mapForgedChecks(c.Checks.Runs)
		mu.Unlock()
		return nil
	})
	if len(missed) == 0 {
		return out, nil
	}
	got, err := s.graph.FetchChecks(missed)
	maps.Copy(out, got)
	return out, err
}

// RefreshPR re-reads one PR from the daemon at max age 0, checks included. A
// daemon error is returned as-is: the caller keeps the row it has.
func (s ForgedSource) RefreshPR(ref PRRef) (PR, error) {
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	c, err := s.change(ctx, ref, client.ReadOptions{MaxAge: new(time.Duration(0)), Checks: true})
	if err != nil {
		return PR{}, err
	}
	return mapForgedPR(c), nil
}

// FetchDetails takes the conversation fields (comments, reviews, threads) and
// the merge scalars from the daemon and everything it does not serve (files,
// review requests, latest reviews) from GraphSource, one aliased call as
// before. A ref the daemon fails or truncates keeps GraphSource's detail whole.
func (s ForgedSource) FetchDetails(refs []PRRef) (map[PRRef]PRDetail, map[PRRef][]byte, error) {
	details, raws, err := s.graph.FetchDetails(refs)
	have := make([]PRRef, 0, len(details))
	for ref := range details {
		have = append(have, ref)
	}
	var mu sync.Mutex
	o := client.ReadOptions{MaxAge: s.maxAge, Conversation: true}
	forEachRef(have, func(ctx context.Context, ref PRRef) error {
		c, err := s.change(ctx, ref, o)
		if err != nil {
			return err
		}
		if conversationTruncated(c) {
			return errNoCache
		}
		mu.Lock()
		defer mu.Unlock()
		merged := overlayForgedDetail(details[ref], c)
		b, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		details[ref], raws[ref] = merged, b
		return nil
	})
	return details, raws, err
}

// FetchStates reads refs already served as PRs from the daemon at max age 0:
// a search list never revalidates a departed member, so a cached read would
// return its stale OPEN entry. Unknown refs (issues, rows hydrated from disk)
// and refs the daemon doesn't answer go to GraphSource.
func (s ForgedSource) FetchStates(refs []PRRef) (map[PRRef]ItemState, error) {
	var known, rest []PRRef
	s.idx.mu.Lock()
	for _, r := range refs {
		if s.idx.known[r] {
			known = append(known, r)
		} else {
			rest = append(rest, r)
		}
	}
	s.idx.mu.Unlock()

	out := make(map[PRRef]ItemState, len(refs))
	var mu sync.Mutex
	o := client.ReadOptions{MaxAge: new(time.Duration(0))}
	missed := forEachRef(known, func(ctx context.Context, ref PRRef) error {
		c, err := s.change(ctx, ref, o)
		if err != nil {
			return err
		}
		mu.Lock()
		out[ref] = mapForgedState(c)
		mu.Unlock()
		return nil
	})
	rest = append(rest, missed...)
	if len(rest) == 0 {
		return out, nil
	}
	got, err := s.graph.FetchStates(rest)
	maps.Copy(out, got)
	return out, err
}

func (s ForgedSource) change(ctx context.Context, ref PRRef, o client.ReadOptions) (forge.Change, error) {
	repo, err := forge.ParseRepo(ref.Repo)
	if err != nil {
		return forge.Change{}, err
	}
	return s.fc.Change(ctx, repo, ref.Number, o)
}

// forEachRef runs fn for every ref on a bounded pool under one shared read
// deadline and returns the refs whose call failed.
func forEachRef(refs []PRRef, fn func(context.Context, PRRef) error) []PRRef {
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	var (
		mu     sync.Mutex
		missed []PRRef
		wg     sync.WaitGroup
	)
	sem := make(chan struct{}, forgedWorkers)
	for _, ref := range refs {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := fn(ctx, ref); err != nil {
				mu.Lock()
				missed = append(missed, ref)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return missed
}
