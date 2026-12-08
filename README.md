# prdash

A fast terminal dashboard for triaging GitHub pull requests, built on
[Bubble Tea](https://github.com/charmbracelet/bubbletea). It lists a repo's open
PRs, surfaces the one thing each needs (merge conflict, failing checks, missing
reviewers, ready-to-merge), and turns the focused PR into a worktree with one
key.

![prdash browsing charmbracelet/bubbletea: cached instant paint, triage preview, expanded PR view](demo/board.gif)

## Features

- **Dense board** of open PRs with CI, review, and conflict/behind glyphs, drafts
  demoted, grouped by author outside the "mine" view.
- **Triage preview** — the focused PR's recommended next action, check rollup,
  requested reviewers, and a folded comment timeline (rendered markdown).
- **Fuzzy find** (`/`) narrows any board to the rows you type.
- **Runs board** — repo-wide GitHub Actions workflow runs, running and queued
  first, live status and job preview.
- **Action palette** (`a`) runs against the focused PR or a multi-selected set —
  merge, rerun failed checks, update branch, mark ready, copy URL/branch, open in
  browser, and open a git worktree.
- **Stale-while-revalidate caching** — the PR list, per-PR detail, and the
  assignable-members list are cached to disk (`$XDG_STATE_HOME/prdash`) and
  painted instantly on launch, then refreshed in the background. Each board's
  section halves are pre-warmed at startup, too.

## Install

Run anywhere: inside a GitHub checkout it shows that repo first; elsewhere it
shows the all-repos board (requires the [`gh`](https://cli.github.com) CLI,
authenticated):

```sh
nix run github:noamsto/prdash
# or
go build -o prdash . && ./prdash
```

## Keys

### Board (PR / issue list)

| Key | Action |
|-----|--------|
| `↑↓` / `j` `k` | move the cursor |
| `→` / `l` | open the expanded PR view (PR mode only) |
| `⇥` (Tab) | cycle PRs → Issues → Runs |
| `p` | unfold all comments in the preview's timeline (PR only) |
| `z` | maximize the preview; `alt+j` / `alt+k` scroll it |
| `s` | cycle state (open · merged · closed · …) |
| `R` | assign reviewers (PR only) |
| `D` | toggle drafts (PR only) |
| `g` | group the default board by author instead of Review requested / Mine / Others (PR only) |
| `e` | fold / unfold the focused repo group (default PR board); the current repo's group stays expanded |
| `/` | fuzzy find (type `@login` or `author:` to filter by author) · `space` select · `V` select cluster → category → all → none |
| `ctrl+r` · `F5` | refresh the whole board and drop held rows |
| `r` on a repo group header | refresh only that repo's rows with a fresh read (default PR board with several repos; otherwise the whole board) |
| `a` | actions menu · `?` legend · `q` quit · `ctrl+c` quits from anywhere, prompts and overlays included |

Actions on the focused PR (or the whole selection):

| Key | Action |
|-----|--------|
| `enter` | open a git worktree |
| `W` | open a worktree per selected item (prompts first past four) |
| `m` merge (squash) · `S` merge stack up to here · `r` rerun checks · `u` update branch (prompts on Dependabot PRs) · `d` / `x` ask Dependabot to rebase / recreate · `M` mark ready | PR only |
| `y` copy # · `Y` copy URL · `b` copy branch · `o` open in browser | |

### Runs board

| Key | Action |
|-----|--------|
| `↑↓` / `j` `k` | move the cursor |
| `←` `→` / `h` `l` | focus a job in the preview |
| `enter` | view the focused job's logs |
| `r` | rerun failed jobs |
| `o` | open in browser |
| `Y` / `b` | copy URL / branch |
| `s` | cycle recent · active · failed |
| `/` | filter with `branch:`, `workflow:`, `event:`, `actor:` or `@login`, plus fuzzy text |

The board loads the 50 most recent runs, plus any in-progress or queued runs
beyond them, so `active` shows those even when they are older than the window.
Multi-select (`space`, `V`) is off on this board.

### Expanded PR view (`→` / `l`)

| Key | Action |
|-----|--------|
| `⇥` / `→` / `l` | next tab · `shift+⇥` / `←` / `h` previous tab |
| `1` `2` `3` `4` | jump to Conversation / Reviews / Checks / Diff |
| `j` `k` / `↑↓` | scroll (moves the check cursor on the Checks tab) |
| `<` `>` (or `,` `.`) | scroll the diff horizontally |
| `J` / `K` | next / previous PR |
| `r` / `R` | rerun the hovered / all failed checks (Checks tab) |
| `enter` | open a worktree · `esc` (or `←` on the first tab) back to list · `q` quit |

The copy actions (`y` `Y` `b`) grab the whole selection at once when multiple
items are selected with `space`.

The footer is a compact one-line status bar. `ctrl+e` unfolds it into a docked
panel listing every action available for the focused row (or, with a selection,
the batch-capable ones); `?` shows the full keymap. On a wide terminal the
preview shows beside the list, with the footer under it.
Scroll the preview with `alt+j` / `alt+k`, or with the mouse wheel while the
pointer is over the visible preview pane.

## Repo groups

The default PR board (state `open`, no typed qualifier) groups PRs by
repository. Inside a checkout, the current repo's group comes first, with its
Review requested / Mine / Others sections (or by author under `g`). It always
leads the board and is always expanded; with no open PRs of its own it shows its
header with a muted `no open PRs` line. Below it, one
group per other repo with an open PR you opened, or any open PR in a repo
you own, newest activity first.
Every group is expanded: its rows sit under its header, and a blank line
separates the groups.

A group header is `owner/repo  N · <stage counts>` with a rule filling the
rest of the line. The `owner/` prefix stays dim so the repo names — the part
that differs — read apart at a glance. The stage glyphs:

| Glyph | Bucket |
|-------|--------|
| `✗` | failing checks or changes requested |
| the running-checks clock | checks running |
| `●` | awaiting review |
| `⧉` | blocked on its stack parent |
| `◌` | draft |
| `✓` | approved with no failing or running checks (merge state isn't known until you focus a PR) |
| `•` | anything else |

Counts come from the list rows alone. prdash fetches a PR's detail and checks
for the rows it shows, so folding a group takes its PRs out of that work.

- `j`/`k` (and the arrows, `ctrl+j`/`ctrl+k`) stop on a group header as well as
  on its rows — one line in each direction — and the preview swaps to that
  group's stage counts with the keys that header answers to.
- `enter` on a header switches the shell to that repo's main worktree: its
  default branch, where that repo's session lives, through the same
  [worktree handoff](#worktree-handoff) `enter` uses on a PR row. A repo with no
  local checkout answers with the checkout notice instead. `enter` on a folded
  header unfolds it first.
- `e` folds a group to its header line, or unfolds it again. Other actions on a
  header — folded or not — do nothing and say so. Folding drops that group's
  selection. The current repo's group never folds: `e` on it is a no-op with a
  status hint.
- `/` matches PRs inside folded groups, and reveals the group when you clear or
  leave the filter on a match.
- **Outside a repo:** run from a directory that isn't a GitHub checkout, the
  board shows only the cross-repo groups (PRs you opened, plus any open PR in a
  repo you own), newest group first, each foldable with `e`. The header reads
  `all repos`; there is no current-repo group. The Issues and Runs boards (`⇥`),
  the state cycle `s` (merged, closed), `g` and typed qualifiers in `/` need a
  repo and answer with a status hint. `/` still fuzzy-finds. Worktree actions
  (`enter`, `W`, `X`) use the checkout at `$PRDASH_REPOS_ROOT/<owner>/<repo>`
  for every row.
- **Worktrees on another repo:** `enter`, `W` and `X` use the checkout at
  `$PRDASH_REPOS_ROOT/<owner>/<repo>` (default `~/git`), only if its `origin` is
  that repo. Otherwise prdash shows a notice with the path it tried and does
  nothing.
- **Scope:** the grouped view is the default open board only. The state cycle
  `s` (merged, closed…) and typed qualifiers (`@login`, `is:`, `author:`…) show
  the current repo only, as before. The Issues and Runs boards are current-repo
  only.
- **Search:** the cross-repo search is one GraphQL search per refresh, cached
  and painted on launch like the main list. It takes the 100 most recently
  updated matching PRs, so repos past that are not shown.

## Launching for a named repo

`prdash --repo owner/name` shows that repo's board without needing a local
checkout of it, regardless of the current directory (any other value is
rejected). Boards, Issues, Runs, the state cycle `s` and typed qualifiers work
as in a checkout. Actions that need a local checkout of the repo (worktrees,
branch cleanup) look for one under `$PRDASH_REPOS_ROOT/<owner>/<repo>` and
otherwise show a notice, or, with `PRDASH_ACTION_FILE` set, hand off a path-free
entry (see [Worktree handoff](#worktree-handoff)). Without `--repo`, nothing
changes.

## Worktree handoff

`enter` and `W` (bulk) open git worktrees, which must run in the parent shell so
the tmux window can switch. prdash supports two modes:

- **Standalone** — with no orchestrator, prdash exits the alt-screen and runs the
  command itself. `enter` runs `og focus <repo> <ref>`, which brings a PR's
  running worker or open window into view and otherwise opens its worktree
  (`ref` is the branch, or `pr:N` when the branch isn't fetched locally or the PR
  comes from a fork); a repo header runs `og focus <repo>`.
- **Orchestrated** — when `PRDASH_ACTION_FILE` is set, prdash appends one line
  per chosen action to that file and quits; a wrapper (e.g. a tmux popup binding)
  reads the file and runs or forwards each entry.

Each line is `<key>\t<json>`, where `<key>` is the action key (`enter`, `W`, …)
and the JSON is one of two shapes, told apart by its first byte:

- `[...]` — an argv to run, e.g. `["wt","switch","feat/x"]`, or
  `["wt","-C","/path/to/checkout","switch","pr:7"]` for another repo's local
  checkout.
- `{...}` — a path-free entry, written only when prdash was launched with
  `--repo` and no local checkout of the row's repo exists, so the far side can
  resolve its own checkout:

  ```json
  {"repo":"owner/name","kind":"pr","target":"feat/x","pr":7,"args":["switch","feat/x"],"key":"enter"}
  ```

  | Field | Meaning |
  |-------|---------|
  | `repo` | `owner/name` of the row |
  | `kind` | `pr`, `issue` or `repo` |
  | `target` | the ref `og focus` takes (the head branch, `pr:N` for fork PRs, the derived branch for issues), or `^` (worktrunk's default-branch shortcut) for repo headers |
  | `pr` | PR number (PR rows only); the head branch may not be fetched on the far side, so a consumer can fall back to `pr:<pr>` |
  | `args` | the argv after its program name: `["focus","<repo>","<ref>"]` for PR rows, `["focus","<repo>"]` for repo headers, and `["switch","-c","feat/x"]` for issues |
  | `key` | the action key, same as the line prefix |

  A repo group header with no local checkout also writes a path-free entry, of
  the exact shape `{"repo":"owner/name","kind":"repo","target":"^","args":["focus","owner/name"],"key":"enter"}`.

  Compare `repo` case-insensitively (it is GitHub's spelling for PR rows and
  the `--repo` value as typed for issue rows). Run `args` as an argv; when
  forwarding over ssh, shell-quote each element on every hop. A head branch that
  is not a plain branch name is sent as `pr:<pr>` instead.

  With `--repo` and a local checkout at a different path, the argv form is
  still written, carrying that local path.

`enter` on a PR row runs `og focus <repo> <ref>`, and on a repo group header
`og focus <repo>`. `og` resolves `<repo>` from the host's project snapshot, so
the repo must be checked out on the same host. `W` (bulk) still runs
`wt -C <checkout> switch …` in the repo's local checkout (see
[Repo groups](#repo-groups)). With no local checkout, a repo header writes the
path-free `{...}` repo entry described above instead.

## Opening URLs

`o` opens the PR, issue, or check in your browser. When `$BROWSER` is set,
prdash runs `$BROWSER <url>` instead of `open`/`xdg-open`. Inside a lazytmux
mirrored session, `BROWSER=og-open` routes the open to the controlling host.
