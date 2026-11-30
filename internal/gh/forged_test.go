package gh

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noamsto/forged/client"
	"github.com/noamsto/forged/forge"
	"github.com/shurcooL/githubv4"
)

// --- fake forged daemon -----------------------------------------------------

type daemonReq struct {
	Path  string
	Query url.Values
	Body  string
}

type daemonLog struct {
	mu   sync.Mutex
	reqs []daemonReq
}

func (l *daemonLog) calls(path string) []daemonReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []daemonReq{}
	for _, r := range l.reqs {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// fakeHandlers overrides the daemon's endpoints; a nil handler keeps the
// default (empty search, 404 change, 204 invalidate).
type fakeHandlers struct {
	search, change, invalidate http.HandlerFunc
}

// fakeDaemon serves h on a unix socket under a fresh short temp dir (socket
// paths are capped near 108 bytes) and returns a client dialing only it.
func fakeDaemon(t *testing.T, h fakeHandlers) (*client.Client, *daemonLog) {
	t.Helper()
	d, err := os.MkdirTemp("", "fgd")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(d, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	log := &daemonLog{}
	mux := http.NewServeMux()
	route := func(pattern string, h, def http.HandlerFunc) {
		if h == nil {
			h = def
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			log.mu.Lock()
			log.reqs = append(log.reqs, daemonReq{Path: r.URL.Path, Query: r.URL.Query(), Body: string(body)})
			log.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(body))
			h(w, r)
		})
	}
	route("GET /v1/search", h.search, func(w http.ResponseWriter, _ *http.Request) { serveChanges(w) })
	route("GET /v1/change", h.change, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	})
	route("POST /v1/invalidate", h.invalidate, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewUnstartedServer(mux)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		_ = os.RemoveAll(d)
	})
	return client.New(sock), log
}

func serveChanges(w http.ResponseWriter, changes ...forge.Change) {
	if changes == nil {
		changes = []forge.Change{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string][]forge.Change{"changes": changes})
}

// deadClient points at a socket nobody listens on: every call fails with
// client.ErrUnavailable.
func deadClient(t *testing.T) *client.Client {
	return client.New(filepath.Join(t.TempDir(), "absent.sock"))
}

// --- fake GitHub ------------------------------------------------------------

type ghReq struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// kind classifies a request: "mutation", "list" (typed search), or the batch
// label ("stacks", "checks", "states").
func (r ghReq) kind() string {
	switch {
	case strings.HasPrefix(r.Query, "mutation"):
		return "mutation"
	case !strings.Contains(r.Query, "r0:repository("):
		return "list"
	case strings.Contains(r.Query, stacksFields):
		return "stacks"
	case strings.Contains(r.Query, "statusCheckRollup"):
		return "checks"
	default:
		return "states"
	}
}

var (
	repoBlockRe = regexp.MustCompile(`r(\d+):repository\(owner:\$o\d+,name:\$n\d+\)\{`)
	aliasRe     = regexp.MustCompile(`(\w+):(?:pullRequest|issueOrPullRequest)\(number:(\d+)\)`)
)

type batchAlias struct {
	block, alias string
	ref          PRRef
}

// aliases parses an aliased batch query back into its repo blocks and refs.
func (r ghReq) aliases() []batchAlias {
	locs := repoBlockRe.FindAllStringSubmatchIndex(r.Query, -1)
	out := []batchAlias{}
	for i, loc := range locs {
		end := len(r.Query)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		block := r.Query[loc[2]:loc[3]]
		repo := fmt.Sprint(r.Variables["o"+block]) + "/" + fmt.Sprint(r.Variables["n"+block])
		for _, m := range aliasRe.FindAllStringSubmatch(r.Query[loc[1]:end], -1) {
			n, _ := strconv.Atoi(m[2])
			out = append(out, batchAlias{block: "r" + block, alias: m[1], ref: PRRef{repo, n}})
		}
	}
	return out
}

// aliasedBody answers a batch query with node(ref) under every alias.
func aliasedBody(r ghReq, node func(PRRef) string) string {
	var blocks []string
	fields := map[string][]string{}
	for _, a := range r.aliases() {
		if _, ok := fields[a.block]; !ok {
			blocks = append(blocks, a.block)
		}
		fields[a.block] = append(fields[a.block], fmt.Sprintf("%q:%s", a.alias, node(a.ref)))
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, fmt.Sprintf("%q:{%s}", b, strings.Join(fields[b], ",")))
	}
	return `{"data":{` + strings.Join(parts, ",") + `}}`
}

type ghLog struct {
	mu   sync.Mutex
	reqs []ghReq
}

func (l *ghLog) count(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.reqs {
		if r.kind() == kind {
			n++
		}
	}
	return n
}

// refs is every ref the requests of kind asked for, sorted.
func (l *ghLog) refs(kind string) []PRRef {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []PRRef{}
	for _, r := range l.reqs {
		if r.kind() != kind {
			continue
		}
		for _, a := range r.aliases() {
			out = append(out, a.ref)
		}
	}
	slices.SortFunc(out, func(a, b PRRef) int {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
	return out
}

func (l *ghLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = nil
}

// fakeGitHub returns a GraphSource for repo a/x whose raw and typed GraphQL
// traffic both land on handler, logged by kind.
func fakeGitHub(t *testing.T, handler func(ghReq) (int, string)) (GraphSource, *ghLog) {
	t.Helper()
	log := &ghLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req ghReq
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		log.mu.Lock()
		log.reqs = append(log.reqs, req)
		status, body := handler(req)
		log.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rate := newRateStore()
	hc := &http.Client{Transport: &rateTransport{next: redirectTransport{u}, store: rate}}
	return GraphSource{repo: "a/x", http: hc, client: graphClient{githubv4.NewClient(hc)}, rate: rate}, log
}

// fixturePR is one PR both fakes can serve: as a forge.Change from the daemon
// and as a qlPR node / stack facts from GitHub.
type fixturePR struct {
	id      string
	repo    string
	number  int
	updated time.Time
	stack   *PRStack
	pos     int
}

func (f fixturePR) ref() PRRef { return PRRef{f.repo, f.number} }

func (f fixturePR) change() forge.Change {
	repo, _ := forge.ParseRepo(f.repo)
	return forge.Change{
		ID: f.id, Repo: repo, Number: f.number, Title: fmt.Sprintf("t%d", f.number),
		URL:   fmt.Sprintf("https://github.com/%s/pull/%d", f.repo, f.number),
		State: forge.StateOpen, Mergeable: forge.MergeableClean, ReviewDecision: forge.ReviewNone,
		UpdatedAt: f.updated,
	}
}

func (f fixturePR) stackJSON() (stack, entry string) {
	if f.stack == nil {
		return "null", "null"
	}
	return fmt.Sprintf(`{"number":%d,"size":%d,"baseRefName":%q}`, f.stack.Number, f.stack.Size, f.stack.BaseRefName),
		fmt.Sprintf(`{"position":%d}`, f.pos)
}

func (f fixturePR) node() string {
	stack, entry := f.stackJSON()
	return fmt.Sprintf(`{"id":%q,"number":%d,"title":"t%d","url":"https://github.com/%s/pull/%d","state":"OPEN",`+
		`"mergeable":"MERGEABLE","repository":{"nameWithOwner":%q},"updatedAt":%q,"stack":%s,"stackEntry":%s}`,
		f.id, f.number, f.number, f.repo, f.number, f.repo, f.updated.Format(time.RFC3339), stack, entry)
}

// want is the row ForgedSource must serve for f: the mapped change with its
// stack filled.
func (f fixturePR) want() PR {
	p := mapForgedPR(f.change())
	p.Stack, p.StackPosition = f.stack, f.pos
	return p
}

func changesOf(prs []fixturePR) []forge.Change {
	out := make([]forge.Change, 0, len(prs))
	for _, f := range prs {
		out = append(out, f.change())
	}
	return out
}

// ghServes answers list searches with prs (every search alias alike), stack
// lookups from the fixtures, checks with an empty rollup and states as OPEN.
func ghServes(prs ...fixturePR) func(ghReq) (int, string) {
	byRef := map[PRRef]fixturePR{}
	nodes := make([]string, 0, len(prs))
	for _, f := range prs {
		byRef[f.ref()] = f
		nodes = append(nodes, f.node())
	}
	list := `{"nodes":[` + strings.Join(nodes, ",") + `]}`
	return func(r ghReq) (int, string) {
		switch r.kind() {
		case "list":
			if strings.Contains(r.Query, "authored:") {
				return http.StatusOK, `{"data":{"authored":` + list + `,"owned":` + list + `}}`
			}
			return http.StatusOK, `{"data":{"search":` + list + `}}`
		case "stacks":
			return http.StatusOK, aliasedBody(r, func(ref PRRef) string {
				stack, entry := byRef[ref].stackJSON()
				return fmt.Sprintf(`{"stack":%s,"stackEntry":%s}`, stack, entry)
			})
		case "checks":
			return http.StatusOK, aliasedBody(r, func(PRRef) string { return `{"commits":{"nodes":[]}}` })
		case "states":
			return http.StatusOK, aliasedBody(r, func(PRRef) string { return `{"__typename":"PullRequest","state":"OPEN"}` })
		}
		return http.StatusInternalServerError, "unexpected request"
	}
}

// failing wraps base so requests of kind get a 502.
func failing(kind string, base func(ghReq) (int, string)) func(ghReq) (int, string) {
	return func(r ghReq) (int, string) {
		if r.kind() == kind {
			return http.StatusBadGateway, "bad gateway"
		}
		return base(r)
	}
}

// searchServes answers every /v1/search with the current *prs, read under mu
// so a test can change what the daemon serves between reads.
func searchServes(mu *sync.Mutex, prs *[]fixturePR) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		changes := changesOf(*prs)
		mu.Unlock()
		serveChanges(w, changes...)
	}
}

var (
	fxT0    = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	fxStack = &PRStack{Number: 3, Size: 2, BaseRefName: "main"}
	pr7     = fixturePR{id: "PR_7", repo: "a/x", number: 7, updated: fxT0, stack: fxStack, pos: 1}
	pr8     = fixturePR{id: "PR_8", repo: "a/x", number: 8, updated: fxT0.Add(time.Hour), stack: fxStack, pos: 2}
	pr9     = fixturePR{id: "PR_9", repo: "a/x", number: 9, updated: fxT0.Add(2 * time.Hour)}
	pr10    = fixturePR{id: "PR_10", repo: "a/x", number: 10, updated: fxT0.Add(3 * time.Hour)}
)

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// --- list reads -------------------------------------------------------------

func TestForgedNoDaemonFallsBackForLists(t *testing.T) {
	g, _ := fakeGitHub(t, ghServes(pr7, pr8))
	src := NewForgedSource(g, deadClient(t))

	want, wantRaw, err := g.FetchPRs("is:open", 20)
	if err != nil {
		t.Fatal(err)
	}
	got, raw, err := src.FetchPRs("is:open", 20)
	if err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}
	if !reflect.DeepEqual(got, want) || !bytes.Equal(raw, wantRaw) {
		t.Errorf("FetchPRs = %+v, want GraphSource's %+v", got, want)
	}

	wantX, wantXRaw, err := g.FetchCrossRepoPRs("is:open", 100)
	if err != nil {
		t.Fatal(err)
	}
	gotX, rawX, err := src.FetchCrossRepoPRs("is:open", 100)
	if err != nil {
		t.Fatalf("FetchCrossRepoPRs: %v", err)
	}
	if !reflect.DeepEqual(gotX, wantX) || !bytes.Equal(rawX, wantXRaw) {
		t.Errorf("FetchCrossRepoPRs = %+v, want GraphSource's %+v", gotX, wantX)
	}
}

func TestForgedDaemonHTTPErrorFallsBackForLists(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadRequest} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			g, _ := fakeGitHub(t, ghServes(pr7, pr8))
			fc, dl := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"error":"boom"}`, status)
			}})
			src := NewForgedSource(g, fc)

			want, wantRaw, err := g.FetchPRs("is:open", 20)
			if err != nil {
				t.Fatal(err)
			}
			got, raw, err := src.FetchPRs("is:open", 20)
			if err != nil {
				t.Fatalf("FetchPRs: %v", err)
			}
			if n := len(dl.calls("/v1/search")); n != 1 {
				t.Errorf("search calls = %d, want 1", n)
			}
			if !reflect.DeepEqual(got, want) || !bytes.Equal(raw, wantRaw) {
				t.Errorf("FetchPRs = %+v, want GraphSource's %+v", got, want)
			}
		})
	}
}

func TestForgedFetchPRsReadsDaemon(t *testing.T) {
	g, ghl := fakeGitHub(t, ghServes(pr7, pr8, pr9))
	fc, dl := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
		serveChanges(w, pr7.change(), pr8.change(), pr9.change())
	}})
	src := NewForgedSource(g, fc)

	got, raw, err := src.FetchPRs("is:open review-requested:@me", 20)
	if err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}
	calls := dl.calls("/v1/search")
	if len(calls) != 1 {
		t.Fatalf("search calls = %d, want 1", len(calls))
	}
	q := calls[0].Query
	if q.Get("forge") != "github" || q.Get("q") != "repo:a/x is:pr is:open review-requested:@me" || q.Get("limit") != "20" {
		t.Errorf("search query = %v", q)
	}
	if q.Has("max_age") {
		t.Errorf("background read must use the daemon default max_age, got %q", q.Get("max_age"))
	}
	want := []PR{pr7.want(), pr8.want(), pr9.want()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v, want %+v", got, want)
	}
	if !bytes.Equal(raw, mustMarshal(t, got)) {
		t.Error("raw must be json.Marshal(prs)")
	}
	if n := ghl.count("list"); n != 0 {
		t.Errorf("GitHub list requests = %d, want 0", n)
	}
}

func TestForgedFetchPRsOverSearchCapFallsBack(t *testing.T) {
	g, ghl := fakeGitHub(t, ghServes(pr7))
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := NewForgedSource(g, fc)

	got, _, err := src.FetchPRs("is:open", forgedSearchMax+1)
	if err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}
	if n := len(dl.calls("/v1/search")); n != 0 {
		t.Errorf("search calls = %d, want 0", n)
	}
	if n := ghl.count("list"); n != 1 {
		t.Errorf("GitHub list requests = %d, want 1", n)
	}
	if len(got) != 1 || got[0].ID != "PR_7" || got[0].Stack == nil {
		t.Errorf("rows = %+v, want GraphSource's PR_7", got)
	}
}

func TestForgedFetchCrossRepoPRs(t *testing.T) {
	own1 := fixturePR{id: "PR_o1", repo: "me/own", number: 1, updated: fxT0.Add(2 * time.Hour)}
	up2 := fixturePR{id: "PR_u2", repo: "up/stream", number: 2, updated: fxT0.Add(time.Hour)}
	own3 := fixturePR{id: "PR_o3", repo: "me/own", number: 3, updated: fxT0.Add(5 * time.Hour)}
	own4 := fixturePR{id: "PR_o4", repo: "me/own", number: 4, updated: fxT0.Add(3 * time.Hour)}
	search := func(failOwned bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			switch {
			case strings.HasSuffix(q, " author:@me"):
				serveChanges(w, own1.change(), up2.change())
			case failOwned:
				http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			default:
				serveChanges(w, own3.change(), own1.change(), own4.change())
			}
		}
	}

	t.Run("two searches merged like GraphSource", func(t *testing.T) {
		g, ghl := fakeGitHub(t, ghServes(own1, up2, own3, own4))
		fc, dl := fakeDaemon(t, fakeHandlers{search: search(false)})
		got, raw, err := NewForgedSource(g, fc).FetchCrossRepoPRs("is:open", 3)
		if err != nil {
			t.Fatalf("FetchCrossRepoPRs: %v", err)
		}
		var qs []string
		for _, c := range dl.calls("/v1/search") {
			qs = append(qs, c.Query.Get("q"))
			if c.Query.Get("limit") != "3" {
				t.Errorf("limit = %q, want 3", c.Query.Get("limit"))
			}
		}
		slices.Sort(qs)
		if want := []string{"is:pr -repo:a/x is:open author:@me", "is:pr -repo:a/x is:open user:@me"}; !slices.Equal(qs, want) {
			t.Errorf("search queries = %q, want %q", qs, want)
		}
		want := mergeCrossRepo(3, []PR{own1.want(), up2.want()}, []PR{own3.want(), own1.want(), own4.want()})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("rows = %+v, want %+v", got, want)
		}
		if !bytes.Equal(raw, mustMarshal(t, got)) {
			t.Error("raw must be json.Marshal(prs)")
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0", n)
		}
	})

	t.Run("one failed search falls back whole", func(t *testing.T) {
		g, ghl := fakeGitHub(t, ghServes(own1, up2))
		fc, _ := fakeDaemon(t, fakeHandlers{search: search(true)})
		want, wantRaw, err := g.FetchCrossRepoPRs("is:open", 3)
		if err != nil {
			t.Fatal(err)
		}
		ghl.reset()
		got, raw, err := NewForgedSource(g, fc).FetchCrossRepoPRs("is:open", 3)
		if err != nil {
			t.Fatalf("FetchCrossRepoPRs: %v", err)
		}
		if !reflect.DeepEqual(got, want) || !bytes.Equal(raw, wantRaw) {
			t.Errorf("rows = %+v, want GraphSource's %+v", got, want)
		}
		if n := ghl.count("list"); n != 1 {
			t.Errorf("GitHub list requests = %d, want 1", n)
		}
	})
}

func TestForgedFetchPRsNoRepo(t *testing.T) {
	g, _ := fakeGitHub(t, ghServes())
	g.repo = ""
	fc, dl := fakeDaemon(t, fakeHandlers{})
	if _, _, err := NewForgedSource(g, fc).FetchPRs("is:open", 20); !errors.Is(err, ErrNoRepo) {
		t.Fatalf("err = %v, want ErrNoRepo", err)
	}
	if n := len(dl.calls("/v1/search")); n != 0 {
		t.Errorf("search calls = %d, want 0", n)
	}
}

func TestForgedStackMemo(t *testing.T) {
	var mu sync.Mutex
	served := []fixturePR{pr7, pr8}
	g, ghl := fakeGitHub(t, ghServes(pr7, pr8))
	fc, _ := fakeDaemon(t, fakeHandlers{search: searchServes(&mu, &served)})
	src := NewForgedSource(g, fc)
	clock := fxT0.Add(24 * time.Hour)
	src.idx.now = func() time.Time { return clock }

	read := func(t *testing.T, s ForgedSource, wantRefs ...PRRef) []PR {
		t.Helper()
		ghl.reset()
		got, _, err := s.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatalf("FetchPRs: %v", err)
		}
		wantReqs := 0
		if len(wantRefs) > 0 {
			wantReqs = 1
		}
		if n := ghl.count("stacks"); n != wantReqs {
			t.Errorf("stack requests = %d, want %d", n, wantReqs)
		}
		if refs := ghl.refs("stacks"); !slices.Equal(refs, wantRefs) {
			t.Errorf("stack lookup refs = %v, want %v", refs, wantRefs)
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0", n)
		}
		return got
	}

	t.Run("cold read looks up every PR", func(t *testing.T) {
		got := read(t, src, pr7.ref(), pr8.ref())
		if !reflect.DeepEqual(got, []PR{pr7.want(), pr8.want()}) {
			t.Errorf("rows = %+v", got)
		}
	})
	t.Run("memoized and current makes zero requests", func(t *testing.T) {
		got := read(t, src)
		if !reflect.DeepEqual(got, []PR{pr7.want(), pr8.want()}) {
			t.Errorf("rows must carry memoized stacks: %+v", got)
		}
	})
	t.Run("moved UpdatedAt looks up only that PR", func(t *testing.T) {
		moved := pr8
		moved.updated = pr8.updated.Add(time.Minute)
		mu.Lock()
		served = []fixturePR{pr7, moved}
		mu.Unlock()
		read(t, src, pr8.ref())
		read(t, src)
	})
	t.Run("TTL expiry looks up again", func(t *testing.T) {
		clock = clock.Add(forgedStackTTL + time.Second)
		read(t, src, pr7.ref(), pr8.ref())
	})
	t.Run("fresh read looks up regardless of memo", func(t *testing.T) {
		read(t, src.fresh(), pr7.ref(), pr8.ref())
	})
}

func TestForgedStackLookupFailure(t *testing.T) {
	var mu sync.Mutex
	served := []fixturePR{pr7, pr8}
	g, ghl := fakeGitHub(t, failing("stacks", ghServes(pr7, pr8, pr9)))
	fc, _ := fakeDaemon(t, fakeHandlers{search: searchServes(&mu, &served)})
	src := NewForgedSource(g, fc)
	clock := fxT0.Add(24 * time.Hour)
	src.idx.now = func() time.Time { return clock }
	src.seedStacks([]PR{pr7.want(), pr8.want()})
	clock = clock.Add(forgedStackTTL + time.Second)

	t.Run("all memoized serves memo stacks", func(t *testing.T) {
		got, _, err := src.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatalf("FetchPRs: %v", err)
		}
		if n := ghl.count("stacks"); n != 1 {
			t.Errorf("stack requests = %d, want 1", n)
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0 (no fallback)", n)
		}
		if !reflect.DeepEqual(got, []PR{pr7.want(), pr8.want()}) {
			t.Errorf("rows = %+v", got)
		}
	})

	t.Run("an unmemoized row falls back whole", func(t *testing.T) {
		mu.Lock()
		served = []fixturePR{pr7, pr8, pr9}
		mu.Unlock()
		want, wantRaw, err := g.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatal(err)
		}
		ghl.reset()
		got, raw, err := src.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatalf("FetchPRs: %v", err)
		}
		if n := ghl.count("list"); n != 1 {
			t.Errorf("GitHub list requests = %d, want 1", n)
		}
		if !reflect.DeepEqual(got, want) || !bytes.Equal(raw, wantRaw) {
			t.Errorf("rows = %+v, want GraphSource's %+v", got, want)
		}
	})

	t.Run("fallback error is returned", func(t *testing.T) {
		g, _ := fakeGitHub(t, failing("list", failing("stacks", ghServes())))
		fc, _ := fakeDaemon(t, fakeHandlers{search: searchServes(&mu, &served)})
		if _, _, err := NewForgedSource(g, fc).FetchPRs("is:open", 20); err == nil {
			t.Fatal("want GraphSource's error")
		}
	})

	t.Run("facts from repos that answered are kept", func(t *testing.T) {
		other := fixturePR{id: "PR_b1", repo: "b/y", number: 1, updated: fxT0}
		g, ghl := fakeGitHub(t, func(r ghReq) (int, string) {
			if r.kind() != "stacks" {
				return http.StatusInternalServerError, "unexpected request"
			}
			var blocks []string
			for _, a := range r.aliases() {
				if a.ref.Repo == other.repo {
					blocks = append(blocks, fmt.Sprintf("%q:null", a.block))
					continue
				}
				stack, entry := pr7.stackJSON()
				blocks = append(blocks, fmt.Sprintf(`%q:{%q:{"stack":%s,"stackEntry":%s}}`, a.block, a.alias, stack, entry))
			}
			// groupRefs sorts repos, so b/y is block r1.
			return http.StatusOK, `{"data":{` + strings.Join(blocks, ",") + `},"errors":[{"message":"no access","path":["r1"]}]}`
		})
		fc, _ := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
			serveChanges(w, pr7.change(), other.change())
		}})
		src := NewForgedSource(g, fc)
		clock := fxT0.Add(24 * time.Hour)
		src.idx.now = func() time.Time { return clock }
		src.seedStacks([]PR{other.want()})
		clock = clock.Add(forgedStackTTL + time.Second)

		got, _, err := src.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatalf("FetchPRs: %v", err)
		}
		if refs := ghl.refs("stacks"); !slices.Equal(refs, []PRRef{pr7.ref(), other.ref()}) {
			t.Errorf("stack lookup refs = %v, want both", refs)
		}
		if !reflect.DeepEqual(got, []PR{pr7.want(), other.want()}) {
			t.Errorf("rows = %+v: a/x#7 from the partial lookup, b/y#1 from the memo", got)
		}
	})
}

// overlapRig serves a fresh read's daemon searches only once a stack lookup has
// reached GitHub, so a read that looks stacks up after its search times out
// instead of passing. The latch is armed after the warm reads: a warm read on
// an empty memo makes stack requests of its own.
type overlapRig struct {
	t   *testing.T
	src ForgedSource
	ghl *ghLog

	mu        sync.Mutex
	main      []fixturePR // answers the read under test
	other     []fixturePR // answers the unrelated is:draft query
	gh        func(ghReq) (int, string)
	armed     bool
	stackReqs int // stack requests since arm
	failFirst bool
	onSearch  func() // runs once a fresh search is released
	seen      chan struct{}
	once      sync.Once
}

func newOverlapRig(t *testing.T, main ...fixturePR) *overlapRig {
	r := &overlapRig{t: t, main: main, seen: make(chan struct{})}
	r.gh = ghServes(pr7, pr8, pr9, pr10)
	var g GraphSource
	g, r.ghl = fakeGitHub(t, func(req ghReq) (int, string) {
		if req.kind() != "stacks" {
			r.mu.Lock()
			h := r.gh
			r.mu.Unlock()
			return h(req)
		}
		r.mu.Lock()
		h, armed := r.gh, r.armed
		if armed {
			r.stackReqs++
		}
		fail := r.failFirst && r.stackReqs == 1
		r.mu.Unlock()
		// Answered from the facts before the latch opens, so a PR changing
		// during the released search is not in this answer.
		status, body := h(req)
		if fail {
			status, body = http.StatusBadGateway, "bad gateway"
		}
		if armed {
			r.once.Do(func() { close(r.seen) })
		}
		return status, body
	})
	fc, _ := fakeDaemon(t, fakeHandlers{search: r.search})
	r.src = NewForgedSource(g, fc)
	return r
}

func (r *overlapRig) search(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	if q.Get("max_age") == "0s" {
		select {
		case <-r.seen:
		case <-req.Context().Done():
			return
		case <-time.After(2 * time.Second):
			r.t.Errorf("fresh search %q was not released: no stack request reached GitHub while it ran", q.Get("q"))
		}
		r.mu.Lock()
		hook := r.onSearch
		r.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	r.mu.Lock()
	list := r.main
	if strings.Contains(q.Get("q"), "is:draft") {
		list = r.other
	}
	changes := changesOf(list)
	r.mu.Unlock()
	serveChanges(w, changes...)
}

// switchTo changes what GitHub serves from here on.
func (r *overlapRig) switchTo(prs ...fixturePR) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gh = ghServes(prs...)
}

func (r *overlapRig) arm() {
	r.ghl.reset()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = true
}

// stackRequests is the refs of every stack request so far, one slice each.
func stackRequests(l *ghLog) [][]PRRef {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := [][]PRRef{}
	for _, r := range l.reqs {
		if r.kind() != "stacks" {
			continue
		}
		refs := []PRRef{}
		for _, a := range r.aliases() {
			refs = append(refs, a.ref)
		}
		slices.SortFunc(refs, func(a, b PRRef) int { return a.Number - b.Number })
		out = append(out, refs)
	}
	return out
}

func TestForgedFreshStackLookupOverlapsSearch(t *testing.T) {
	pr7b := pr7
	pr7b.stack = &PRStack{Number: 3, Size: 3, BaseRefName: "main"}
	pr8b := pr8
	pr8b.updated = pr8.updated.Add(time.Minute)
	pr8b.stack = &PRStack{Number: 3, Size: 4, BaseRefName: "main"}

	reads := []struct {
		name string
		read func(ForgedSource) ([]PR, error)
		want func(...fixturePR) []PR
	}{
		{
			"FetchPRs",
			func(s ForgedSource) ([]PR, error) {
				prs, _, err := s.FetchPRs("is:open", 20)
				return prs, err
			},
			func(fs ...fixturePR) []PR {
				out := []PR{}
				for _, f := range fs {
					out = append(out, f.want())
				}
				return out
			},
		},
		{
			"FetchCrossRepoPRs",
			func(s ForgedSource) ([]PR, error) {
				prs, _, err := s.FetchCrossRepoPRs("is:open", 20)
				return prs, err
			},
			func(fs ...fixturePR) []PR {
				rows := []PR{}
				for _, f := range fs {
					rows = append(rows, f.want())
				}
				return mergeCrossRepo(20, rows, rows)
			},
		},
	}

	for _, rd := range reads {
		// fresh runs the fresh read against a rig warmed with pr7 and pr8 and
		// then switched to pr7b's facts.
		fresh := func(t *testing.T, r *overlapRig) []PR {
			t.Helper()
			got, err := rd.read(r.src.fresh())
			if err != nil {
				t.Fatalf("fresh read: %v", err)
			}
			if n := r.ghl.count("list"); n != 0 {
				t.Errorf("GitHub list requests = %d, want 0", n)
			}
			return got
		}
		warm := func(t *testing.T, r *overlapRig) {
			t.Helper()
			if _, err := rd.read(r.src); err != nil {
				t.Fatalf("warm read: %v", err)
			}
		}
		checkRows := func(t *testing.T, got []PR, want ...fixturePR) {
			t.Helper()
			if w := rd.want(want...); !reflect.DeepEqual(got, w) {
				t.Errorf("rows = %+v, want %+v", got, w)
			}
		}
		checkRequests := func(t *testing.T, r *overlapRig, want ...[]PRRef) {
			t.Helper()
			if got := stackRequests(r.ghl); !reflect.DeepEqual(got, want) {
				t.Errorf("stack requests = %v, want %v", got, want)
			}
		}
		both := []PRRef{pr7.ref(), pr8.ref()}

		t.Run(rd.name+" starts the lookup alongside the search", func(t *testing.T) {
			r := newOverlapRig(t, pr7, pr8)
			warm(t, r)
			r.switchTo(pr7b, pr8, pr9, pr10)
			r.arm()
			got := fresh(t, r)
			checkRows(t, got, pr7b, pr8)
			checkRequests(t, r, both)
		})

		t.Run(rd.name+" looks up only a row the search adds after the prefetch", func(t *testing.T) {
			r := newOverlapRig(t, pr7, pr8)
			warm(t, r)
			r.switchTo(pr7b, pr8, pr9, pr10)
			r.mu.Lock()
			r.main = []fixturePR{pr7, pr8, pr9}
			r.mu.Unlock()
			r.arm()
			got := fresh(t, r)
			checkRows(t, got, pr7b, pr8, pr9)
			checkRequests(t, r, both, []PRRef{pr9.ref()})
		})

		t.Run(rd.name+" prefetches only the refs its own query served", func(t *testing.T) {
			r := newOverlapRig(t, pr7, pr8)
			r.mu.Lock()
			r.other = []fixturePR{pr10}
			r.mu.Unlock()
			warm(t, r)
			if _, _, err := r.src.FetchPRs("is:draft", 20); err != nil {
				t.Fatalf("warm unrelated read: %v", err)
			}
			r.switchTo(pr7b, pr8, pr9, pr10)
			r.arm()
			got := fresh(t, r)
			checkRows(t, got, pr7b, pr8)
			checkRequests(t, r, both)
		})

		t.Run(rd.name+" looks the refs up again when the prefetch fails", func(t *testing.T) {
			r := newOverlapRig(t, pr7, pr8)
			warm(t, r)
			r.switchTo(pr7b, pr8, pr9, pr10)
			r.mu.Lock()
			r.failFirst = true
			r.mu.Unlock()
			r.arm()
			got := fresh(t, r)
			checkRows(t, got, pr7b, pr8)
			checkRequests(t, r, both, both)
		})

		t.Run(rd.name+" looks up a row that changed during the search after it", func(t *testing.T) {
			r := newOverlapRig(t, pr7, pr8)
			warm(t, r)
			r.switchTo(pr7b, pr8, pr9, pr10)
			r.mu.Lock()
			r.main = []fixturePR{pr7, pr8b}
			r.onSearch = func() { r.switchTo(pr7b, pr8b, pr9, pr10) }
			r.mu.Unlock()
			r.arm()
			got := fresh(t, r)
			checkRows(t, got, pr7b, pr8b)
			checkRequests(t, r, both, []PRRef{pr8.ref()})
		})
	}
}

func TestForgedFallbackSeedsStackMemo(t *testing.T) {
	var mu sync.Mutex
	served := []fixturePR{pr7, pr8}
	g, ghl := fakeGitHub(t, ghServes(pr7, pr8))
	src := NewForgedSource(g, deadClient(t))
	if _, _, err := src.FetchPRs("is:open", 20); err != nil {
		t.Fatalf("fallback FetchPRs: %v", err)
	}

	fc, _ := fakeDaemon(t, fakeHandlers{search: searchServes(&mu, &served)})
	live := src
	live.fc = fc
	ghl.reset()
	got, _, err := live.FetchPRs("is:open", 20)
	if err != nil {
		t.Fatalf("forged FetchPRs: %v", err)
	}
	if n := ghl.count("stacks"); n != 0 {
		t.Errorf("stack requests = %d, want 0 (memo seeded by the fallback)", n)
	}
	if !reflect.DeepEqual(got, []PR{pr7.want(), pr8.want()}) {
		t.Errorf("rows = %+v", got)
	}
}

func TestForgedIndexRecordsServedRows(t *testing.T) {
	assertIndexed := func(t *testing.T, src ForgedSource, prs []PR) {
		t.Helper()
		src.idx.mu.Lock()
		defer src.idx.mu.Unlock()
		for _, p := range prs {
			if src.idx.byID[p.ID] != p.Ref() || !src.idx.known[p.Ref()] {
				t.Errorf("%s → %v not indexed", p.ID, p.Ref())
			}
		}
	}
	t.Run("forged", func(t *testing.T) {
		g, _ := fakeGitHub(t, ghServes(pr7, pr8))
		fc, _ := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
			serveChanges(w, pr7.change(), pr8.change())
		}})
		src := NewForgedSource(g, fc)
		got, _, err := src.FetchPRs("is:open", 20)
		if err != nil || len(got) != 2 {
			t.Fatalf("FetchPRs = %d rows, %v", len(got), err)
		}
		assertIndexed(t, src, got)
	})
	t.Run("GraphSource", func(t *testing.T) {
		g, _ := fakeGitHub(t, ghServes(pr7, pr8))
		src := NewForgedSource(g, deadClient(t))
		got, _, err := src.FetchCrossRepoPRs("is:open", 20)
		if err != nil || len(got) != 2 {
			t.Fatalf("FetchCrossRepoPRs = %d rows, %v", len(got), err)
		}
		assertIndexed(t, src, got)
	})
}

// --- checks and states ------------------------------------------------------

func TestForgedNoDaemonFallsBackForChecksAndStates(t *testing.T) {
	g, ghl := fakeGitHub(t, ghServes(pr7, pr8))
	src := NewForgedSource(g, deadClient(t))
	refs := []PRRef{pr7.ref(), pr8.ref()}

	want, err := g.FetchChecks(refs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := src.FetchChecks(refs)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("FetchChecks = %v, %v; want GraphSource's %v", got, err, want)
	}

	src.record([]PR{pr7.want(), pr8.want()})
	wantStates, err := g.FetchStates(refs)
	if err != nil {
		t.Fatal(err)
	}
	ghl.reset()
	gotStates, err := src.FetchStates(refs)
	if err != nil || !reflect.DeepEqual(gotStates, wantStates) {
		t.Errorf("FetchStates = %v, %v; want GraphSource's %v", gotStates, err, wantStates)
	}
	if refs := ghl.refs("states"); !slices.Equal(refs, []PRRef{pr7.ref(), pr8.ref()}) {
		t.Errorf("GitHub state refs = %v, want both (known refs failed over)", refs)
	}
}

// changeServes answers /v1/change from byNumber (404 when absent).
func changeServes(byNumber map[int]forge.Change) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("number"))
		c, ok := byNumber[n]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		serveChanges(w, c)
	}
}

func TestForgedFetchChecksReadsDaemon(t *testing.T) {
	c7, c8 := pr7.change(), pr8.change()
	c7.Checks.Runs = []forge.CheckRun{{Kind: "check", Name: "build", Workflow: "ci", Status: "completed", Conclusion: "success", StartedAt: fxT0, CompletedAt: fxT0.Add(time.Minute)}}
	c8.Checks = forge.Checks{Truncated: true, Runs: []forge.CheckRun{{Kind: "status", Name: "ext", Status: "pending"}}}
	g, ghl := fakeGitHub(t, ghServes())
	fc, dl := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: c7, 8: c8})})

	got, err := NewForgedSource(g, fc).FetchChecks([]PRRef{pr7.ref(), pr8.ref()})
	if err != nil {
		t.Fatalf("FetchChecks: %v", err)
	}
	want := map[PRRef][]Check{pr7.ref(): mapForgedChecks(c7.Checks.Runs), pr8.ref(): mapForgedChecks(c8.Checks.Runs)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("checks = %+v, want %+v", got, want)
	}
	calls := dl.calls("/v1/change")
	if len(calls) != 2 {
		t.Fatalf("change calls = %d, want 2", len(calls))
	}
	var numbers []string
	for _, c := range calls {
		q := c.Query
		numbers = append(numbers, q.Get("number"))
		if q.Get("repo") != "github.com/a/x" || q.Get("focus") != "1" || q.Has("max_age") {
			t.Errorf("change query = %v, want repo github.com/a/x, focus=1, no max_age", q)
		}
	}
	slices.Sort(numbers)
	if !slices.Equal(numbers, []string{"7", "8"}) {
		t.Errorf("change numbers = %v", numbers)
	}
	if n := ghl.count("checks"); n != 0 {
		t.Errorf("GitHub check requests = %d, want 0 (truncated rollup used as-is)", n)
	}
}

func TestForgedFetchChecksPartialFallsBackPerRef(t *testing.T) {
	c7 := pr7.change()
	c7.Checks.Runs = []forge.CheckRun{{Kind: "check", Name: "build", Status: "in_progress"}}
	g, ghl := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, func(PRRef) string {
			return `{"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[` +
				`{"__typename":"StatusContext","context":"ci/gh","state":"SUCCESS","targetUrl":""}]}}}}]}}`
		})
	})
	fc, _ := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: c7})})

	got, err := NewForgedSource(g, fc).FetchChecks([]PRRef{pr7.ref(), pr9.ref()})
	if err != nil {
		t.Fatalf("FetchChecks: %v", err)
	}
	if !reflect.DeepEqual(got[pr7.ref()], mapForgedChecks(c7.Checks.Runs)) {
		t.Errorf("ref 7 = %+v, want the daemon's", got[pr7.ref()])
	}
	if c := got[pr9.ref()]; len(c) != 1 || c[0].Context != "ci/gh" {
		t.Errorf("ref 9 = %+v, want GitHub's", c)
	}
	if refs := ghl.refs("checks"); !slices.Equal(refs, []PRRef{pr9.ref()}) {
		t.Errorf("GitHub check refs = %v, want only #9", refs)
	}
}

func TestForgedFetchStatesReadsFreshFromDaemon(t *testing.T) {
	merged := fxT0.Add(3 * time.Hour)
	g, ghl := fakeGitHub(t, ghServes())
	fc, dl := fakeDaemon(t, fakeHandlers{change: func(w http.ResponseWriter, r *http.Request) {
		c := pr7.change()
		if r.URL.Query().Get("max_age") == "0s" {
			c.State, c.MergedAt, c.ClosedAt = forge.StateMerged, merged, merged
		}
		serveChanges(w, c)
	}})
	src := NewForgedSource(g, fc)
	src.record([]PR{pr7.want()})

	got, err := src.FetchStates([]PRRef{pr7.ref()})
	if err != nil {
		t.Fatalf("FetchStates: %v", err)
	}
	want := ItemState{State: "MERGED", MergedAt: merged, ClosedAt: merged}
	if !reflect.DeepEqual(got[pr7.ref()], want) {
		t.Errorf("state = %+v, want %+v", got[pr7.ref()], want)
	}
	for _, c := range dl.calls("/v1/change") {
		if c.Query.Get("max_age") != "0s" {
			t.Errorf("held lookup max_age = %q, want 0s", c.Query.Get("max_age"))
		}
	}
	if n := ghl.count("states"); n != 0 {
		t.Errorf("GitHub state requests = %d, want 0", n)
	}
}

func TestForgedFetchStatesUnknownRefsSkipDaemon(t *testing.T) {
	issue := PRRef{"a/x", 50}
	g, ghl := fakeGitHub(t, ghServes())
	fc, dl := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: pr7.change()})})
	src := NewForgedSource(g, fc)
	src.record([]PR{pr7.want()})

	got, err := src.FetchStates([]PRRef{pr7.ref(), issue})
	if err != nil {
		t.Fatalf("FetchStates: %v", err)
	}
	if got[pr7.ref()].State != "OPEN" || got[issue].State != "OPEN" || len(got) != 2 {
		t.Errorf("states = %+v", got)
	}
	for _, c := range dl.calls("/v1/change") {
		if c.Query.Get("number") != "7" {
			t.Errorf("daemon asked for unknown ref #%s", c.Query.Get("number"))
		}
	}
	if refs := ghl.refs("states"); !slices.Equal(refs, []PRRef{issue}) {
		t.Errorf("GitHub state refs = %v, want only the unknown ref", refs)
	}
}

// --- mutations --------------------------------------------------------------

func mutationOK(r ghReq) (int, string) {
	if r.kind() == "mutation" {
		return http.StatusOK, `{"data":{}}`
	}
	return ghServes(pr7)(r)
}

func mutationRejected(ghReq) (int, string) {
	return http.StatusOK, `{"errors":[{"message":"not allowed"}]}`
}

// listedSource returns a ForgedSource whose index has seen pr7 in a list read.
func listedSource(t *testing.T, gh func(ghReq) (int, string), fc *client.Client) ForgedSource {
	t.Helper()
	g, _ := fakeGitHub(t, gh)
	src := NewForgedSource(g, fc)
	src.record([]PR{pr7.want()})
	return src
}

func TestForgedMutationInvalidates(t *testing.T) {
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := listedSource(t, mutationOK, fc)
	if err := src.MergePR(pr7.id); err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	calls := dl.calls("/v1/invalidate")
	if len(calls) != 1 {
		t.Fatalf("invalidate calls = %d, want 1", len(calls))
	}
	var body struct{ Key forge.Key }
	if err := json.Unmarshal([]byte(calls[0].Body), &body); err != nil {
		t.Fatal(err)
	}
	repo, _ := forge.ParseRepo(pr7.repo)
	if want := forge.ChangeKey(repo, pr7.number); body.Key != want {
		t.Errorf("invalidated key = %+v, want %+v", body.Key, want)
	}
}

func TestForgedMutationIgnoresInvalidateFailure(t *testing.T) {
	t.Run("daemon 500", func(t *testing.T) {
		fc, dl := fakeDaemon(t, fakeHandlers{invalidate: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}})
		src := listedSource(t, mutationOK, fc)
		if err := src.MergePR(pr7.id); err != nil {
			t.Errorf("MergePR = %v, want nil", err)
		}
		if n := len(dl.calls("/v1/invalidate")); n != 1 {
			t.Errorf("invalidate calls = %d, want 1", n)
		}
	})
	t.Run("daemon absent", func(t *testing.T) {
		src := listedSource(t, mutationOK, deadClient(t))
		if err := src.MergePR(pr7.id); err != nil {
			t.Errorf("MergePR = %v, want nil", err)
		}
	})
}

func TestForgedMutationFailureDoesNotInvalidate(t *testing.T) {
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := listedSource(t, mutationRejected, fc)
	if err := src.MergePR(pr7.id); err == nil {
		t.Error("MergePR = nil, want the GitHub error")
	}
	if n := len(dl.calls("/v1/invalidate")); n != 0 {
		t.Errorf("invalidate calls = %d, want 0", n)
	}
}

func TestForgedMutationUnknownIDSkipsInvalidate(t *testing.T) {
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := listedSource(t, mutationOK, fc)
	if err := src.MergePR("PR_unlisted"); err != nil {
		t.Errorf("MergePR = %v, want nil", err)
	}
	if n := len(dl.calls("/v1/invalidate")); n != 0 {
		t.Errorf("invalidate calls = %d, want 0", n)
	}
}

func TestForgedMutationsDelegateAndInvalidate(t *testing.T) {
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := listedSource(t, mutationOK, fc)
	calls := map[string]func() error{
		"EnableAutoMerge":  func() error { return src.EnableAutoMerge(pr7.id) },
		"DisableAutoMerge": func() error { return src.DisableAutoMerge(pr7.id) },
		"MarkReady":        func() error { return src.MarkReady(pr7.id) },
		"ConvertToDraft":   func() error { return src.ConvertToDraft(pr7.id) },
		"UpdateBranch":     func() error { return src.UpdateBranch(pr7.id) },
		"AddComment":       func() error { return src.AddComment(pr7.id, "hi") },
		"ApprovePR":        func() error { return src.ApprovePR(pr7.id) },
		"RequestReviews":   func() error { return src.RequestReviews(pr7.id, []string{"bob"}) },
	}
	for name, call := range calls {
		before := len(dl.calls("/v1/invalidate"))
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := len(dl.calls("/v1/invalidate")) - before; got != 1 {
			t.Errorf("%s: invalidate calls = %d, want 1", name, got)
		}
	}
}

func TestForgedMergeStackInvalidatesLowerPositions(t *testing.T) {
	pr9s := fixturePR{id: "PR_9s", repo: "a/x", number: 9, updated: fxT0, stack: fxStack, pos: 3}
	pr10 := fixturePR{id: "PR_10", repo: "a/x", number: 10, updated: fxT0, stack: fxStack, pos: 4}
	other := fixturePR{id: "PR_o", repo: "a/x", number: 11, updated: fxT0, stack: &PRStack{Number: 4, Size: 1}, pos: 1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"pending","details":{"uuid":"u1"}}`))
	}))
	t.Cleanup(srv.Close)
	fc, dl := fakeDaemon(t, fakeHandlers{})
	src := NewForgedSource(testSource(srv, "a/x", "tok"), fc)
	var prs []PR
	for _, f := range []fixturePR{pr7, pr8, pr9s, pr10, other} {
		prs = append(prs, f.want())
	}
	src.record(prs)
	src.seedStacks(prs)

	if _, err := src.MergeStack(pr9s.ref(), false); err != nil {
		t.Fatalf("MergeStack: %v", err)
	}
	var got []int
	for _, c := range dl.calls("/v1/invalidate") {
		var body struct{ Key forge.Key }
		if err := json.Unmarshal([]byte(c.Body), &body); err != nil {
			t.Fatal(err)
		}
		got = append(got, body.Key.Number)
	}
	slices.Sort(got)
	if want := []int{7, 8, 9}; !slices.Equal(got, want) {
		t.Errorf("invalidated PR numbers = %v, want %v", got, want)
	}

	before := len(dl.calls("/v1/invalidate"))
	if _, err := src.StackMergeStatus(pr9s.ref(), "u1"); err != nil {
		t.Fatalf("StackMergeStatus: %v", err)
	}
	if n := len(dl.calls("/v1/invalidate")) - before; n != 0 {
		t.Errorf("StackMergeStatus invalidate calls = %d, want 0", n)
	}
}

func TestForgedFreshViews(t *testing.T) {
	g, _ := fakeGitHub(t, ghServes(pr7))
	fc, dl := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
		serveChanges(w, pr7.change())
	}})
	src := NewForgedSource(g, fc)

	if _, _, err := FreshPRSource(src).FetchPRs("is:open", 20); err != nil {
		t.Fatalf("FetchPRs: %v", err)
	}
	if _, _, err := FreshCrossRepoPRSource(src).FetchCrossRepoPRs("is:open", 20); err != nil {
		t.Fatalf("FetchCrossRepoPRs: %v", err)
	}
	searches := dl.calls("/v1/search")
	if len(searches) != 3 {
		t.Fatalf("search calls = %d, want 3", len(searches))
	}
	for _, c := range searches {
		if got := c.Query.Get("max_age"); got != "0s" {
			t.Errorf("max_age = %q, want 0s", got)
		}
	}

	if _, _, err := src.FetchPRs("is:open", 20); err != nil {
		t.Fatal(err)
	}
	last := dl.calls("/v1/search")[3]
	if last.Query.Has("max_age") {
		t.Errorf("plain source sent max_age=%q, want daemon default", last.Query.Get("max_age"))
	}

	if got := FreshPRSource(g); got != PRSource(g) {
		t.Errorf("GraphSource must pass through unchanged, got %T", got)
	}
}
