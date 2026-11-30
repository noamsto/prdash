package gh

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"
)

const (
	// forgedReadTimeout sits below the client's own 15s bound so a hung daemon
	// costs at most this long before the GraphSource fallback.
	forgedReadTimeout = 10 * time.Second
	forgedStackTTL    = 5 * time.Minute
	forgedSearchMax   = 100 // the daemon rejects a larger search limit
	forgedWorkers     = 8   // concurrent per-ref Change calls
)

// ForgedSource reads PR lists, checks and held-row states through the local
// forged daemon's shared cache, falling back to its GraphSource per call (per
// ref for checks and states) on any daemon error. forge.Change lacks GitHub's
// stack fields, so forged-served rows get them from a memo refreshed by a
// narrow GraphSource lookup. A value type: copies share idx.
type ForgedSource struct {
	graph  GraphSource
	fc     *client.Client
	maxAge *time.Duration // nil: daemon default; a fresh view points at zero
	idx    *forgedIndex
}

type forgedIndex struct {
	mu     sync.Mutex
	now    func() time.Time
	byID   map[string]PRRef     // node ID → ref, from every list served
	known  map[PRRef]bool       // refs seen as PRs in any served list
	stacks map[string]stackMemo // node ID → stack facts
	// lastServed holds, per search (see searchKey), the rows its last
	// forged-served read passed to withStacks, for fresh reads to prefetch.
	lastServed map[string]map[PRRef]time.Time
}

type stackMemo struct {
	stack     *PRStack
	position  int
	updatedAt time.Time // PR.UpdatedAt the facts were read against
	fetchedAt time.Time
}

var (
	_ PRSource          = ForgedSource{}
	_ CrossRepoPRSource = ForgedSource{}
	_ ChecksSource      = ForgedSource{}
	_ StateSource       = ForgedSource{}
)

func NewForgedSource(graph GraphSource, fc *client.Client) ForgedSource {
	return ForgedSource{graph: graph, fc: fc, idx: &forgedIndex{
		now:        time.Now,
		byID:       map[string]PRRef{},
		known:      map[PRRef]bool{},
		stacks:     map[string]stackMemo{},
		lastServed: map[string]map[PRRef]time.Time{},
	}}
}

// fresh returns a view that forces synchronous upstream reads and stack
// lookups, the lookup overlapping the search, sharing s's index.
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

func (s ForgedSource) isFresh() bool { return s.maxAge != nil && *s.maxAge == 0 }

func (s ForgedSource) opts() client.ReadOptions { return client.ReadOptions{MaxAge: s.maxAge} }

func (s ForgedSource) FetchPRs(filter string, limit int) ([]PR, []byte, error) {
	if s.graph.repo == "" {
		return nil, nil, ErrNoRepo
	}
	fallback := func() ([]PR, []byte, error) { return s.graphServed(s.graph.FetchPRs(filter, limit)) }
	if limit > forgedSearchMax {
		return fallback()
	}
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	q := repoPRQuery(s.graph.repo, filter)
	key := searchKey(limit, q)
	wait := s.prefetchStacks(key)
	changes, err := s.fc.Search(ctx, "github", q, limit, s.opts())
	if err != nil {
		return fallback()
	}
	prs, err := s.withStacks(mapForgedPRs(changes), wait())
	if err != nil {
		return fallback()
	}
	s.recordServed(key, prs)
	return s.serve(prs)
}

// FetchCrossRepoPRs runs GraphSource's two cross-repo searches through the
// daemon concurrently; either failing falls the whole call back, never a half
// result.
func (s ForgedSource) FetchCrossRepoPRs(filter string, limit int) ([]PR, []byte, error) {
	fallback := func() ([]PR, []byte, error) { return s.graphServed(s.graph.FetchCrossRepoPRs(filter, limit)) }
	if limit > forgedSearchMax {
		return fallback()
	}
	authoredQ, ownedQ := crossRepoQueries(s.graph.repo, filter)
	ctx, cancel := context.WithTimeout(context.Background(), forgedReadTimeout)
	defer cancel()
	key := searchKey(limit, authoredQ, ownedQ)
	wait := s.prefetchStacks(key)
	var (
		authored, owned       []forge.Change
		authoredErr, ownedErr error
		wg                    sync.WaitGroup
	)
	wg.Go(func() { authored, authoredErr = s.fc.Search(ctx, "github", authoredQ, limit, s.opts()) })
	wg.Go(func() { owned, ownedErr = s.fc.Search(ctx, "github", ownedQ, limit, s.opts()) })
	wg.Wait()
	if authoredErr != nil || ownedErr != nil {
		return fallback()
	}
	prs, err := s.withStacks(append(mapForgedPRs(authored), mapForgedPRs(owned)...), wait())
	if err != nil {
		return fallback()
	}
	s.recordServed(key, prs)
	return s.serve(mergeCrossRepo(limit, prs))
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

// graphServed indexes a GraphSource list result and seeds the stack memo
// from it, passing the result through.
func (s ForgedSource) graphServed(prs []PR, raw []byte, err error) ([]PR, []byte, error) {
	if err == nil {
		s.record(prs)
		s.seedStacks(prs)
	}
	return prs, raw, err
}

func (s ForgedSource) record(prs []PR) {
	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	for _, p := range prs {
		s.idx.byID[p.ID] = p.Ref()
		s.idx.known[p.Ref()] = true
	}
}

func (s ForgedSource) seedStacks(prs []PR) {
	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	now := s.idx.now()
	for _, p := range prs {
		s.idx.stacks[p.ID] = stackMemo{stack: p.Stack, position: p.StackPosition, updatedAt: p.UpdatedAt, fetchedAt: now}
	}
}

func searchKey(limit int, queries ...string) string {
	return fmt.Sprintf("%d\x00%s", limit, strings.Join(queries, "\x00"))
}

// stackPrefetch is a fresh read's speculative stack lookup, started before the
// search: facts for the refs the same search served last time, and the
// UpdatedAt each had then.
type stackPrefetch struct {
	facts map[PRRef]stackFacts
	at    map[PRRef]time.Time
}

// prefetchStacks starts, on a fresh view, one lookup for the rows key's
// search served last time, so it overlaps the search; the returned func waits
// for it. The lookup goroutine ends on its own when nobody waits. Rows it
// leaves unanswered fall to withStacks' post-search lookup.
func (s ForgedSource) prefetchStacks(key string) func() stackPrefetch {
	if !s.isFresh() {
		return func() stackPrefetch { return stackPrefetch{} }
	}
	s.idx.mu.Lock()
	at := maps.Clone(s.idx.lastServed[key])
	s.idx.mu.Unlock()
	if len(at) == 0 {
		return func() stackPrefetch { return stackPrefetch{} }
	}
	refs := slices.SortedFunc(maps.Keys(at), func(a, b PRRef) int {
		return cmp.Or(strings.Compare(a.Repo, b.Repo), a.Number-b.Number)
	})
	var facts map[PRRef]stackFacts
	done := make(chan struct{})
	go func() {
		defer close(done)
		facts, _ = s.graph.fetchStacks(refs)
	}()
	return func() stackPrefetch {
		<-done
		return stackPrefetch{facts: facts, at: at}
	}
}

func (s ForgedSource) recordServed(key string, prs []PR) {
	served := make(map[PRRef]time.Time, len(prs))
	for _, p := range prs {
		served[p.Ref()] = p.UpdatedAt
	}
	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	s.idx.lastServed[key] = served
}

// withStacks fills every row's stack from the memo, first looking up the rows
// whose memo entry is missing, outdated by UpdatedAt or the TTL, or bypassed by
// a fresh read; a fresh read takes a prefetched fact instead of the lookup only
// for a row whose UpdatedAt has not moved since the prefetch's refs were served.
// When the lookup fails, rows are still served from whatever the memo holds,
// unless a row has no entry at all.
func (s ForgedSource) withStacks(prs []PR, pf stackPrefetch) ([]PR, error) {
	s.idx.mu.Lock()
	now := s.idx.now()
	var need []PRRef
	seen := map[PRRef]bool{}
	facts := map[PRRef]stackFacts{}
	for _, p := range prs {
		if seen[p.Ref()] {
			continue
		}
		if f, ok := pf.facts[p.Ref()]; ok && pf.at[p.Ref()].Equal(p.UpdatedAt) {
			seen[p.Ref()] = true
			facts[p.Ref()] = f
			continue
		}
		m, ok := s.idx.stacks[p.ID]
		stale := !ok || !m.updatedAt.Equal(p.UpdatedAt) || now.Sub(m.fetchedAt) > forgedStackTTL
		if stale || s.isFresh() {
			seen[p.Ref()] = true
			need = append(need, p.Ref())
		}
	}
	s.idx.mu.Unlock()

	var lookupErr error
	if len(need) > 0 {
		var got map[PRRef]stackFacts
		got, lookupErr = s.graph.fetchStacks(need)
		maps.Copy(facts, got)
	}

	s.idx.mu.Lock()
	defer s.idx.mu.Unlock()
	for _, p := range prs {
		if f, ok := facts[p.Ref()]; ok {
			s.idx.stacks[p.ID] = stackMemo{stack: f.Stack, position: f.Position, updatedAt: p.UpdatedAt, fetchedAt: now}
		}
	}
	for i := range prs {
		m, ok := s.idx.stacks[prs[i].ID]
		if !ok {
			if lookupErr == nil {
				lookupErr = fmt.Errorf("no stack facts for %s#%d", prs[i].Repo, prs[i].Number)
			}
			return nil, lookupErr
		}
		prs[i].Stack, prs[i].StackPosition = m.stack, m.position
	}
	return prs, nil
}

// FetchChecks reads each ref's rollup from the daemon, which keeps the
// focused PRs hot-polled; refs it doesn't answer go to GraphSource. A
// truncated rollup is used as-is: GraphSource reads the same first-100 window.
func (s ForgedSource) FetchChecks(refs []PRRef) (map[PRRef][]Check, error) {
	out := make(map[PRRef][]Check, len(refs))
	var mu sync.Mutex
	o := client.ReadOptions{MaxAge: s.maxAge, Focus: true}
	missed := forEachRef(refs, func(ctx context.Context, ref PRRef) error {
		c, err := s.change(ctx, ref, o)
		if err != nil {
			return err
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
