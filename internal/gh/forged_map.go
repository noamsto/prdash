package gh

import (
	"slices"
	"strings"
	"time"

	"github.com/noamsto/forged/forge"
)

// forgedMaxLabels matches GraphSource's labels(first: 20).
const forgedMaxLabels = 20

func mapForgedPR(c forge.Change) PR {
	p := PR{
		ID:                c.ID,
		Repo:              c.Repo.Owner + "/" + c.Repo.Name,
		Number:            c.Number,
		Title:             c.Title,
		Body:              c.Body,
		URL:               c.URL,
		State:             strings.ToUpper(string(c.State)),
		IsDraft:           c.Draft,
		HeadRefName:       c.Head.Ref,
		BaseRefName:       c.Base.Ref,
		IsCrossRepository: c.IsCrossRepository,
		Mergeable:         mapForgedMergeable(c.Mergeable),
		MergeStateStatus:  strings.ToUpper(c.MergeState),
		UpdatedAt:         c.UpdatedAt,
		MergedAt:          c.MergedAt,
		ClosedAt:          c.ClosedAt,
		Additions:         c.Additions,
		Deletions:         c.Deletions,
		ChangedFiles:      c.ChangedFiles,
	}
	if c.ReviewDecision != forge.ReviewNone {
		p.ReviewDecision = strings.ToUpper(string(c.ReviewDecision))
	}
	// Same "app/" prefix mapPR adds for GraphQL Bot actors.
	p.Author.Login = c.Author.Login
	if c.Author.IsBot && c.Author.Login != "" {
		p.Author.Login = "app/" + c.Author.Login
	}
	if c.AutoMerge != nil {
		p.AutoMergeRequest = &AutoMergeRequest{MergeMethod: strings.ToUpper(c.AutoMerge.Method)}
	}
	for i, l := range c.Labels {
		if i == forgedMaxLabels {
			break
		}
		p.Labels = append(p.Labels, Label{Name: l.Name, Color: l.Color})
	}
	for _, a := range c.Assignees {
		p.Assignees = append(p.Assignees, struct {
			Login string `json:"login"`
		}{Login: a.Login})
	}
	if c.Stack != nil {
		p.Stack = &PRStack{Number: c.Stack.Number, Size: c.Stack.Size, BaseRefName: c.Stack.BaseRef}
		p.StackPosition = c.Stack.Position
	}
	p.StatusCheckRollup = mapForgedChecks(c.Checks.Runs)
	sanitize(&p)
	return p
}

func mapForgedMergeable(m forge.Mergeable) string {
	switch m {
	case forge.MergeableClean:
		return "MERGEABLE"
	case forge.MergeableConflict:
		return "CONFLICTING"
	default:
		return "UNKNOWN"
	}
}

func mapForgedChecks(runs []forge.CheckRun) []Check {
	checks := make([]Check, 0, len(runs))
	for _, r := range runs {
		checks = append(checks, mapForgedCheck(r))
	}
	sanitize(&checks)
	return checks
}

// mapForgedCheck mirrors mapRollup's output. Forged folds a GitHub EXPECTED
// context into a pending status, so it maps to PENDING here where GraphSource
// keeps EXPECTED (which Check.Result reads as pass).
func mapForgedCheck(r forge.CheckRun) Check {
	if r.Kind == "status" {
		c := Check{Context: r.Name, TargetUrl: r.URL, State: strings.ToUpper(r.Conclusion)}
		if r.Status == "pending" {
			c.State = "PENDING"
		}
		return c
	}
	return Check{
		Name:         r.Name,
		WorkflowName: r.Workflow,
		DetailsUrl:   r.URL,
		Conclusion:   strings.ToUpper(r.Conclusion),
		StartedAt:    formatForgedTime(r.StartedAt),
		CompletedAt:  formatForgedTime(r.CompletedAt),
	}
}

func formatForgedTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func mapForgedState(c forge.Change) ItemState {
	st := ItemState{State: strings.ToUpper(string(c.State)), MergedAt: c.MergedAt, ClosedAt: c.ClosedAt}
	sanitize(&st)
	return st
}

func conversationTruncated(c forge.Change) bool {
	cv := c.Conversation
	if cv == nil || c.ReviewsTruncated || cv.ThreadsTruncated || cv.CommentsTruncated || cv.ReviewsTruncated {
		return true
	}
	return slices.ContainsFunc(cv.ReviewThreads, func(t forge.ReviewThread) bool { return t.CommentsTruncated })
}

// overlayForgedDetail replaces the fields the daemon serves and keeps d's
// files, review requests, latest reviews and review threads (forged's thread
// comments carry no diff hunk, which the thread view renders).
func overlayForgedDetail(d PRDetail, c forge.Change) PRDetail {
	d.MergeStateStatus = strings.ToUpper(c.MergeState)
	d.Mergeable = mapForgedMergeable(c.Mergeable)
	d.IsDraft = c.Draft
	cv := c.Conversation
	d.Comments = nil
	for _, fc := range cv.Comments {
		var cm Comment
		cm.Author.Login = forgedLogin(fc.Author)
		cm.Body = fc.Body
		cm.CreatedAt = fc.CreatedAt
		d.Comments = append(d.Comments, cm)
	}
	d.Reviews = make([]Review, 0, len(cv.Reviews))
	for _, fr := range cv.Reviews {
		var rv Review
		rv.Author.Login = forgedLogin(fr.Author)
		rv.Body = fr.Body
		rv.State = strings.ToUpper(fr.State)
		rv.SubmittedAt = fr.SubmittedAt
		d.Reviews = append(d.Reviews, rv)
	}
	sanitize(&d)
	return d
}

// forgedLogin adds the "app/" prefix actorLogin gives GraphQL Bot actors.
func forgedLogin(a forge.Actor) string {
	if a.IsBot && a.Login != "" {
		return "app/" + a.Login
	}
	return a.Login
}
