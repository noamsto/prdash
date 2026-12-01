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
// default (empty search, 404 change, 204 invalidate, 404 watch).
type fakeHandlers struct {
	search, change, invalidate, watch http.HandlerFunc
}

// fakeDaemon serves h on a unix socket under a fresh short temp dir (socket
// paths are capped near 108 bytes) and returns a client dialing only it.
func fakeDaemon(t *testing.T, h fakeHandlers) (*client.Client, *daemonLog) {
	t.Helper()
	fc, dl, _ := restartableDaemon(t, h)
	return fc, dl
}

// daemonCtl stops and restarts the fake daemon on its original socket path.
type daemonCtl struct {
	t    *testing.T
	sock string
	mux  *http.ServeMux
	srv  *httptest.Server
}

func (c *daemonCtl) start() {
	c.t.Helper()
	ln, err := net.Listen("unix", c.sock)
	if err != nil {
		c.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(c.mux)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	c.srv = srv
}

// stop ends open streams and closes the listener, as a killed daemon would.
func (c *daemonCtl) stop() {
	c.srv.CloseClientConnections()
	c.srv.Close()
}

func restartableDaemon(t *testing.T, h fakeHandlers) (*client.Client, *daemonLog, *daemonCtl) {
	t.Helper()
	d, err := os.MkdirTemp("", "fgd")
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
	notFound := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}
	route("GET /v1/search", h.search, func(w http.ResponseWriter, _ *http.Request) { serveChanges(w) })
	route("GET /v1/change", h.change, notFound)
	route("GET /v1/watch", h.watch, notFound)
	route("POST /v1/invalidate", h.invalidate, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	ctl := &daemonCtl{t: t, sock: filepath.Join(d, "s"), mux: mux}
	ctl.start()
	t.Cleanup(func() {
		ctl.srv.Close()
		_ = os.RemoveAll(d)
	})
	return client.New(ctl.sock), log, ctl
}

func serveChanges(w http.ResponseWriter, changes ...forge.Change) {
	if changes == nil {
		changes = []forge.Change{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string][]forge.Change{"changes": changes})
}

// serveChangesFor serves like the daemon: checks come back omitted unless the
// request opted in with include=checks.
func serveChangesFor(w http.ResponseWriter, r *http.Request, changes ...forge.Change) {
	if !slices.Contains(strings.Split(r.URL.Query().Get("include"), ","), "checks") {
		omitted := make([]forge.Change, len(changes))
		for i, c := range changes {
			c.Checks = forge.Checks{Omitted: true}
			omitted[i] = c
		}
		changes = omitted
	}
	serveChanges(w, changes...)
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
// label ("checks", "states").
func (r ghReq) kind() string {
	switch {
	case strings.HasPrefix(r.Query, "mutation"):
		return "mutation"
	case !strings.Contains(r.Query, "r0:repository("):
		return "list"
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
	ci      bool
}

func (f fixturePR) ref() PRRef { return PRRef{f.repo, f.number} }

func (f fixturePR) change() forge.Change {
	repo, _ := forge.ParseRepo(f.repo)
	c := forge.Change{
		ID: f.id, Repo: repo, Number: f.number, Title: fmt.Sprintf("t%d", f.number),
		URL:   fmt.Sprintf("https://github.com/%s/pull/%d", f.repo, f.number),
		State: forge.StateOpen, Mergeable: forge.MergeableClean, ReviewDecision: forge.ReviewNone,
		UpdatedAt: f.updated,
	}
	if f.stack != nil {
		c.Stack = &forge.Stack{Number: f.stack.Number, Size: f.stack.Size, BaseRef: f.stack.BaseRefName, Position: f.pos}
	}
	if f.ci {
		c.Checks = forge.Checks{Rollup: forge.RollupPass, Runs: []forge.CheckRun{{Kind: "check", Name: "build", Workflow: "ci", Status: "completed", Conclusion: "success", StartedAt: fxT0, CompletedAt: fxT0.Add(time.Minute)}}}
	}
	return c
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

// ghServes answers list searches with prs (every search alias alike), stack
// checks with an empty rollup and states as OPEN.
func ghServes(prs ...fixturePR) func(ghReq) (int, string) {
	nodes := make([]string, 0, len(prs))
	for _, f := range prs {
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
		case "checks":
			return http.StatusOK, aliasedBody(r, func(PRRef) string { return `{"commits":{"nodes":[]}}` })
		case "states":
			return http.StatusOK, aliasedBody(r, func(PRRef) string { return `{"__typename":"PullRequest","state":"OPEN"}` })
		}
		return http.StatusInternalServerError, "unexpected request"
	}
}

var (
	fxT0    = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	fxStack = &PRStack{Number: 3, Size: 2, BaseRefName: "main"}
	pr7     = fixturePR{id: "PR_7", repo: "a/x", number: 7, updated: fxT0, stack: fxStack, pos: 1}
	pr8     = fixturePR{id: "PR_8", repo: "a/x", number: 8, updated: fxT0.Add(time.Hour), stack: fxStack, pos: 2}
	pr9     = fixturePR{id: "PR_9", repo: "a/x", number: 9, updated: fxT0.Add(2 * time.Hour)}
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
	c7, c8, c9 := pr7, pr8, pr9
	c7.ci, c8.ci, c9.ci = true, true, true
	fc, dl := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, r *http.Request) {
		serveChangesFor(w, r, c7.change(), c8.change(), c9.change())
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
	if !strings.Contains(q.Get("include"), "checks") {
		t.Errorf("search include = %q, want checks", q.Get("include"))
	}
	want := []PR{c7.want(), c8.want(), c9.want()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v, want %+v", got, want)
	}
	for _, p := range got {
		if len(p.StatusCheckRollup) == 0 {
			t.Errorf("#%d has no check rollup", p.Number)
		}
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
	ciOwn1, ciUp2, ciOwn3, ciOwn4 := own1, up2, own3, own4
	ciOwn1.ci, ciUp2.ci, ciOwn3.ci, ciOwn4.ci = true, true, true, true
	search := func(failOwned bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			switch {
			case strings.HasSuffix(q, " author:@me"):
				serveChangesFor(w, r, ciOwn1.change(), ciUp2.change())
			case failOwned:
				http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			default:
				serveChangesFor(w, r, ciOwn3.change(), ciOwn1.change(), ciOwn4.change())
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
			if !strings.Contains(c.Query.Get("include"), "checks") {
				t.Errorf("search include = %q, want checks", c.Query.Get("include"))
			}
		}
		slices.Sort(qs)
		if want := []string{"is:pr -repo:a/x is:open author:@me", "is:pr -repo:a/x is:open user:@me"}; !slices.Equal(qs, want) {
			t.Errorf("search queries = %q, want %q", qs, want)
		}
		want := mergeCrossRepo(3, []PR{ciOwn1.want(), ciUp2.want()}, []PR{ciOwn3.want(), ciOwn1.want(), ciOwn4.want()})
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

func TestForgedStacksFromChangeWithoutGitHub(t *testing.T) {
	g, ghl := fakeGitHub(t, ghServes(pr7, pr8, pr9))
	fc, _ := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
		serveChanges(w, pr7.change(), pr8.change(), pr9.change())
	}})
	src := NewForgedSource(g, fc)

	check := func(t *testing.T, got []PR) {
		t.Helper()
		if want := []PR{pr7.want(), pr8.want(), pr9.want()}; !reflect.DeepEqual(got, want) {
			t.Errorf("rows = %+v, want %+v", got, want)
		}
		if got[0].Stack == nil || got[0].StackPosition != 1 || got[1].StackPosition != 2 || got[2].Stack != nil {
			t.Errorf("stack fields not filled from Change.Stack: %+v", got)
		}
		if n := len(ghl.reqs); n != 0 {
			t.Errorf("GitHub requests = %d, want 0", n)
		}
	}
	t.Run("FetchPRs", func(t *testing.T) {
		got, _, err := src.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatal(err)
		}
		check(t, got)
	})
	t.Run("fresh FetchPRs", func(t *testing.T) {
		got, _, err := src.fresh().FetchPRs("is:open", 20)
		if err != nil {
			t.Fatal(err)
		}
		check(t, got)
	})
}

func TestForgedFallbackStillYieldsStacks(t *testing.T) {
	g, _ := fakeGitHub(t, ghServes(pr7, pr8, pr9))
	got, _, err := NewForgedSource(g, deadClient(t)).FetchPRs("is:open", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Stack == nil || got[0].Stack.Number != 3 || got[0].StackPosition != 1 ||
		got[1].StackPosition != 2 || got[2].Stack != nil {
		t.Errorf("fallback rows lack stacks: %+v", got)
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
		serveChangesFor(w, r, c)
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
		if !strings.Contains(q.Get("include"), "checks") {
			t.Errorf("change include = %q, want checks", q.Get("include"))
		}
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

func TestForgedFetchChecksOmittedFallsBackToGraphSource(t *testing.T) {
	c7, c8 := pr7.change(), pr8.change()
	c7.Checks.Runs = []forge.CheckRun{{Kind: "check", Name: "build", Status: "in_progress"}}
	c8.Checks = forge.Checks{Omitted: true, Runs: []forge.CheckRun{{Kind: "check", Name: "stale", Status: "completed", Conclusion: "success"}}}
	g, ghl := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, func(PRRef) string {
			return `{"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[` +
				`{"__typename":"StatusContext","context":"ci/gh","state":"SUCCESS","targetUrl":""}]}}}}]}}`
		})
	})
	fc, _ := fakeDaemon(t, fakeHandlers{change: func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("number") == "8" {
			serveChanges(w, c8)
			return
		}
		serveChangesFor(w, r, c7)
	}})

	got, err := NewForgedSource(g, fc).FetchChecks([]PRRef{pr7.ref(), pr8.ref()})
	if err != nil {
		t.Fatalf("FetchChecks: %v", err)
	}
	if !reflect.DeepEqual(got[pr7.ref()], mapForgedChecks(c7.Checks.Runs)) {
		t.Errorf("ref 7 = %+v, want the daemon's", got[pr7.ref()])
	}
	if c := got[pr8.ref()]; len(c) != 1 || c[0].Context != "ci/gh" {
		t.Errorf("ref 8 = %+v, want GitHub's, not the omitted daemon rollup", c)
	}
	if refs := ghl.refs("checks"); !slices.Equal(refs, []PRRef{pr8.ref()}) {
		t.Errorf("GitHub check refs = %v, want only #8", refs)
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

func TestForgedCachedViewsNeverFallBack(t *testing.T) {
	t.Run("dead daemon returns the error", func(t *testing.T) {
		g, ghl := fakeGitHub(t, ghServes(pr7, pr8))
		src := NewForgedSource(g, deadClient(t))
		cp, ok := CachedPRSource(src)
		if !ok {
			t.Fatal("CachedPRSource: ok = false")
		}
		cx, ok := CachedCrossRepoPRSource(src)
		if !ok {
			t.Fatal("CachedCrossRepoPRSource: ok = false")
		}
		if _, _, err := cp.FetchPRs("is:open", 20); err == nil {
			t.Error("FetchPRs: want error")
		}
		if _, _, err := cx.FetchCrossRepoPRs("is:open", 20); err == nil {
			t.Error("FetchCrossRepoPRs: want error")
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0", n)
		}
	})

	t.Run("live daemon rows with the default max_age", func(t *testing.T) {
		g, ghl := fakeGitHub(t, ghServes(pr7))
		fc, dl := fakeDaemon(t, fakeHandlers{search: func(w http.ResponseWriter, _ *http.Request) {
			serveChanges(w, pr7.change())
		}})
		src := NewForgedSource(g, fc)
		cp, _ := CachedPRSource(src)
		cx, _ := CachedCrossRepoPRSource(src)
		got, _, err := cp.FetchPRs("is:open", 20)
		if err != nil {
			t.Fatalf("FetchPRs: %v", err)
		}
		if want := []PR{pr7.want()}; !reflect.DeepEqual(got, want) {
			t.Errorf("rows = %+v, want %+v", got, want)
		}
		if _, _, err := cx.FetchCrossRepoPRs("is:open", 20); err != nil {
			t.Fatalf("FetchCrossRepoPRs: %v", err)
		}
		searches := dl.calls("/v1/search")
		if len(searches) != 3 {
			t.Fatalf("search calls = %d, want 3", len(searches))
		}
		for _, c := range searches {
			if c.Query.Has("max_age") {
				t.Errorf("cached read sent max_age=%q, want daemon default", c.Query.Get("max_age"))
			}
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0", n)
		}
	})

	t.Run("over the search cap returns errNoCache", func(t *testing.T) {
		g, ghl := fakeGitHub(t, ghServes(pr7))
		fc, dl := fakeDaemon(t, fakeHandlers{})
		src := NewForgedSource(g, fc)
		cp, _ := CachedPRSource(src)
		cx, _ := CachedCrossRepoPRSource(src)
		if _, _, err := cp.FetchPRs("is:open", forgedSearchMax+1); !errors.Is(err, errNoCache) {
			t.Errorf("FetchPRs err = %v, want errNoCache", err)
		}
		if _, _, err := cx.FetchCrossRepoPRs("is:open", forgedSearchMax+1); !errors.Is(err, errNoCache) {
			t.Errorf("FetchCrossRepoPRs err = %v, want errNoCache", err)
		}
		if n := len(dl.calls("/v1/search")); n != 0 {
			t.Errorf("search calls = %d, want 0", n)
		}
		if n := ghl.count("list"); n != 0 {
			t.Errorf("GitHub list requests = %d, want 0", n)
		}
	})
}

func TestForgedCachedViewsOnlyForForgedSources(t *testing.T) {
	g, _ := fakeGitHub(t, ghServes(pr7))
	if v, ok := CachedPRSource(g); ok || v != nil {
		t.Errorf("CachedPRSource(GraphSource) = %v, %v, want nil, false", v, ok)
	}
	if v, ok := CachedCrossRepoPRSource(g); ok || v != nil {
		t.Errorf("CachedCrossRepoPRSource(GraphSource) = %v, %v, want nil, false", v, ok)
	}
	src := NewForgedSource(g, deadClient(t))
	if _, ok := CachedPRSource(src); !ok {
		t.Error("CachedPRSource(ForgedSource): ok = false")
	}
	if _, ok := CachedCrossRepoPRSource(src); !ok {
		t.Error("CachedCrossRepoPRSource(ForgedSource): ok = false")
	}
}

// --- event-driven reads -------------------------------------------------------

func TestForgedRefreshPRReadsFresh(t *testing.T) {
	c7 := pr7.change()
	c7.Mergeable = forge.MergeableConflict
	c7.MergeState = "dirty"
	c7.Checks = forge.Checks{Rollup: forge.RollupPending, Runs: []forge.CheckRun{{Kind: "check", Name: "build", Status: "in_progress"}}}
	g, _ := fakeGitHub(t, ghServes())
	fc, dl := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: c7})})

	pr, err := NewForgedSource(g, fc).RefreshPR(pr7.ref())
	if err != nil {
		t.Fatalf("RefreshPR: %v", err)
	}
	if pr.Mergeable != "CONFLICTING" || pr.MergeStateStatus != "DIRTY" || len(pr.StatusCheckRollup) != 1 {
		t.Errorf("pr = mergeable %q, mss %q, checks %d; want CONFLICTING, DIRTY, 1", pr.Mergeable, pr.MergeStateStatus, len(pr.StatusCheckRollup))
	}
	calls := dl.calls("/v1/change")
	if len(calls) != 1 {
		t.Fatalf("change calls = %d, want 1", len(calls))
	}
	q := calls[0].Query
	if q.Get("max_age") != "0s" || q.Get("number") != "7" || q.Get("include") != "checks" {
		t.Errorf("change query = %v, want max_age=0s number=7 include=checks", q)
	}
}

func TestForgedRefreshPRErrorIsReturned(t *testing.T) {
	g, ghl := fakeGitHub(t, ghServes())
	if _, err := NewForgedSource(g, deadClient(t)).RefreshPR(pr7.ref()); err == nil {
		t.Error("RefreshPR on a dead daemon = nil error, want the daemon error")
	}
	if n := ghl.count("list") + ghl.count("checks") + ghl.count("states"); n != 0 {
		t.Errorf("GitHub requests = %d, want 0 (no fallback)", n)
	}
}

func TestFreshChecksSource(t *testing.T) {
	c7 := pr7.change()
	c7.Checks.Runs = []forge.CheckRun{{Kind: "check", Name: "build", Status: "completed", Conclusion: "success"}}
	g, _ := fakeGitHub(t, ghServes())
	fc, dl := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: c7})})

	if _, err := FreshChecksSource(NewForgedSource(g, fc)).FetchChecks([]PRRef{pr7.ref()}); err != nil {
		t.Fatal(err)
	}
	if got := dl.calls("/v1/change")[0].Query.Get("max_age"); got != "0s" {
		t.Errorf("max_age = %q, want 0s", got)
	}

	plain := fixedChecks{}
	if got := FreshChecksSource(plain); got != ChecksSource(plain) {
		t.Errorf("non-forged source = %v, want passed through", got)
	}
}

type fixedChecks struct{}

func (fixedChecks) FetchChecks([]PRRef) (map[PRRef][]Check, error) { return nil, nil }

var (
	_ PRRefresher  = ForgedSource{}
	_ DetailSource = ForgedSource{}
)

// --- hybrid details ---------------------------------------------------------

func detailNode(files string) func(PRRef) string {
	return func(PRRef) string {
		return `{"comments":{"nodes":[{"author":{"login":"gql","__typename":"User"},"body":"from graphql","createdAt":"2026-01-01T00:00:00Z"}]},` +
			`"reviews":{"nodes":[]},"latestReviews":{"nodes":[{"author":{"login":"alice","__typename":"User"},"body":"","state":"APPROVED","submittedAt":"2026-01-02T00:00:00Z"}]},` +
			`"mergeStateStatus":"GQL","mergeable":"UNKNOWN","isDraft":false,` +
			`"reviewRequests":{"nodes":[{"requestedReviewer":{"__typename":"User","login":"bob"}}]},` +
			`"files":{"nodes":[` + files + `]},"reviewThreads":{"nodes":[]}}`
	}
}

func conversationChange(c forge.Change) forge.Change {
	alice := forge.Actor{Login: "alice"}
	bot := forge.Actor{Login: "dependabot", IsBot: true}
	c.Draft = true
	c.Mergeable = forge.MergeableConflict
	c.MergeState = "dirty"
	c.Conversation = &forge.Conversation{
		Comments: []forge.Comment{{Author: bot, Body: "bump\x1b[31m", CreatedAt: fxT0}},
		Reviews:  []forge.Review{{Author: alice, State: "approved", Body: "lgtm", SubmittedAt: fxT0}},
		ReviewThreads: []forge.ReviewThread{{
			Resolved: true, Path: "a.go", Line: 12,
			Comments: []forge.Comment{{Author: alice, Body: "nit", CreatedAt: fxT0}},
		}},
	}
	return c
}

func TestForgedFetchDetailsOverlaysForgedFields(t *testing.T) {
	g, ghl := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, detailNode(`{"path":"a.go","additions":3,"deletions":1}`))
	})
	fc, dl := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: conversationChange(pr7.change())})})

	details, raws, err := NewForgedSource(g, fc).FetchDetails([]PRRef{pr7.ref()})
	if err != nil {
		t.Fatalf("FetchDetails: %v", err)
	}
	d := details[pr7.ref()]
	if d.MergeStateStatus != "GQL" || d.Mergeable != "UNKNOWN" || d.IsDraft {
		t.Errorf("scalars = %q %q draft=%v, want GraphQL's live GQL UNKNOWN false", d.MergeStateStatus, d.Mergeable, d.IsDraft)
	}
	if len(d.Comments) != 1 || d.Comments[0].Author.Login != "app/dependabot" || d.Comments[0].Body != "bump" {
		t.Errorf("comments = %+v, want one sanitized comment by app/dependabot", d.Comments)
	}
	if len(d.Reviews) != 1 || d.Reviews[0].State != "APPROVED" || d.Reviews[0].Author.Login != "alice" {
		t.Errorf("reviews = %+v, want alice APPROVED", d.Reviews)
	}
	if len(d.Files) != 1 || d.Files[0].Path != "a.go" || len(d.ReviewRequests) != 1 || len(d.LatestReviews) != 1 {
		t.Errorf("graphql-only fields lost: files=%v requests=%v latest=%v", d.Files, d.ReviewRequests, d.LatestReviews)
	}

	q := dl.calls("/v1/change")[0].Query
	if !strings.Contains(q.Get("include"), "conversation") || q.Has("max_age") {
		t.Errorf("change query = %v, want include conversation and the daemon default max age", q)
	}
	if n := ghl.count("states"); n != 1 {
		t.Errorf("detail GraphQL calls = %d, want 1", n)
	}

	var back PRDetail
	if err := json.Unmarshal(raws[pr7.ref()], &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, d) {
		t.Errorf("raw round-trip = %+v, want %+v", back, d)
	}
}

func TestForgedFetchDetailsTruncatedFallsBackToGraphQL(t *testing.T) {
	trunc := conversationChange(pr7.change())
	trunc.Conversation.CommentsTruncated = true
	g, _ := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, detailNode(""))
	})
	fc, _ := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: trunc})})

	details, _, err := NewForgedSource(g, fc).FetchDetails([]PRRef{pr7.ref()})
	if err != nil {
		t.Fatal(err)
	}
	d := details[pr7.ref()]
	if d.MergeStateStatus != "GQL" || len(d.Comments) != 1 || d.Comments[0].Body != "from graphql" {
		t.Errorf("detail = %+v, want wholly from GraphQL", d)
	}
}

func TestForgedFetchDetailsThreadTruncationDoesNotFallBack(t *testing.T) {
	c := conversationChange(pr7.change())
	c.Conversation.ThreadsTruncated = true
	c.Conversation.ReviewThreads[0].CommentsTruncated = true
	g, _ := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, detailNode(""))
	})
	fc, _ := fakeDaemon(t, fakeHandlers{change: changeServes(map[int]forge.Change{7: c})})

	details, _, err := NewForgedSource(g, fc).FetchDetails([]PRRef{pr7.ref()})
	if err != nil {
		t.Fatal(err)
	}
	if d := details[pr7.ref()]; len(d.Comments) != 1 || d.Comments[0].Body != "bump" {
		t.Errorf("comments = %+v, want forged's: thread truncation does not concern the overlay", d.Comments)
	}
}

func TestForgedFetchDetailsDeadDaemonUsesGraphQL(t *testing.T) {
	g, _ := fakeGitHub(t, func(r ghReq) (int, string) {
		return http.StatusOK, aliasedBody(r, detailNode(""))
	})
	details, raws, err := NewForgedSource(g, deadClient(t)).FetchDetails([]PRRef{pr7.ref()})
	if err != nil {
		t.Fatal(err)
	}
	if details[pr7.ref()].MergeStateStatus != "GQL" || len(raws[pr7.ref()]) == 0 {
		t.Errorf("detail = %+v, want GraphQL's", details[pr7.ref()])
	}
}
