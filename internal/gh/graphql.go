package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/shurcooL/githubv4"
	"golang.org/x/oauth2"
)

const githubGraphQLURL = "https://api.github.com/graphql"

// gqlInt narrows an int to githubv4's int32 without wrapping. Page sizes and
// issue numbers are small, so the clamp only guards a pathological caller.
func gqlInt(n int) githubv4.Int {
	return githubv4.Int(min(max(n, 0), math.MaxInt32)) //nolint:gosec // G115: clamped to int32 range on the line above
}

// graphTimeout bounds every githubv4 request so a stalled network call surfaces
// as a fetch error instead of hanging the UI on "Loading…".
const graphTimeout = 20 * time.Second

// GraphSource fetches PR and issue data straight from GitHub's GraphQL API,
// skipping the per-call `gh` subprocess. It implements PRSource (list),
// DetailSource (batched per-PR detail), IssueSource (list),
// IssueDetailSource (per-issue detail), ViewerSource (authenticated login),
// MembersSource (assignable users), MutationSource (PR mutations),
// ActionsSource (Actions rerun/job-log REST calls), StackSource (stack lookup),
// and RateSource (rate-limit budgets). repo is owner/name.
type GraphSource struct {
	repo    string
	http    *http.Client // for raw aliased detail queries and REST calls
	client  graphClient  // for the typed list query
	token   string       // raw token; actions_rest.go's job-log redirect handling can't reuse http (see its doc comment)
	apiBase string       // REST API origin override; "" ⇒ https://api.github.com. Set only by tests.
	rate    *rateStore   // budgets scraped off responses; a pointer so every value copy shares one store
}

// NewGraphSource builds a GraphSource authenticated with token, as returned by
// `gh auth token`.
func NewGraphSource(token, repo string) GraphSource {
	hc := oauth2.NewClient(context.Background(),
		oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
	hc.Timeout = graphTimeout
	rate := newRateStore()
	hc.Transport = &rateTransport{next: hc.Transport, store: rate}
	return GraphSource{repo: repo, http: hc, client: graphClient{githubv4.NewClient(hc)}, token: token, rate: rate}
}

func (s GraphSource) FetchPRs(filter string, limit int) ([]PR, []byte, error) {
	if s.repo == "" {
		return nil, nil, ErrNoRepo
	}
	return s.fetchSearch(repoPRQuery(s.repo, filter), limit)
}

// repoPRQuery is the FetchPRs search query. gh pr list --search implicitly
// scopes to the repo and to PRs; the raw search API needs both qualifiers
// spelled out.
func repoPRQuery(repo, filter string) string {
	return fmt.Sprintf("repo:%s is:pr %s", repo, filter)
}

// FetchCrossRepoPRs lists PRs matching filter in every repo except s.repo that
// the viewer authored or that live under their account (every repo when s.repo
// is empty). GitHub search can't OR author: with user:, so the two searches
// share one aliased request and merge here: deduped by PR, newest first, capped
// at limit.
func (s GraphSource) FetchCrossRepoPRs(filter string, limit int) (prs []PR, raw []byte, err error) {
	authoredQ, ownedQ := crossRepoQueries(s.repo, filter)
	var res struct {
		Authored struct {
			Nodes []struct {
				PR qlPR `graphql:"... on PullRequest"`
			}
		} `graphql:"authored: search(query: $authored, type: ISSUE, first: $limit)"`
		Owned struct {
			Nodes []struct {
				PR qlPR `graphql:"... on PullRequest"`
			}
		} `graphql:"owned: search(query: $owned, type: ISSUE, first: $limit)"`
	}
	vars := map[string]any{
		"authored": githubv4.String(authoredQ),
		"owned":    githubv4.String(ownedQ),
		"limit":    gqlInt(limit),
	}
	if err := s.client.Query(context.Background(), &res, vars); err != nil {
		return nil, nil, err
	}
	authored := make([]PR, 0, len(res.Authored.Nodes))
	for _, n := range res.Authored.Nodes {
		authored = append(authored, mapPR(n.PR))
	}
	owned := make([]PR, 0, len(res.Owned.Nodes))
	for _, n := range res.Owned.Nodes {
		owned = append(owned, mapPR(n.PR))
	}
	merged := mergeCrossRepo(limit, authored, owned)
	raw, err = json.Marshal(merged)
	if err != nil {
		return nil, nil, err
	}
	return merged, raw, nil
}

// crossRepoQueries builds the two search queries FetchCrossRepoPRs runs: PRs
// the viewer authored and PRs under their account, outside repo when set.
func crossRepoQueries(repo, filter string) (authored, owned string) {
	base := "is:pr " + filter
	if repo != "" {
		base = fmt.Sprintf("is:pr -repo:%s %s", repo, filter)
	}
	return base + " author:@me", base + " user:@me"
}

// mergeCrossRepo dedupes lists by PR (first occurrence wins), sorts newest
// first and caps at limit.
func mergeCrossRepo(limit int, lists ...[]PR) []PR {
	seen := map[PRRef]bool{}
	merged := []PR{}
	for _, list := range lists {
		for _, p := range list {
			if seen[p.Ref()] {
				continue
			}
			seen[p.Ref()] = true
			merged = append(merged, p)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].UpdatedAt.After(merged[j].UpdatedAt) })
	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

func (s GraphSource) fetchSearch(q string, limit int) ([]PR, []byte, error) {
	prs, err := s.search(context.Background(), q, limit)
	if err != nil {
		return nil, nil, err
	}
	// The cache stores the marshalled []PR; the hydrate path (json.Unmarshal
	// into []PR) round-trips it back unchanged.
	raw, err := json.Marshal(prs)
	if err != nil {
		return nil, nil, err
	}
	return prs, raw, nil
}

// qlStack / qlStackEntry are GitHub's stacked-PR fields. Both are OBJECT fields
// whose selected members are scalars — not connections — so they add no GraphQL
// cost. Deliberately omits stack.entries, which IS a connection and is
// unnecessary: every open member is already in the same search result.
type qlStack struct {
	Number      int
	Size        int
	BaseRefName string
}

type qlStackEntry struct {
	Position int
}

// qlPR is the githubv4 shape of one search result, covering exactly the fields
// mapPR copies into gh.PR. The statusCheckRollup union is flattened into
// []Check by mapPR.
type qlPR struct {
	ID                string `graphql:"id"`
	Number            int
	Title             string
	Body              string
	URL               string `graphql:"url"`
	State             string
	IsDraft           bool
	HeadRefName       string
	BaseRefName       string
	IsCrossRepository bool
	Repository        struct{ NameWithOwner string }
	ReviewDecision    string
	Mergeable         string
	MergeStateStatus  string
	Additions         int
	Deletions         int
	ChangedFiles      int
	Stack             *qlStack
	StackEntry        *qlStackEntry
	UpdatedAt         githubv4.DateTime
	MergedAt          *githubv4.DateTime
	ClosedAt          *githubv4.DateTime
	Author            struct {
		Login    string
		Typename string `graphql:"__typename"`
	}
	AutoMergeRequest *struct{ MergeMethod string }
	Labels           struct {
		Nodes []struct{ Name, Color string }
	} `graphql:"labels(first: 20)"`
	Assignees struct {
		Nodes []struct{ Login string }
	} `graphql:"assignees(first: 20)"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *qlRollup
			}
		}
	} `graphql:"commits(last: 1)"`
}

type qlRollup struct {
	Contexts struct {
		Nodes []qlCheckNode
	} `graphql:"contexts(first: 100)"`
}

// qlCheckNode is one entry of the statusCheckRollup union. githubv4 populates
// whichever inline fragment matched; __typename says which.
type qlCheckNode struct {
	Typename string `graphql:"__typename"`
	CheckRun struct {
		Name        string
		Conclusion  string
		DetailsURL  string `graphql:"detailsUrl"`
		StartedAt   *githubv4.DateTime
		CompletedAt *githubv4.DateTime
		CheckSuite  struct {
			WorkflowRun *struct {
				Workflow struct{ Name string }
			}
		}
	} `graphql:"... on CheckRun"`
	StatusContext struct {
		Context   string
		State     string
		TargetURL string `graphql:"targetUrl"`
	} `graphql:"... on StatusContext"`
}

func (s GraphSource) search(ctx context.Context, q string, limit int) ([]PR, error) {
	var res struct {
		Search struct {
			Nodes []struct {
				PR qlPR `graphql:"... on PullRequest"`
			}
		} `graphql:"search(query: $q, type: ISSUE, first: $limit)"`
	}
	vars := map[string]any{
		"q":     githubv4.String(q),
		"limit": gqlInt(limit),
	}
	if err := s.client.Query(ctx, &res, vars); err != nil {
		return nil, err
	}
	prs := make([]PR, 0, len(res.Search.Nodes))
	for _, n := range res.Search.Nodes {
		prs = append(prs, mapPR(n.PR))
	}
	return prs, nil
}

func mapPR(g qlPR) PR {
	p := PR{
		ID:                g.ID,
		Repo:              g.Repository.NameWithOwner,
		Number:            g.Number,
		Title:             g.Title,
		Body:              g.Body,
		URL:               g.URL,
		State:             g.State,
		IsDraft:           g.IsDraft,
		HeadRefName:       g.HeadRefName,
		BaseRefName:       g.BaseRefName,
		IsCrossRepository: g.IsCrossRepository,
		ReviewDecision:    g.ReviewDecision,
		Mergeable:         g.Mergeable,
		MergeStateStatus:  g.MergeStateStatus,
		UpdatedAt:         g.UpdatedAt.Time,
		Additions:         g.Additions,
		Deletions:         g.Deletions,
		ChangedFiles:      g.ChangedFiles,
	}
	// gh reports GitHub App actors (dependabot, etc.) with an "app/" prefix;
	// the GraphQL Bot actor's login has none, so add it to match.
	p.Author.Login = g.Author.Login
	if g.Author.Typename == "Bot" && g.Author.Login != "" {
		p.Author.Login = "app/" + g.Author.Login
	}
	if g.MergedAt != nil {
		p.MergedAt = g.MergedAt.Time
	}
	if g.ClosedAt != nil {
		p.ClosedAt = g.ClosedAt.Time
	}
	if g.AutoMergeRequest != nil {
		p.AutoMergeRequest = &AutoMergeRequest{MergeMethod: g.AutoMergeRequest.MergeMethod}
	}
	if g.Stack != nil {
		p.Stack = &PRStack{Number: g.Stack.Number, Size: g.Stack.Size, BaseRefName: g.Stack.BaseRefName}
	}
	if g.StackEntry != nil {
		p.StackPosition = g.StackEntry.Position
	}
	for _, l := range g.Labels.Nodes {
		p.Labels = append(p.Labels, Label{Name: l.Name, Color: l.Color})
	}
	for _, a := range g.Assignees.Nodes {
		p.Assignees = append(p.Assignees, struct {
			Login string `json:"login"`
		}{Login: a.Login})
	}
	p.StatusCheckRollup = mapRollup(g)
	sanitize(&p)
	return p
}

// mapRollup flattens the last commit's rollup union into []Check, matching the
// field layout `gh pr list --json statusCheckRollup` emits: CheckRuns carry a
// name/conclusion/workflowName, StatusContexts a context/state — the two halves
// Check.Result and Check.Label already switch on.
func mapRollup(g qlPR) []Check {
	checks := []Check{}
	for _, cn := range g.Commits.Nodes {
		rollup := cn.Commit.StatusCheckRollup
		if rollup == nil {
			continue
		}
		for _, n := range rollup.Contexts.Nodes {
			switch n.Typename {
			case "CheckRun":
				c := Check{
					Name:       n.CheckRun.Name,
					Conclusion: n.CheckRun.Conclusion,
					DetailsUrl: n.CheckRun.DetailsURL,
				}
				if n.CheckRun.StartedAt != nil {
					c.StartedAt = n.CheckRun.StartedAt.Format(time.RFC3339)
				}
				if n.CheckRun.CompletedAt != nil {
					c.CompletedAt = n.CheckRun.CompletedAt.Format(time.RFC3339)
				}
				if wr := n.CheckRun.CheckSuite.WorkflowRun; wr != nil {
					c.WorkflowName = wr.Workflow.Name
				}
				checks = append(checks, c)
			case "StatusContext":
				checks = append(checks, Check{
					Context:   n.StatusContext.Context,
					State:     n.StatusContext.State,
					TargetUrl: n.StatusContext.TargetURL,
				})
			}
		}
	}
	return checks
}
