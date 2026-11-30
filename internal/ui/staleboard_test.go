package ui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/noamsto/prdash/internal/cache"
	"github.com/noamsto/prdash/internal/gh"
)

// rateFake is a RateSource that also reports an active backoff, like
// gh.GraphSource does once a response told it to stop.
type rateFake struct {
	snap  gh.RateSnapshot
	until time.Time
}

func (r rateFake) RateLimit() (gh.RateSnapshot, bool) { return r.snap, true }
func (r rateFake) RateLimitedUntil() time.Time        { return r.until }

func staleModel(c *cache.Cache) Model {
	m := NewModel("/repo", "is:open", c)
	m.SetRepo("o/r")
	m.viewerLogin = "me"
	m.width, m.height = 120, 30
	return m
}

func paintMine(m *Model, prs ...gh.PR) {
	m.setSections(nil, nil, prs, "me")
	m.loaded, m.refreshing = true, false
}

func viewText(m Model) string { return ansi.Strip(m.View().Content) }

func listFailure(m Model, err error) fetchFailedMsg {
	return fetchFailedMsg{err: err, mode: "pr", filter: m.filter}
}

func landFailure(t *testing.T, m Model, msg fetchFailedMsg) Model {
	t.Helper()
	got, _ := m.Update(msg)
	return got.(Model)
}

func TestFetchErrorKeepsRowsAndShowsHint(t *testing.T) {
	m := staleModel(nil)
	paintMine(&m, mePR("o/r", 1), mePR("o/r", 2))

	m = landFailure(t, m, listFailure(m, errors.New("search down")))

	if m.section.Len() != 2 {
		t.Errorf("rows = %d, want the 2 on screen kept", m.section.Len())
	}
	v := viewText(m)
	if !strings.Contains(v, "stale") || !strings.Contains(v, "search down") {
		t.Errorf("view lacks the stale hint with the error:\n%s", v)
	}
	if m.err != nil {
		t.Errorf("err = %v, want nil while rows are shown", m.err)
	}

	got, _ := m.Update(prsFetchedMsg{prs: []gh.PR{mePR("o/r", 1)}})
	if v := viewText(got.(Model)); strings.Contains(v, "stale") || strings.Contains(v, "search down") {
		t.Errorf("a successful fetch must clear the stale hint:\n%s", v)
	}
}

func TestColdSessionHydratesDiskEntryOnFetchError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	key := prKey("o/r", "is:open", openListLimit)
	c1 := cache.Open(path)
	c1.Set(key, mustJSON(t, []gh.PR{mePR("o/r", 1)}))
	c1.Invalidate(key)
	c1.Flush()

	m := staleModel(cache.Open(path))
	m.Hydrate()
	if m.section.Len() != 0 {
		t.Fatalf("a Stale entry hydrated %d rows at launch, want 0", m.section.Len())
	}

	m = landFailure(t, m, fetchFailedMsg{err: errors.New("search down"), mode: "pr", filter: m.filter, replace: true})

	if m.section.Len() != 1 {
		t.Errorf("rows = %d, want the 1 peeked from disk", m.section.Len())
	}
	if v := viewText(m); !strings.Contains(v, "stale") {
		t.Errorf("view lacks the stale hint:\n%s", v)
	}
}

func TestNoRowsNoDiskShowsErrorScreen(t *testing.T) {
	t.Run("empty cache", func(t *testing.T) {
		m := landFailure(t, staleModel(cache.Open(filepath.Join(t.TempDir(), "c.json"))), fetchFailedMsg{err: errors.New("search down"), mode: "pr", filter: "is:open", replace: true})
		if m.err == nil {
			t.Fatal("err = nil, want the error screen")
		}
		if v := viewText(m); !strings.Contains(v, "Error: search down") {
			t.Errorf("view lacks the error screen:\n%s", v)
		}
	})
	t.Run("peeked entries hold no rows", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "c.json")
		key := prKey("o/r", "is:open", openListLimit)
		c1 := cache.Open(path)
		c1.Set(key, mustJSON(t, []gh.PR{}))
		c1.Invalidate(key)
		c1.Flush()

		m := staleModel(cache.Open(path))
		m = landFailure(t, m, fetchFailedMsg{err: errors.New("search down"), mode: "pr", filter: "is:open", replace: true})
		if m.err == nil {
			t.Fatal("err = nil, want the error screen, never an empty stale board")
		}
		if v := viewText(m); !strings.Contains(v, "Error: search down") || strings.Contains(v, "stale") {
			t.Errorf("view = %s", v)
		}
	})
}

// The owner's disk state: the repo's three sections keys hold [] (not stale)
// and the cross key holds rows.
func TestOwnersDiskStateKeepsCrossRowsOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	cross := repoPR("c/d", 9, "zed", "2026-01-01")
	c1 := cache.Open(path)
	for _, k := range []string{
		prKey("o/r", searchFor("pr", "open", reviewBody), defaultLimit),
		prKey("o/r", searchFor("pr", "open", reviewedBody), defaultLimit),
		prKey("o/r", "is:open", openListLimit),
	} {
		c1.Set(k, mustJSON(t, []gh.PR{}))
	}
	c1.Set(prKey("o/r", crossRepoFilter, crossRepoLimit), mustJSON(t, []gh.PR{cross}))
	c1.Flush()

	m := staleModel(cache.Open(path))
	m.SetCrossRepoSource(&fakeCrossSource{})
	m.Hydrate()
	if m.section.Len() == 0 {
		t.Fatal("hydrate painted no cross rows")
	}

	m = landFailure(t, m, fetchFailedMsg{err: errors.New("search down"), mode: "pr", filter: searchFor("pr", "open", ""), replace: true})

	if m.section.Len() == 0 {
		t.Error("cross rows dropped on error")
	}
	v := viewText(m)
	if !strings.Contains(v, "pr zed") || !strings.Contains(v, "stale") || !strings.Contains(v, "search down") {
		t.Errorf("view lacks the cross rows or the stale hint:\n%s", v)
	}
}

func rateLimitedBoard(t *testing.T) (Model, time.Time) {
	t.Helper()
	until := time.Now().Add(15 * time.Minute).Truncate(time.Minute)
	m := staleModel(nil)
	m.SetRateSource(rateFake{snap: gh.RateSnapshot{Limit: 5000, Remaining: 4000}, until: until})
	paintMine(&m, mePR("o/r", 1))
	m = landFailure(t, m, listFailure(m, errors.New("API rate limit already exceeded for user ID 1")))
	return m, until
}

func TestRateLimitShowsRetryTime(t *testing.T) {
	m, until := rateLimitedBoard(t)
	want := "rate limited, retrying at " + until.Format("15:04")
	if v := viewText(m); !strings.Contains(v, want) {
		t.Errorf("view lacks %q:\n%s", want, v)
	}
	if m.err != nil {
		t.Errorf("err = %v, want nil while rows are shown", m.err)
	}
}

func TestRateLimitSuppressesBackgroundRefresh(t *testing.T) {
	m, until := rateLimitedBoard(t)
	fc := &fakeChecksSource{}
	m.SetChecksSource(fc)
	m.SetPRSource(halfFailPRSource{})
	paintMine(&m, gh.PR{Number: 1, Title: "pr me", State: "OPEN", StatusCheckRollup: pending(), Repo: "o/r"})
	m.polling = true

	_, cmd := m.Update(checksPollMsg{})
	if cmd == nil {
		t.Error("the poll loop must keep ticking")
	}
	collectMsgs(t, cmd)
	if len(fc.got) != 0 {
		t.Errorf("FetchChecks called %d times while rate limited, want 0", len(fc.got))
	}

	if cmd := m.backgroundRefresh(); cmd != nil {
		t.Error("backgroundRefresh must return nil while rate limited")
	}

	m.refreshing = false
	msgs := collectMsgs(t, m.refreshCmd(true))
	msgOf[sectionsFetchedMsg](t, msgs)

	got, cmd := m.Update(rateRetryMsg{until: until.Add(time.Minute)})
	m = got.(Model)
	if cmd != nil {
		t.Error("a retry tick for a superseded backoff must be ignored")
	}

	got, cmd = m.Update(rateRetryMsg{until: until})
	m = got.(Model)
	msgOf[sectionsFetchedMsg](t, collectMsgs(t, cmd))
	m.refreshing = false
	if m.backgroundRefresh() == nil {
		t.Error("backoff must be cleared once the retry fires")
	}
}

func TestHeaderKeepsStaleMarkerWithinWidth(t *testing.T) {
	badges := map[string]*actionStat{
		"none": nil,
		"fail": {settled: true, err: errors.New("x"), fail: "merge failed: branch protection prevents this"},
		"run":  {run: "merging 3 PRs"},
		"ok":   {settled: true, ok: "merged 3 PRs"},
	}
	repos := []string{"acme-corporation/platform-services-monorepo", "noamsto/nix-amd-ai"}
	for _, repo := range repos {
		for _, width := range []int{40, 60, 80, 120} {
			for _, limited := range []bool{false, true} {
				for _, selected := range []bool{false, true} {
					for badgeName, badge := range badges {
						m := staleModel(nil)
						m.SetRepo(repo)
						m.width = width
						m.fetchErr = errors.New("search down")
						until := time.Now().Add(15 * time.Minute).Truncate(time.Minute)
						if limited {
							m.rateUntil = until
						}
						m.actionStatus = badge
						if selected {
							for i := 1; i <= 3; i++ {
								m.sel.toggle(i)
							}
						}
						h := m.header()
						plain := ansi.Strip(h)
						name := fmt.Sprintf("%s w=%d limited=%v sel=%v badge=%s", repo, width, limited, selected, badgeName)
						if w := lipgloss.Width(h); w > width {
							t.Errorf("%s: header width %d > %d: %q", name, w, width, plain)
						}
						if lipgloss.Height(h) != 1 {
							t.Errorf("%s: header height %d, want 1", name, lipgloss.Height(h))
						}
						if minW := map[bool]int{false: 30, true: 38}[selected]; width >= minW && !strings.Contains(plain, "stale") {
							t.Errorf("%s: header lacks stale marker: %q", name, plain)
						}
						if limited && width >= 80 && !strings.Contains(plain, until.Format("15:04")) {
							t.Errorf("%s: header lacks retry time %s: %q", name, until.Format("15:04"), plain)
						}
					}
				}
			}
		}
	}
}

func TestFetchLandingClearsRateBackoff(t *testing.T) {
	m, _ := rateLimitedBoard(t)
	if !m.rateLimited() {
		t.Fatal("setup: board should be rate limited")
	}
	got, _ := m.Update(prsFetchedMsg{prs: []gh.PR{mePR("o/r", 1)}})
	m = got.(Model)
	if cmd := m.backgroundRefresh(); cmd == nil {
		t.Error("backgroundRefresh = nil after a fetch landed, want the backoff cleared")
	}
}

func TestOtherRepoRefreshKeepsLaunchRepoStaleMark(t *testing.T) {
	m, until := rateLimitedBoard(t)
	if m.fetchErr == nil || m.rateUntil.IsZero() {
		t.Fatal("setup: board should carry fetchErr and rateUntil")
	}

	got, _ := m.Update(sectionsFetchedMsg{state: "open", repo: "other/repo", replace: true, crossOK: true})
	m = got.(Model)
	if m.fetchErr == nil || !m.rateUntil.Equal(until) {
		t.Errorf("fetchErr=%v rateUntil=%v after another repo's refresh, want the launch repo's stale mark and backoff kept", m.fetchErr, m.rateUntil)
	}
	if m.err != nil {
		t.Errorf("err = %v, want nil", m.err)
	}

	got, _ = m.Update(sectionsFetchedMsg{state: "open", repo: "o/r", replace: true, crossOK: true})
	m = got.(Model)
	if m.fetchErr != nil || !m.rateUntil.IsZero() {
		t.Errorf("fetchErr=%v rateUntil=%v after the launch repo refreshed, want both cleared", m.fetchErr, m.rateUntil)
	}
}
