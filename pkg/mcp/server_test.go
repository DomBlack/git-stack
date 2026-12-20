package mcp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DomBlack/git-stack/pkg/app"
	"github.com/DomBlack/git-stack/pkg/cache"
	"github.com/DomBlack/git-stack/pkg/config"
	"github.com/DomBlack/git-stack/pkg/exec"
	"github.com/DomBlack/git-stack/pkg/forge"
	"github.com/DomBlack/git-stack/pkg/git"
	"github.com/DomBlack/git-stack/pkg/git/gittest"
	"github.com/DomBlack/git-stack/pkg/stack"
	"github.com/DomBlack/git-stack/pkg/stack/stacktest"
)

type fakeForge struct {
	prs     []forge.PullRequest
	updates map[int]forge.UpdatePR
	merged  []int
	checks  map[int]forge.CheckSummary
	renamed []string
}

func (f *fakeForge) Checks(context.Context, git.Repo, []int) (map[int]forge.CheckSummary, error) {
	return f.checks, nil
}

func (f *fakeForge) MergeStack(_ context.Context, _ git.Repo, n int, _ forge.MergeMethod) (forge.MergeOutcome, error) {
	f.merged = append(f.merged, n)
	return forge.MergeOutcome{Status: forge.MergeMerged, SHA: "feedface"}, nil
}

func (f *fakeForge) ListPRs(context.Context, git.Repo) ([]forge.PullRequest, error) {
	return slices.Clone(f.prs), nil
}
func (f *fakeForge) ClosePR(context.Context, git.Repo, int, string) error { return nil }
func (f *fakeForge) RenameBranch(_ context.Context, _ git.Repo, from, to string) error {
	f.renamed = append(f.renamed, from+" -> "+to)
	return nil
}
func (f *fakeForge) CreateStack(context.Context, git.Repo, []int) (forge.StackRef, error) {
	return forge.StackRef{}, nil
}
func (f *fakeForge) PR(_ context.Context, _ git.Repo, n int) (forge.PullRequest, error) {
	for _, pr := range f.prs {
		if pr.Number == n {
			return pr, nil
		}
	}
	return forge.PullRequest{}, stack.Newf(stack.KindInvalidArgs, "there is no pull request #%d", n)
}
func (f *fakeForge) OpenPRFor(_ context.Context, _ git.Repo, branch string) (forge.PullRequest, bool, error) {
	for _, pr := range f.prs {
		if pr.Head == branch && !pr.Fork && (pr.State == forge.StateOpen || pr.State == forge.StateDraft) {
			return pr, true, nil
		}
	}
	return forge.PullRequest{}, false, nil
}
func (f *fakeForge) CreatePR(context.Context, git.Repo, forge.CreatePR) (forge.PullRequest, error) {
	return forge.PullRequest{}, nil
}
func (f *fakeForge) UpdatePR(_ context.Context, _ git.Repo, n int, in forge.UpdatePR) error {
	if f.updates == nil {
		f.updates = map[int]forge.UpdatePR{}
	}
	// Merge, so marking a PR ready after its text update keeps both.
	cur := f.updates[n]
	if in.Title != nil {
		cur.Title, cur.Body = in.Title, in.Body
	}
	if in.Ready != nil {
		cur.Ready = in.Ready
		for i := range f.prs {
			if f.prs[i].Number == n && *in.Ready {
				f.prs[i].State = forge.StateOpen
			}
		}
	}
	if in.Base != nil {
		cur.Base = in.Base
	}
	f.updates[n] = cur
	return nil
}

type harness struct {
	t       *testing.T
	dir     string
	repo    git.Repo
	backend *stacktest.Backend
	forge   *fakeForge
	session *mcp.ClientSession
	stdout  *os.File
	stdoutR *os.File
	// noRepoPath stops call from injecting repo_path.
	noRepoPath bool
	log        *strings.Builder
}

// newHarness builds main -> a -> b (HEAD on b) with an in-memory backend
// and connects a client over in-memory transports. os.Stdout is replaced
// by a pipe for the test's lifetime so any pollution is detectable.
func newHarness(t *testing.T, roots ...string) *harness {
	t.Helper()
	gittest.Isolate(t)
	dir := gittest.InitRepo(t)
	gittest.Run(t, dir, "switch", "-q", "-c", "a")
	gittest.Commit(t, dir, "a.txt", "a", "feat: a")
	gittest.Run(t, dir, "switch", "-q", "-c", "b")
	gittest.Commit(t, dir, "b.txt", "b", "feat: b")
	gittest.InitRemote(t, dir)

	g := git.New(exec.New())
	repo, err := g.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	backend := stacktest.New(g, stack.NewGraph([]stack.Stack{{Trunk: "main", Branches: []stack.Branch{{Name: "a"}, {Name: "b"}}}}))
	ff := &fakeForge{prs: []forge.PullRequest{{Number: 7, Head: "a", Base: "main", State: forge.StateOpen, URL: "u/7", Title: "A"}}}
	backend.SubmitFn = func(o stack.SubmitOptions) error {
		for _, name := range []string{"a", "b"} {
			if _, ok := app.PRsFor(ff.prs)[name]; !ok {
				st := forge.StateDraft
				if o.Publish {
					st = forge.StateOpen
				}
				ff.prs = append(ff.prs, forge.PullRequest{Number: 10 + len(ff.prs), Head: name, State: st, URL: "u/" + name})
			}
		}
		return nil
	}

	h := &harness{t: t, dir: dir, repo: repo, backend: backend, forge: ff}
	h.stdoutR, h.stdout, err = os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = h.stdout
	t.Cleanup(func() { os.Stdout = old })

	h.log = &strings.Builder{}
	srv := New(Options{
		Version:    "test",
		Cwd:        t.TempDir(), // deliberately not the repo: tests must pass repo_path or roots
		Git:        g,
		Log:        slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		NewBareApp: func(context.Context) (*app.App, error) { return app.New(app.Deps{Git: g}), nil },
		NewApp: func(context.Context, git.Repo) (*app.App, error) {
			cfg := config.Defaults()
			cfg.CacheTTL = 0
			return app.New(app.Deps{
				Git: g, Meta: backend, Tracker: backend, Submit: backend,
				Forge: ff, Cache: cache.New(repo), Config: cfg,
			}), nil
		},
	})
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.MCP().Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	for _, r := range roots {
		if r == "USE_REPO" {
			r = dir
		}
		client.AddRoots(&mcp.Root{URI: "file://" + r}) //nolint:staticcheck // roots stay supported during the deprecation window
	}
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	h.session = cs
	return h
}

// call invokes a tool and decodes its structured content into out.
func (h *harness) call(name string, args map[string]any, out any) (*mcp.CallToolResult, string) {
	h.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	if _, ok := args["repo_path"]; !ok && !h.noRepoPath {
		args["repo_path"] = h.dir
	}
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("%s: protocol error: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok {
			text = tc.Text
		}
	}
	if res.IsError && out != nil {
		h.t.Fatalf("%s: unexpected tool error: %s", name, text)
	}
	if !res.IsError && out != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			h.t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			h.t.Fatalf("%s: decode structured content %s: %v", name, b, err)
		}
	}
	return res, text
}

func (h *harness) toolErr(name string, args map[string]any) toolError {
	h.t.Helper()
	res, text := h.call(name, args, nil)
	if !res.IsError {
		h.t.Fatalf("%s: expected an error, got %+v", name, res.StructuredContent)
	}
	var te toolError
	if err := json.Unmarshal([]byte(text), &te); err != nil {
		h.t.Fatalf("%s: error is not JSON: %q", name, text)
	}
	return te
}

func (h *harness) assertNoStdout() {
	h.t.Helper()
	_ = h.stdout.Close()
	data, _ := io.ReadAll(h.stdoutR)
	if len(data) != 0 {
		h.t.Fatalf("tool paths wrote to os.Stdout: %q", data)
	}
}

func (h *harness) current() string { return gittest.Run(h.t, h.dir, "branch", "--show-current") }

func TestToolsAreListedWithAnnotationsAndSchemas(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	res, err := h.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		got[tool.Name] = tool
	}
	for _, name := range []string{"stack_view", "stack_create", "stack_modify", "stack_absorb", "stack_reorder", "stack_move", "stack_fold", "stack_rename", "stack_untrack", "stack_doctor", "stack_init", "stack_pop", "stack_restack", "stack_undo", "stack_navigate", "stack_get", "stack_submit", "stack_sync"} {
		if got[name] == nil {
			t.Errorf("missing tool %s", name)
		}
	}
	if !got["stack_view"].Annotations.ReadOnlyHint || got["stack_submit"].Annotations.DestructiveHint == nil || !*got["stack_submit"].Annotations.DestructiveHint ||
		got["stack_sync"].Annotations.OpenWorldHint == nil || !*got["stack_sync"].Annotations.OpenWorldHint {
		t.Error("annotations wrong")
	}
	schema, _ := json.Marshal(got["stack_create"].InputSchema)
	if !strings.Contains(string(schema), "repo_path") || !strings.Contains(string(schema), "defaults to the client") || !strings.Contains(string(schema), `"required":["message"]`) {
		t.Errorf("stack_create schema = %s", schema)
	}
	for tool, field := range map[string]string{"stack_reorder": "order", "stack_move": "onto"} {
		raw, _ := json.Marshal(got[tool].InputSchema)
		var sch struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &sch); err != nil || !strings.HasPrefix(sch.Properties[field].Description, "required:") {
			t.Errorf("%s: %s should be described as required: %s", tool, field, raw)
		}
	}
	init := h.session.InitializeResult()
	if init == nil || !strings.HasPrefix(init.Instructions, "git-stack manages stacked branches") {
		t.Error("instructions missing")
	}
}

// stack_view lists each branch's own commits, capped like the log, with
// subjects exactly as git has them.
func TestViewCommits(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	odd := "Odd \x1b[31mred\x1b[0m \"quoted\" ünïcode"
	for i := range 10 {
		gittest.Run(t, h.dir, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("more %d", i))
	}
	gittest.Run(t, h.dir, "commit", "-q", "--allow-empty", "-m", odd)

	var v viewOutput
	_, text := h.call("stack_view", map[string]any{"fresh": false}, &v)
	b := v.Stacks[0].Branches[1]
	// Twelve commits of its own: the odd one, more 9 to 0, and feat: b.
	if len(b.Commits) != app.MaxCommits || b.MoreCommits != 2 || b.Commits[0].Subject != odd || b.Commits[9].Subject != "more 1" {
		t.Errorf("b commits = %+v (+%d)", b.Commits, b.MoreCommits)
	}
	if b.Commits[0].SHA != gittest.Run(t, h.dir, "rev-parse", "b") {
		t.Errorf("commits carry the full id, newest first: %+v", b.Commits[0])
	}
	if !strings.Contains(text, `"more_commits":2`) || !strings.Contains(text, `"commits":[{"sha":`) {
		t.Errorf("field names: %s", text)
	}
}

func TestViewCurrentStack(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	gittest.Run(t, h.dir, "branch", "x", "main")
	h.backend.SetGraph(stack.NewGraph([]stack.Stack{
		{Trunk: "main", Branches: []stack.Branch{{Name: "a"}, {Name: "b"}}},
		{Trunk: "main", Branches: []stack.Branch{{Name: "x"}}},
	}))

	var v viewOutput
	h.call("stack_view", map[string]any{"fresh": false}, &v)
	if len(v.Stacks) != 2 {
		t.Fatalf("every stack without current_stack: %+v", v.Stacks)
	}
	v = viewOutput{}
	h.call("stack_view", map[string]any{"fresh": false, "current_stack": true}, &v)
	if len(v.Stacks) != 1 || v.Stacks[0].Branches[0].Name != "a" || !slices.Equal(v.Trunks, []string{"main"}) {
		t.Errorf("current_stack should keep only b's stack: %+v", v)
	}
}

func TestViewCreateModifyNavigate(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()

	var v viewOutput
	h.call("stack_view", map[string]any{"include_untracked": true}, &v)
	if v.CurrentBranch != "b" || !slices.Equal(v.Trunks, []string{"main"}) || len(v.Stacks) != 1 {
		t.Fatalf("view = %+v", v)
	}
	bs := v.Stacks[0].Branches
	if bs[0].Name != "a" || bs[0].Parent != "main" || bs[0].PR == nil || bs[0].PR.Number != 7 || bs[0].PR.State != "open" ||
		bs[1].Name != "b" || bs[1].Parent != "a" || !bs[1].IsCurrent || bs[1].PR != nil || bs[1].NeedsRestack {
		t.Errorf("branches = %+v", bs)
	}
	if bs[0].PR == nil || bs[0].PR.Title != "A" {
		t.Errorf("a's PR should carry its title: %+v", bs[0].PR)
	}
	for i, name := range []string{"a", "b"} {
		want := []viewCommit{{SHA: gittest.Run(t, h.dir, "rev-parse", name), Subject: "feat: " + name}}
		if !slices.Equal(bs[i].Commits, want) || bs[i].MoreCommits != 0 {
			t.Errorf("%s commits = %+v (+%d), want %+v", name, bs[i].Commits, bs[i].MoreCommits, want)
		}
	}

	// create requires a message: the SDK rejects it against the schema.
	if res, text := h.call("stack_create", map[string]any{}, nil); !res.IsError || !strings.Contains(text, "message") {
		t.Errorf("create without message: %v %q", res.IsError, text)
	}
	if te := h.toolErr("stack_create", map[string]any{"message": "  "}); te.Code != "invalid_args" {
		t.Errorf("blank message: %+v", te)
	}
	gittest.WriteFile(t, h.dir, "c.txt", "c")
	var cr app.CreateResult
	h.call("stack_create", map[string]any{"message": "feat: add c\n\nbody", "staging": "all"}, &cr)
	if cr.Branch != "feat-add-c" || cr.Parent != "b" || cr.Commit == nil || cr.Commit.Subject != "feat: add c" || h.current() != "feat-add-c" {
		t.Errorf("create = %+v (on %s)", cr, h.current())
	}

	// modify with a conflict yields structured next steps in tool terms:
	// feat-add-c edits b.txt, then b's amend edits it differently. Record
	// feat-add-c's base the way gh stack does, so only its own commits
	// are replayed.
	bTip := gittest.Run(t, h.dir, "rev-parse", "b")
	_ = h.backend.Update(context.Background(), h.repo, func(g *stack.Graph) error {
		for i := range g.Stacks {
			for j := range g.Stacks[i].Branches {
				if b := &g.Stacks[i].Branches[j]; b.Name == "feat-add-c" {
					b.Base = bTip
				}
			}
		}
		return nil
	})
	gittest.Commit(t, h.dir, "b.txt", "c side", "c edits b")
	var nav navigateOutput
	h.call("stack_navigate", map[string]any{"direction": "down"}, &nav)
	if nav.To != "b" || h.current() != "b" {
		t.Errorf("down = %+v", nav)
	}
	gittest.WriteFile(t, h.dir, "b.txt", "b2")
	te := h.toolErr("stack_modify", map[string]any{"staging": "update"})
	if te.Code != "conflict" || !slices.Equal(te.Files, []string{"b.txt"}) || !slices.ContainsFunc(te.NextSteps, func(s string) bool { return s == "call stack_continue" }) {
		t.Errorf("conflict error = %+v", te)
	}
	// Resolve it and carry on: feat-add-c lands on the amended b and the
	// run ends back on b.
	gittest.WriteFile(t, h.dir, "b.txt", "resolved")
	gittest.Run(t, h.dir, "add", "b.txt")
	var rr app.RestackResult
	h.call("stack_continue", map[string]any{}, &rr)
	if len(rr.Moved) == 0 || h.current() != "b" {
		t.Errorf("stack_continue = %+v (on %s)", rr, h.current())
	}
	if te := h.toolErr("stack_abort", map[string]any{}); te.Code != "invalid_args" {
		t.Errorf("stack_abort with nothing pending = %+v", te)
	}
	var mr app.ModifyResult
	gittest.Run(t, h.dir, "merge-base", "--is-ancestor", "b", "feat-add-c")
	if te := h.toolErr("stack_restack", map[string]any{"continue": true}); te.Code != "invalid_args" {
		t.Errorf("continue with nothing pending = %+v", te)
	}
	gittest.WriteFile(t, h.dir, "b2.txt", "b2")
	h.call("stack_modify", map[string]any{"mode": "commit", "message": "second", "staging": "all"}, &mr)
	if mr.Amended || mr.Commit.Subject != "second" || !slices.Equal(mr.Restacked, []string{"feat-add-c"}) {
		t.Errorf("modify commit = %+v", mr)
	}
	if te := h.toolErr("stack_modify", map[string]any{"mode": "squash"}); te.Code != "invalid_args" {
		t.Errorf("bad mode: %+v", te)
	}

	h.call("stack_restack", map[string]any{"scope": "upstack"}, &rr)
	if !slices.Equal(rr.Branches, []string{"b", "feat-add-c"}) {
		t.Errorf("restack = %+v", rr)
	}
	if len(rr.InPlace)+len(rr.Moved) == 0 {
		t.Errorf("restack reported neither moved nor in place: %+v", rr)
	}
	var only app.RestackResult
	h.call("stack_restack", map[string]any{"scope": "only"}, &only)
	if len(only.Branches) != 1 {
		t.Errorf("restack only = %+v", only)
	}

	h.call("stack_navigate", map[string]any{"direction": "bottom"}, &nav)
	h.call("stack_navigate", map[string]any{"direction": "down"}, &nav)
	if nav.To != "main" || h.current() != "main" {
		t.Errorf("down from bottom = %+v", nav)
	}
	h.call("stack_navigate", map[string]any{"direction": "down"}, &nav)
	if !nav.Clamped || nav.Message == "" {
		t.Errorf("clamp = %+v", nav)
	}
	h.call("stack_navigate", map[string]any{"branch": "feat-add-c"}, &nav)
	if h.current() != "feat-add-c" {
		t.Errorf("checkout by name: on %s", h.current())
	}
	if te := h.toolErr("stack_navigate", map[string]any{"branch": "nope"}); te.Code != "invalid_args" {
		t.Errorf("bad branch: %+v", te)
	}
	if te := h.toolErr("stack_navigate", map[string]any{}); te.Code != "invalid_args" {
		t.Errorf("no direction: %+v", te)
	}
}

func TestSubmitAndSync(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()

	var sr app.SubmitResult
	h.call("stack_submit", map[string]any{"dry_run": true}, &sr)
	if !sr.DryRun || len(h.backend.Submits) != 0 || len(sr.PullRequests) != 2 || !sr.PullRequests[1].WouldCreate {
		t.Errorf("dry run = %+v", sr)
	}

	h.call("stack_submit", map[string]any{"pull_requests": map[string]any{"b": map[string]any{"title": "B!", "body": "because"}}}, &sr)
	if len(h.backend.Submits) != 1 || h.backend.Submits[0].Interactive || h.backend.Submits[0].Publish {
		t.Errorf("submit opts = %+v", h.backend.Submits)
	}
	b := sr.PullRequests[1]
	if !b.Created || !b.TextUpdated || b.State != forge.StateOpen || b.Number == 0 {
		t.Errorf("b = %+v", b)
	}
	if up := h.forge.updates[b.Number]; up.Title == nil || *up.Title != "B!" {
		t.Errorf("text not applied: %+v", h.forge.updates)
	}
	if len(sr.Notices) != 0 {
		t.Errorf("no notices expected when texts were supplied: %v", sr.Notices)
	}

	var sy app.SyncResult
	h.call("stack_sync", map[string]any{"prune": true, "no_restack": true}, &sy)
	if sy.Remote != "origin" || len(sy.Trunks) != 1 || sy.Trunks[0].Status != app.TrunkUpToDate {
		t.Errorf("sync = %+v", sy)
	}
}

func TestMerge(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	// a has PR 7 (open). Give b one too, then merge up to it without syncing.
	h.forge.prs = append(h.forge.prs, forge.PullRequest{Number: 8, Head: "b", Base: "a", State: forge.StateOpen, URL: "u/8"})
	var mr app.MergeResult
	h.call("stack_merge", map[string]any{"method": "rebase", "no_sync": true}, &mr)
	if len(mr.PullRequests) != 2 || mr.PullRequests[0].Branch != "a" || mr.PullRequests[1].Number != 8 || mr.Status != forge.MergeMerged || mr.SHA != "feedface" || mr.Sync != nil {
		t.Errorf("merge = %+v", mr)
	}
	if len(h.forge.merged) != 1 || h.forge.merged[0] != 8 {
		t.Errorf("forge merged %v, want [8]", h.forge.merged)
	}

	// A draft in the way is refused before anything is merged.
	h.forge.prs[1].State = forge.StateDraft
	res, text := h.call("stack_merge", map[string]any{"branch": "b"}, nil)
	var te toolError
	if !res.IsError || json.Unmarshal([]byte(text), &te) != nil || te.Code != stack.KindInvalidArgs.Code() || !strings.Contains(te.Message, "draft") {
		t.Errorf("draft: %v %q", res.IsError, text)
	}
	if res, text := h.call("stack_merge", map[string]any{"method": "fast-forward"}, nil); !res.IsError || !strings.Contains(text, "not one of") {
		t.Errorf("bad method: %v %q", res.IsError, text)
	}
	if len(h.forge.merged) != 1 {
		t.Errorf("refused merges must not reach the forge: %v", h.forge.merged)
	}
}

func TestMergeChecks(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	h.forge.prs = append(h.forge.prs, forge.PullRequest{Number: 8, Head: "b", Base: "a", State: forge.StateOpen, URL: "u/8"})
	h.forge.checks = map[int]forge.CheckSummary{
		7: {Failing: []string{"lint"}, Pending: []string{"build"}},
		8: {Pending: []string{"test (macos-latest)"}},
	}

	// A failing check refuses with the checks spelt out, and nothing merges.
	res, text := h.call("stack_merge", map[string]any{"no_sync": true}, nil)
	var te toolError
	if !res.IsError || json.Unmarshal([]byte(text), &te) != nil {
		t.Fatalf("want a tool error, got %v %q", res.IsError, text)
	}
	want := []stack.PRChecks{
		{Number: 7, Branch: "a", Failing: []string{"lint"}, Pending: []string{"build"}},
		{Number: 8, Branch: "b", Pending: []string{"test (macos-latest)"}},
	}
	if te.Code != "checks_failing" || !slices.EqualFunc(te.Checks, want, func(a, b stack.PRChecks) bool {
		return a.Number == b.Number && a.Branch == b.Branch && slices.Equal(a.Failing, b.Failing) && slices.Equal(a.Pending, b.Pending)
	}) {
		t.Errorf("error = %s", text)
	}
	if len(te.NextSteps) != 1 || !strings.Contains(te.NextSteps[0], "stack_merge with force: true") || strings.Contains(te.NextSteps[0], "git stack") {
		t.Errorf("next steps should name tools: %q", te.NextSteps)
	}
	if !strings.Contains(text, `"failing":["lint"]`) {
		t.Errorf("checks should be plain JSON fields: %s", text)
	}

	// Only running checks: a different code, so agents know to wait.
	h.forge.checks = map[int]forge.CheckSummary{8: {Pending: []string{"build"}}}
	res, text = h.call("stack_merge", map[string]any{"no_sync": true}, nil)
	if !res.IsError || json.Unmarshal([]byte(text), &te) != nil || te.Code != "checks_pending" {
		t.Errorf("pending: %q", text)
	}
	if len(h.forge.merged) != 0 {
		t.Fatalf("refused merges must not reach the forge: %v", h.forge.merged)
	}

	// force merges anyway.
	var mr app.MergeResult
	h.call("stack_merge", map[string]any{"no_sync": true, "force": true}, &mr)
	if mr.Status != forge.MergeMerged || len(h.forge.merged) != 1 {
		t.Errorf("forced merge = %+v, forge merged %v", mr, h.forge.merged)
	}
}

func TestSyncConflictKeepsTheResult(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	// main gains its own a.txt on the remote, which clashes with a's.
	gittest.Run(t, h.dir, "switch", "-q", "--detach", "main")
	gittest.Commit(t, h.dir, "a.txt", "main's version", "remote: a.txt")
	gittest.Run(t, h.dir, "push", "-q", "origin", "HEAD:refs/heads/main")
	gittest.Run(t, h.dir, "switch", "-q", "b")

	res, text := h.call("stack_sync", nil, nil)
	if !res.IsError {
		t.Fatalf("want a tool error, got %+v", res.StructuredContent)
	}
	var te toolError
	if err := json.Unmarshal([]byte(text), &te); err != nil || te.Code != stack.KindConflict.Code() || !strings.Contains(te.Message, "1 conflict (a)") {
		t.Errorf("error = %q %v", text, err)
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var sy app.SyncResult
	if err := json.Unmarshal(b, &sy); err != nil {
		t.Fatalf("structured result %s: %v", b, err)
	}
	if len(sy.Conflicts) != 1 || sy.Conflicts[0].Branch != "a" || len(sy.Trunks) != 1 || sy.Trunks[0].Status != app.TrunkFastForwarded || len(sy.Notices) == 0 {
		t.Errorf("sync = %+v", sy)
	}
}

// A conflict restacking the branches above an absorb is an error, but the
// absorb itself happened and the result comes back with it.
func TestAbsorbConflictAboveKeepsTheResult(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	// c changes a.txt too, which clashes with the edit absorbed into a.
	gittest.Run(t, h.dir, "switch", "-q", "-c", "c")
	gittest.Commit(t, h.dir, "a.txt", "c's version", "feat: c")
	gittest.Run(t, h.dir, "switch", "-q", "b")
	g := h.backend.Graph()
	g.Stacks[0].Branches = append(g.Stacks[0].Branches, stack.Branch{Name: "c"})
	gittest.WriteFile(t, h.dir, "a.txt", "A")
	gittest.Run(t, h.dir, "add", "a.txt")

	res, text := h.call("stack_absorb", nil, nil)
	if !res.IsError {
		t.Fatalf("want a tool error, got %+v", res.StructuredContent)
	}
	var te toolError
	if err := json.Unmarshal([]byte(text), &te); err != nil || te.Code != stack.KindConflict.Code() {
		t.Errorf("error = %q %v", text, err)
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var ab app.AbsorbResult
	if err := json.Unmarshal(b, &ab); err != nil {
		t.Fatalf("structured result %s: %v", b, err)
	}
	if !ab.Applied || len(ab.Rewritten) != 2 || ab.Rewritten[0].Name != "a" || ab.Rewritten[1].Name != "b" {
		t.Errorf("absorb = %+v", ab)
	}
}

// A conflict replaying a moved branch onto its new parent is an error, but
// the move itself was recorded and the result comes back with it. Aborting
// puts both stacks back.
func TestMoveConflictKeepsTheResult(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	// p edits a.txt too, which clashes with a's own version of the file.
	gittest.Run(t, h.dir, "switch", "-q", "-c", "p", "main")
	gittest.Commit(t, h.dir, "a.txt", "p's version", "feat: p")
	gittest.Run(t, h.dir, "switch", "-q", "b")
	g := h.backend.Graph()
	g.Stacks = append(g.Stacks, stack.Stack{Trunk: "main", Branches: []stack.Branch{{Name: "p"}}})
	aBefore := gittest.Run(t, h.dir, "rev-parse", "a")
	bBefore := gittest.Run(t, h.dir, "rev-parse", "b")

	res, text := h.call("stack_move", map[string]any{"source": "a", "onto": "p"}, nil)
	if !res.IsError {
		t.Fatalf("want a tool error, got %+v", res.StructuredContent)
	}
	var te toolError
	if err := json.Unmarshal([]byte(text), &te); err != nil || te.Code != stack.KindConflict.Code() {
		t.Errorf("error = %q %v", text, err)
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var mv app.MoveResult
	if err := json.Unmarshal(b, &mv); err != nil {
		t.Fatalf("structured result %s: %v", b, err)
	}
	if mv.Branch != "a" || mv.Onto != "p" || !slices.Equal(mv.Moved, []string{"a", "b"}) {
		t.Errorf("move = %+v", mv)
	}

	h.call("stack_abort", map[string]any{}, nil)
	g = h.backend.Graph()
	if s, _, ok := g.StackOf("b"); !ok || !slices.Equal(s.Names(), []string{"a", "b"}) || s.Trunk != "main" {
		t.Errorf("a's stack after abort = %+v", s)
	}
	if s, _, ok := g.StackOf("p"); !ok || !slices.Equal(s.Names(), []string{"p"}) {
		t.Errorf("p's stack after abort = %+v", s)
	}
	if got := gittest.Run(t, h.dir, "rev-parse", "a"); got != aBefore {
		t.Errorf("a = %s, want %s", got, aBefore)
	}
	if got := gittest.Run(t, h.dir, "rev-parse", "b"); got != bBefore {
		t.Errorf("b = %s, want %s", got, bBefore)
	}
}

func TestRepoResolution(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	te := h.toolErr("stack_view", map[string]any{"repo_path": t.TempDir()})
	if te.Code != "not_repo" || len(te.NextSteps) == 0 {
		t.Errorf("not a repo: %+v", te)
	}
	// Without repo_path and without roots the cwd (a temp dir) is used.
	h.noRepoPath = true
	if te := h.toolErr("stack_view", map[string]any{}); te.Code != "not_repo" {
		t.Errorf("cwd fallback: %+v", te)
	}
}

// TestRootsSkippedOnNewProtocol: the SDK's default protocol (2026-07-28)
// has no roots, so a call without repo_path must fall back to the working
// directory immediately rather than waiting for a roots lookup.
func TestRootsSkippedOnNewProtocol(t *testing.T) {
	h := newHarness(t, "USE_REPO")
	defer h.assertNoStdout()
	h.noRepoPath = true
	start := time.Now()
	te := h.toolErr("stack_view", map[string]any{"fresh": false})
	if te.Code != "not_repo" {
		t.Errorf("cwd fallback: %+v", te)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("call took %s; the roots timeout must not apply on the new protocol", d)
	}
}

// TestRootEntry covers the race-free hand-off between the initialised hook
// and the first tool call for old-protocol clients.
func TestRootEntry(t *testing.T) {
	s := New(Options{Git: git.New(exec.New()), NewApp: func(context.Context, git.Repo) (*app.App, error) { return nil, nil }})
	var sess *mcp.ServerSession
	e1 := s.entryFor(sess)
	e2 := s.entryFor(sess)
	if e1 != e2 {
		t.Fatal("entryFor must return the same entry for a session")
	}
	select {
	case <-e1.ready:
		t.Fatal("entry ready too early")
	default:
	}
	e1.done("/repo")
	e1.done("/other") // second completion is ignored
	<-e1.ready
	if e1.path != "/repo" {
		t.Errorf("path = %q", e1.path)
	}
}

func TestRootPath(t *testing.T) {
	if rootPath("file:///tmp/x") != "/tmp/x" || rootPath("https://x") != "" || rootPath("/plain") != "/plain" {
		t.Error("rootPath")
	}
}

func TestNoTransitiveUIImport(t *testing.T) {
	res, err := exec.New().Run(context.Background(), exec.Cmd{Name: "go", Args: []string{"list", "-deps", "."}, Dir: mustAbs(t, ".")})
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, dep := range strings.Split(res.Out(), "\n") {
		if strings.HasSuffix(dep, "/pkg/ui") || strings.HasPrefix(dep, "charm.land/") {
			t.Errorf("pkg/mcp must not depend on TUI code, found %s", dep)
		}
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *fakeForge) PullRequestURL(_ context.Context, _ git.Repo, n int) (string, error) {
	return fmt.Sprintf("https://forge.test/o/r/pull/%d", n), nil
}

// stack_absorb plans with dry_run and applies without one; the result
// carries the plan either way.
func TestAbsorb(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	oldA := gittest.Run(t, h.dir, "rev-parse", "a")
	gittest.WriteFile(t, h.dir, "a.txt", "A")
	gittest.Run(t, h.dir, "add", "a.txt")

	var res app.AbsorbResult
	h.call("stack_absorb", map[string]any{"dry_run": true}, &res)
	if res.Applied || !res.DryRun || len(res.Plan.Hunks) != 1 || res.Plan.Hunks[0].Target == nil || res.Plan.Hunks[0].Target.Branch != "a" {
		t.Fatalf("dry run = %+v", res)
	}
	if gittest.Run(t, h.dir, "rev-parse", "a") != oldA {
		t.Error("dry run moved a")
	}

	oldB := gittest.Run(t, h.dir, "rev-parse", "b")
	h.call("stack_absorb", nil, &res)
	if !res.Applied || len(res.Rewritten) != 2 || res.Rewritten[0].Name != "a" || res.Rewritten[1].Name != "b" {
		t.Fatalf("absorb = %+v", res)
	}
	if got := gittest.Run(t, h.dir, "show", "a:a.txt"); got != "A" {
		t.Errorf("a:a.txt = %q", got)
	}
	if gittest.Run(t, h.dir, "rev-parse", "b") == oldB || res.Rewritten[1].From != oldB {
		t.Error("b's tip did not move")
	}
	if _, err := gittest.RunErr(t, h.dir, "diff", "--cached", "--quiet"); err != nil {
		t.Error("index should be clean")
	}
	if h.current() != "b" {
		t.Errorf("current = %s", h.current())
	}

	// Nothing staged is a structured error with next steps in tool terms.
	te := h.toolErr("stack_absorb", nil)
	if te.Code != "invalid_args" || len(te.NextSteps) == 0 {
		t.Errorf("error = %+v", te)
	}
}

func TestReorderMoveInit(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var ro app.ReorderResult
	h.call("stack_reorder", map[string]any{"order": []string{"b", "a"}}, &ro)
	if !ro.Changed || len(ro.Restacked) != 2 {
		t.Fatalf("reorder = %+v", ro)
	}
	if _, err := gittest.RunErr(t, h.dir, "cat-file", "-e", "b:a.txt"); err == nil {
		t.Error("b still has a's file")
	}
	if te := h.toolErr("stack_reorder", map[string]any{"order": []string{"a"}}); te.Code != "invalid_args" {
		t.Errorf("bad order = %+v", te)
	}
	if te := h.toolErr("stack_reorder", nil); te.Code != "invalid_args" {
		t.Errorf("no order = %+v", te)
	}

	gittest.Run(t, h.dir, "switch", "-q", "-c", "p", "main")
	gittest.Commit(t, h.dir, "p.txt", "p", "p")
	var in app.InitResult
	h.call("stack_init", nil, &in)
	if in.Trunk != "main" || len(in.Branches) != 1 || in.Branches[0] != "p" {
		t.Fatalf("init = %+v", in)
	}

	var mv app.MoveResult
	h.call("stack_move", map[string]any{"source": "a", "onto": "p"}, &mv)
	if mv.Branch != "a" || mv.Onto != "p" || len(mv.Moved) != 1 || mv.NewStack {
		t.Fatalf("move = %+v", mv)
	}
	g := h.backend.Graph()
	if s, _, ok := g.StackOf("a"); !ok || s.Bottom() != "p" {
		t.Errorf("a's stack = %+v", s)
	}
	if te := h.toolErr("stack_move", map[string]any{"source": "a"}); te.Code != "invalid_args" {
		t.Errorf("no onto = %+v", te)
	}
}

func TestFold(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var res app.FoldResult
	h.call("stack_fold", map[string]any{"keep": true}, &res)
	if res.Into != "b" || res.Folded != "a" {
		t.Fatalf("fold = %+v", res)
	}
	if s, _, ok := h.backend.Graph().StackOf("b"); !ok || len(s.Branches) != 1 {
		t.Errorf("b's stack = %+v", s)
	}
	if h.current() != "b" {
		t.Errorf("current = %s", h.current())
	}
	if te := h.toolErr("stack_fold", nil); te.Code != "invalid_args" || !strings.Contains(te.Message, "bottom of its stack") {
		t.Errorf("bottom = %+v", te)
	}
}

func TestPop(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var res app.PopResult
	h.call("stack_pop", nil, &res)
	if res.Branch != "b" || res.Parent != "a" || res.StackGone {
		t.Fatalf("pop = %+v", res)
	}
	if got := gittest.Run(t, h.dir, "diff", "--cached", "--name-only"); got != "b.txt" {
		t.Errorf("staged = %q", got)
	}
	gittest.WriteFile(t, h.dir, "a.txt", "dirty")
	if te := h.toolErr("stack_pop", nil); te.Code != "invalid_args" || len(te.NextSteps) == 0 {
		t.Errorf("dirty tree = %+v", te)
	}
}

func TestCreateInsert(t *testing.T) {
	h := newHarness(t) // main -> a -> b, HEAD on b
	defer h.assertNoStdout()
	gittest.Run(t, h.dir, "switch", "-q", "a")
	gittest.WriteFile(t, h.dir, "n.txt", "n")
	var cr app.CreateResult
	h.call("stack_create", map[string]any{"message": "feat: n", "branch": "n", "staging": "all", "insert": true}, &cr)
	if cr.Branch != "n" || cr.Parent != "a" || !cr.Inserted || !slices.Equal(cr.Restacked, []string{"b"}) || h.current() != "n" {
		t.Fatalf("create = %+v (on %s)", cr, h.current())
	}
	if s, _, _ := h.backend.Graph().StackOf("a"); !slices.Equal(s.Names(), []string{"a", "n", "b"}) {
		t.Errorf("order = %v", s.Names())
	}

	// A conflict keeps the result alongside the error.
	gittest.WriteFile(t, h.dir, "b.txt", "not b")
	res, text := h.call("stack_create", map[string]any{"message": "feat: m", "branch": "m", "staging": "all", "insert": true}, nil)
	if !res.IsError || !strings.Contains(text, `"code":"conflict"`) {
		t.Fatalf("conflict: %q", text)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(raw), `"branch":"m"`) || !strings.Contains(string(raw), `"inserted":true`) {
		t.Errorf("structured result on conflict = %s", raw)
	}
	h.call("stack_abort", nil, nil)

	gittest.Run(t, h.dir, "switch", "-q", "main")
	if te := h.toolErr("stack_create", map[string]any{"message": "x", "insert": true}); te.Code != "invalid_args" {
		t.Errorf("insert on trunk = %+v", te)
	}
}

func TestUntrack(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var res app.UntrackResult
	h.call("stack_untrack", map[string]any{"branch": "a", "only": true}, &res)
	if len(res.Untracked) != 1 || res.Untracked[0] != "a" || res.Parent != "main" || len(res.Restacked) != 1 {
		t.Fatalf("untrack only = %+v", res)
	}
	if len(res.NextSteps) != 1 || res.NextSteps[0] != `call stack_init with branches: ["a"]` {
		t.Errorf("next steps = %q", res.NextSteps)
	}
	if _, err := gittest.RunErr(t, h.dir, "cat-file", "-e", "b:a.txt"); err == nil {
		t.Error("b still has a's file")
	}
	h.call("stack_untrack", nil, &res)
	if len(res.Untracked) != 1 || res.Untracked[0] != "b" || len(h.backend.Graph().Stacks) != 0 {
		t.Fatalf("untrack = %+v, stacks %+v", res, h.backend.Graph().Stacks)
	}
	if h.current() != "b" {
		t.Errorf("current = %s", h.current())
	}
	if te := h.toolErr("stack_untrack", nil); te.Code != "not_in_stack" {
		t.Errorf("untracked = %+v", te)
	}
}

func TestRename(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var res app.RenameResult
	h.call("stack_rename", map[string]any{"name": "b2"}, &res)
	if res.From != "b" || res.To != "b2" || res.Remote != "origin" || !slices.Equal(h.forge.renamed, []string{"b -> b2"}) {
		t.Fatalf("rename = %+v, renamed on the forge: %v", res, h.forge.renamed)
	}
	if s, i, ok := h.backend.Graph().StackOf("b2"); !ok || i != 1 || s.Bottom() != "a" {
		t.Errorf("b2's stack = %+v", s)
	}
	if h.current() != "b2" {
		t.Errorf("current = %s", h.current())
	}
	if te := h.toolErr("stack_rename", map[string]any{"name": "a"}); te.Code != "invalid_args" || !strings.Contains(te.Message, "already exists") {
		t.Errorf("taken = %+v", te)
	}
}

func TestGet(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	// c is on origin only, with a pull request in no stack.
	gittest.Run(t, h.dir, "switch", "-q", "-c", "c", "main")
	gittest.Commit(t, h.dir, "c.txt", "c", "feat: c")
	gittest.Run(t, h.dir, "push", "-q", "origin", "c")
	gittest.Run(t, h.dir, "switch", "-q", "b")
	gittest.Run(t, h.dir, "branch", "-q", "-D", "c")
	h.forge.prs = append(h.forge.prs,
		forge.PullRequest{Number: 9, Head: "c", Base: "main", State: forge.StateOpen},
		forge.PullRequest{Number: 11, Head: "f", Base: "main", State: forge.StateOpen, Fork: true})

	var res app.GetResult
	h.call("stack_get", map[string]any{"target": "#9"}, &res)
	if res.Source != app.GetPRs || res.Branch != "c" || len(res.Created) != 1 || h.current() != "c" {
		t.Fatalf("get = %+v on %s", res, h.current())
	}
	h.call("stack_get", map[string]any{"target": "a"}, &res)
	if res.Source != app.GetLocal || res.Branch != "a" || h.current() != "a" {
		t.Errorf("tracked = %+v on %s", res, h.current())
	}
	if te := h.toolErr("stack_get", map[string]any{"target": "11"}); te.Code != "unsupported" || len(te.NextSteps) == 0 {
		t.Errorf("fork = %+v", te)
	}
}

func TestDoctor(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	var res app.DoctorResult
	h.call("stack_doctor", nil, &res)
	byID := map[string]string{}
	for _, c := range res.List {
		byID[c.ID] = string(c.Status) + "<" + c.Parent
	}
	if byID["git"] != "ok<" || byID["stacks"] != "ok<" || byID["stacks.missing"] != "ok<stacks" || res.Failed != 0 {
		t.Errorf("doctor = %+v", res)
	}
}

// Outside a repository (no repo_path, no roots, the server's own directory
// not a repository) stack_doctor still runs the checks that need none.
func TestDoctorOutsideARepository(t *testing.T) {
	h := newHarness(t)
	defer h.assertNoStdout()
	h.noRepoPath = true
	var res app.DoctorResult
	h.call("stack_doctor", nil, &res)
	var ids []string
	for _, c := range res.List {
		ids = append(ids, c.ID)
	}
	if !slices.Contains(ids, "git") || slices.Contains(ids, "stacks") {
		t.Errorf("checks = %v", ids)
	}
	if te := h.toolErr("stack_view", nil); te.Code != "not_repo" {
		t.Errorf("other tools still need a repository: %+v", te)
	}
}
