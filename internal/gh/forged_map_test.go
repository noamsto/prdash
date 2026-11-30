package gh

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/noamsto/forged/forge"
	"github.com/shurcooL/githubv4"
)

var (
	tUpdated   = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	tMerged    = time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC)
	tClosed    = time.Date(2026, 3, 2, 11, 0, 5, 0, time.UTC)
	tStarted   = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	tCompleted = time.Date(2026, 3, 1, 9, 5, 0, 0, time.UTC)
)

func fullChange() forge.Change {
	c := forge.Change{
		ID:                "PR_1",
		Repo:              forge.RepoRef{Forge: "github", Host: "github.com", Owner: "o", Name: "r"},
		Number:            7,
		URL:               "https://github.com/o/r/pull/7",
		Title:             "Add thing",
		Author:            forge.Actor{Login: "alice"},
		State:             forge.StateMerged,
		Draft:             true,
		Labels:            []forge.Label{{Name: "bug", Color: "ff0000"}},
		Assignees:         []forge.Actor{{Login: "bob"}, {Login: "carol"}},
		Mergeable:         forge.MergeableClean,
		MergeState:        "blocked",
		ReviewDecision:    forge.ReviewApproved,
		UpdatedAt:         tUpdated,
		MergedAt:          tMerged,
		ClosedAt:          tClosed,
		IsCrossRepository: true,
		Body:              "body text",
		Additions:         10,
		Deletions:         2,
		ChangedFiles:      3,
	}
	c.Head.Ref, c.Base.Ref = "feat", "main"
	return c
}

func TestMapForgedPR_Fields(t *testing.T) {
	p := mapForgedPR(fullChange())
	if p.ID != "PR_1" || p.Repo != "o/r" || p.Number != 7 || p.Title != "Add thing" ||
		p.Body != "body text" || p.URL != "https://github.com/o/r/pull/7" {
		t.Errorf("identity fields: %+v", p)
	}
	if p.State != "MERGED" || !p.IsDraft || p.HeadRefName != "feat" || p.BaseRefName != "main" || !p.IsCrossRepository {
		t.Errorf("state/branch fields: %+v", p)
	}
	if p.ReviewDecision != "APPROVED" || p.Mergeable != "MERGEABLE" || p.MergeStateStatus != "BLOCKED" {
		t.Errorf("review/merge fields: %+v", p)
	}
	if !p.UpdatedAt.Equal(tUpdated) || !p.MergedAt.Equal(tMerged) || !p.ClosedAt.Equal(tClosed) {
		t.Errorf("times: %v %v %v", p.UpdatedAt, p.MergedAt, p.ClosedAt)
	}
	if p.Additions != 10 || p.Deletions != 2 || p.ChangedFiles != 3 {
		t.Errorf("sizes: %+v", p)
	}
	if len(p.Assignees) != 2 || p.Assignees[0].Login != "bob" || p.Assignees[1].Login != "carol" {
		t.Errorf("assignees: %+v", p.Assignees)
	}
	if !reflect.DeepEqual(p.Labels, []Label{{Name: "bug", Color: "ff0000"}}) {
		t.Errorf("labels: %+v", p.Labels)
	}
	if p.Stack != nil || p.StackPosition != 0 {
		t.Errorf("non-stacked change must have no stack: %+v %d", p.Stack, p.StackPosition)
	}
}

func TestMapForgedPR_Stack(t *testing.T) {
	p := mapForgedPR(forge.Change{Stack: &forge.Stack{Number: 3, Size: 2, BaseRef: "main", Position: 2}})
	if want := (&PRStack{Number: 3, Size: 2, BaseRefName: "main"}); !reflect.DeepEqual(p.Stack, want) || p.StackPosition != 2 {
		t.Errorf("stack = %+v position %d", p.Stack, p.StackPosition)
	}
}

func TestMapForgedPR_Enums(t *testing.T) {
	for in, want := range map[forge.State]string{forge.StateOpen: "OPEN", forge.StateClosed: "CLOSED", forge.StateMerged: "MERGED"} {
		c := fullChange()
		c.State = in
		if got := mapForgedPR(c).State; got != want {
			t.Errorf("state %q: got %q want %q", in, got, want)
		}
	}
	for in, want := range map[forge.ReviewDecision]string{
		forge.ReviewApproved: "APPROVED", forge.ReviewChangesRequested: "CHANGES_REQUESTED",
		forge.ReviewRequired: "REVIEW_REQUIRED", forge.ReviewNone: "",
	} {
		c := fullChange()
		c.ReviewDecision = in
		if got := mapForgedPR(c).ReviewDecision; got != want {
			t.Errorf("review %q: got %q want %q", in, got, want)
		}
	}
	for in, want := range map[forge.Mergeable]string{
		forge.MergeableClean: "MERGEABLE", forge.MergeableConflict: "CONFLICTING", forge.MergeableUnknown: "UNKNOWN",
	} {
		c := fullChange()
		c.Mergeable = in
		if got := mapForgedPR(c).Mergeable; got != want {
			t.Errorf("mergeable %q: got %q want %q", in, got, want)
		}
	}
}

func TestMapForgedPR_Author(t *testing.T) {
	for name, tc := range map[string]struct {
		in   forge.Actor
		want string
	}{
		"bot":       {forge.Actor{Login: "dependabot", IsBot: true}, "app/dependabot"},
		"human":     {forge.Actor{Login: "alice"}, "alice"},
		"bot empty": {forge.Actor{IsBot: true}, ""},
	} {
		c := fullChange()
		c.Author = tc.in
		if got := mapForgedPR(c).Author.Login; got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}

func TestMapForgedPR_AutoMerge(t *testing.T) {
	c := fullChange()
	c.AutoMerge = &forge.AutoMerge{Method: "squash"}
	if got := mapForgedPR(c).AutoMergeRequest; got == nil || got.MergeMethod != "SQUASH" {
		t.Errorf("auto-merge: %+v", got)
	}
	c.AutoMerge = nil
	if got := mapForgedPR(c).AutoMergeRequest; got != nil {
		t.Errorf("nil auto-merge mapped to %+v", got)
	}
}

func TestMapForgedPR_LabelsCapped(t *testing.T) {
	c := fullChange()
	c.Labels = nil
	for i := range 25 {
		c.Labels = append(c.Labels, forge.Label{Name: fmt.Sprintf("l%d", i), Color: "000000"})
	}
	got := mapForgedPR(c).Labels
	if len(got) != 20 || got[0].Name != "l0" || got[19].Name != "l19" {
		t.Errorf("labels not capped to the first 20: len=%d", len(got))
	}
}

func TestMapForgedPR_EmptyRunsNonNil(t *testing.T) {
	c := fullChange()
	c.Checks = forge.Checks{}
	p := mapForgedPR(c)
	if p.StatusCheckRollup == nil || len(p.StatusCheckRollup) != 0 {
		t.Fatalf("rollup = %#v, want non-nil empty", p.StatusCheckRollup)
	}
	b, err := json.Marshal(p.StatusCheckRollup)
	if err != nil || string(b) != "[]" {
		t.Errorf("json = %s, %v", b, err)
	}
}

func TestMapForgedPR_Sanitizes(t *testing.T) {
	c := fullChange()
	c.Title = "\x1b[31mred\x1b[0m title"
	var ql qlPR
	ql.Title = c.Title
	got, want := mapForgedPR(c).Title, mapPR(ql).Title
	if got != want || got != "red title" {
		t.Errorf("title = %q, mapPR gives %q", got, want)
	}
}

func TestMapForgedCheck(t *testing.T) {
	done := mapForgedCheck(forge.CheckRun{
		Kind: "check", Name: "build", Workflow: "CI", URL: "https://x/job/1",
		Status: "completed", Conclusion: "success", StartedAt: tStarted, CompletedAt: tCompleted,
	})
	wantDone := Check{
		Name: "build", WorkflowName: "CI", DetailsUrl: "https://x/job/1", Conclusion: "SUCCESS",
		StartedAt: tStarted.Format(time.RFC3339), CompletedAt: tCompleted.Format(time.RFC3339),
	}
	if done != wantDone {
		t.Errorf("completed check = %+v, want %+v", done, wantDone)
	}

	running := mapForgedCheck(forge.CheckRun{Kind: "check", Name: "build", Status: "in_progress", StartedAt: tStarted})
	if running.Conclusion != "" || running.CompletedAt != "" || running.Result() != "pending" {
		t.Errorf("in-progress check = %+v (result %q)", running, running.Result())
	}

	failed := mapForgedCheck(forge.CheckRun{
		Kind: "status", Name: "ci/ext", URL: "https://ext", Status: "completed", Conclusion: "failure", StartedAt: tStarted,
	})
	wantFailed := Check{Context: "ci/ext", TargetUrl: "https://ext", State: "FAILURE"}
	if failed != wantFailed {
		t.Errorf("failed status = %+v, want %+v", failed, wantFailed)
	}

	pending := mapForgedCheck(forge.CheckRun{Kind: "status", Name: "ci/ext", Status: "pending"})
	if pending.State != "PENDING" {
		t.Errorf("pending status = %+v", pending)
	}
}

// A GitHub EXPECTED context reaches prdash from forged as a pending status
// (forged folds EXPECTED into pending). GraphSource keeps "EXPECTED", which
// Check.Result treats as pass; the forged path deliberately reads it as pending.
func TestMapForgedCheck_ExpectedDivergence(t *testing.T) {
	c := mapForgedCheck(forge.CheckRun{Kind: "status", Name: "required", Status: "pending"})
	if c.State != "PENDING" || c.Result() != "pending" {
		t.Errorf("expected context = %+v (result %q), want PENDING/pending", c, c.Result())
	}
}

func TestMapForgedChecks_EmptyNonNil(t *testing.T) {
	got := mapForgedChecks(nil)
	if got == nil || len(got) != 0 {
		t.Errorf("mapForgedChecks(nil) = %#v, want non-nil empty", got)
	}
}

func TestMapForgedState(t *testing.T) {
	c := fullChange()
	want := ItemState{State: "MERGED", MergedAt: tMerged, ClosedAt: tClosed}
	if got := mapForgedState(c); got != want {
		t.Errorf("got %+v want %+v", got, want)
	}
	c.State, c.MergedAt, c.ClosedAt = forge.StateOpen, time.Time{}, time.Time{}
	if got := mapForgedState(c); got != (ItemState{State: "OPEN"}) {
		t.Errorf("open: %+v", got)
	}
}

func TestForgedMapGoldenParity(t *testing.T) {
	ql := qlPR{
		ID: "PR_1", Number: 7, Title: "Add thing", Body: "body text", URL: "https://github.com/o/r/pull/7",
		State: "MERGED", IsDraft: true, HeadRefName: "feat", BaseRefName: "main", IsCrossRepository: true,
		ReviewDecision: "APPROVED", Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED",
		Additions: 10, Deletions: 2, ChangedFiles: 3,
		UpdatedAt: githubv4.DateTime{Time: tUpdated},
		MergedAt:  &githubv4.DateTime{Time: tMerged},
		ClosedAt:  &githubv4.DateTime{Time: tClosed},
	}
	ql.Repository.NameWithOwner = "o/r"
	ql.Author.Login, ql.Author.Typename = "dependabot", "Bot"
	ql.AutoMergeRequest = &struct{ MergeMethod string }{MergeMethod: "SQUASH"}
	ql.Labels.Nodes = []struct{ Name, Color string }{{"bug", "ff0000"}, {"ci", "00ff00"}}
	ql.Assignees.Nodes = []struct{ Login string }{{"bob"}, {"carol"}}

	var run qlCheckNode
	run.Typename = "CheckRun"
	run.CheckRun.Name, run.CheckRun.Conclusion, run.CheckRun.DetailsURL = "build", "SUCCESS", "https://x/job/1"
	run.CheckRun.StartedAt = &githubv4.DateTime{Time: tStarted}
	run.CheckRun.CompletedAt = &githubv4.DateTime{Time: tCompleted}
	run.CheckRun.CheckSuite.WorkflowRun = &struct{ Workflow struct{ Name string } }{}
	run.CheckRun.CheckSuite.WorkflowRun.Workflow.Name = "CI"
	var status qlCheckNode
	status.Typename = "StatusContext"
	status.StatusContext.Context, status.StatusContext.State, status.StatusContext.TargetURL = "ci/ext", "FAILURE", "https://ext"
	ql.Commits.Nodes = append(ql.Commits.Nodes, struct {
		Commit struct{ StatusCheckRollup *qlRollup }
	}{})
	roll := &qlRollup{}
	roll.Contexts.Nodes = []qlCheckNode{run, status}
	ql.Commits.Nodes[0].Commit.StatusCheckRollup = roll

	c := fullChange()
	c.Author = forge.Actor{Login: "dependabot", IsBot: true}
	c.AutoMerge = &forge.AutoMerge{Method: "squash"}
	c.Labels = []forge.Label{{Name: "bug", Color: "ff0000"}, {Name: "ci", Color: "00ff00"}}
	c.Checks = forge.Checks{Rollup: forge.RollupFail, Runs: []forge.CheckRun{
		{Kind: "check", Name: "build", Workflow: "CI", URL: "https://x/job/1", Status: "completed",
			Conclusion: "success", StartedAt: tStarted, CompletedAt: tCompleted},
		{Kind: "status", Name: "ci/ext", URL: "https://ext", Status: "completed", Conclusion: "failure",
			StartedAt: tStarted},
	}}

	want, got := mapPR(ql), mapForgedPR(c)
	if !reflect.DeepEqual(want, got) {
		t.Errorf("parity mismatch\n graph:  %+v\n forged: %+v", want, got)
	}
}
