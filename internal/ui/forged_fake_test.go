package ui

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"

	"github.com/noamsto/prdash/internal/cache"
	"github.com/noamsto/prdash/internal/gh"
)

// maxAgeLog records the max_age query value of every /v1/search the fake
// daemon serves; "" means the parameter was absent (daemon default).
type maxAgeLog struct {
	mu      sync.Mutex
	ages    []string
	queries []string
}

func (l *maxAgeLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ages...)
}

func (l *maxAgeLog) searches() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.queries...)
}

// forgedSourceRecordingMaxAge builds a ForgedSource over a fake daemon that
// answers every search with no rows.
func forgedSourceRecordingMaxAge(t *testing.T, repo string) (gh.ForgedSource, *maxAgeLog) {
	t.Helper()
	return forgedSourceServing(t, repo)
}

// forgedSourceServing builds a ForgedSource over a fake daemon that answers
// every search with changes. The socket lives in a short temp dir because unix
// socket paths are capped near 108 bytes.
func forgedSourceServing(t *testing.T, repo string, changes ...forge.Change) (gh.ForgedSource, *maxAgeLog) {
	t.Helper()
	if changes == nil {
		changes = []forge.Change{}
	}
	d, err := os.MkdirTemp("", "fgd")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(d, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	log := &maxAgeLog{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/search", func(w http.ResponseWriter, r *http.Request) {
		log.mu.Lock()
		log.ages = append(log.ages, r.URL.Query().Get("max_age"))
		log.queries = append(log.queries, r.URL.Query().Get("q"))
		log.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"changes": changes})
	})
	srv := httptest.NewUnstartedServer(mux)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		_ = os.RemoveAll(d)
	})
	return gh.NewForgedSource(gh.NewGraphSource("", repo), client.New(sock)), log
}

func TestReplaceFetchReadsFreshThroughForged(t *testing.T) {
	cases := []struct {
		name     string
		repoless bool
		wantN    int
		run      func(m Model, replace bool) tea.Cmd
	}{
		{"fetchCmd", false, 1, func(m Model, r bool) tea.Cmd { return m.fetchCmd("is:open", r) }},
		{"sectionsFetchCmd", false, 5, func(m Model, r bool) tea.Cmd { return m.sectionsFetchCmd(r) }},
		{"noRepoSectionsFetchCmd", true, 2, func(m Model, r bool) tea.Cmd { return m.noRepoSectionsFetchCmd(r) }},
	}
	for _, tc := range cases {
		for _, replace := range []bool{true, false} {
			name := tc.name + "/background"
			want := ""
			if replace {
				name = tc.name + "/replace"
				want = "0s"
			}
			t.Run(name, func(t *testing.T) {
				src, log := forgedSourceRecordingMaxAge(t, "a/x")
				m := NewModel("/repo", "is:open", nil)
				m.SetRepo("a/x")
				m.repoless = tc.repoless
				m.SetPRSource(src)
				m.SetCrossRepoSource(src)
				tc.run(m, replace)()
				ages := log.snapshot()
				if len(ages) != tc.wantN {
					t.Fatalf("searches = %v, want %d", ages, tc.wantN)
				}
				for _, a := range ages {
					if a != want {
						t.Errorf("max_age = %q, want %q", a, want)
					}
				}
			})
		}
	}
}

// TestForgedServedListPersistsAcrossSessions: a list the daemon served must
// reach the disk cache and paint a fresh session's board.
func TestForgedServedListPersistsAcrossSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results-cache.json")
	repo, _ := forge.ParseRepo("a/x")
	src, _ := forgedSourceServing(t, "a/x", forge.Change{
		ID: "PR_7", Repo: repo, Number: 7, Title: "served", State: forge.StateOpen,
		URL: "https://github.com/a/x/pull/7", UpdatedAt: time.Now(),
	})

	c := cache.Open(path)
	m := NewModel("/repo", "is:open", c)
	m.SetRepo("a/x")
	m.SetPRSource(src)
	got, _ := m.Update(m.sectionsFetchCmd(true)())
	if n := got.(Model).section.Len(); n != 1 {
		t.Fatalf("session one shows %d rows, want 1", n)
	}
	c.Flush()

	m2 := NewModel("/repo", "is:open", cache.Open(path))
	m2.SetRepo("a/x")
	m2.Hydrate()
	if n := m2.section.Len(); n != 1 {
		t.Errorf("fresh session hydrates %d rows, want 1", n)
	}
}
