package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DomBlack/git-stack/pkg/app"
	"github.com/DomBlack/git-stack/pkg/forge"
	"github.com/DomBlack/git-stack/pkg/git"
	"github.com/DomBlack/git-stack/pkg/stack"
)

func boolp(b bool) *bool { return &b }

// repoArg is embedded in every input.
type repoArg struct {
	RepoPath string `json:"repo_path,omitempty" jsonschema:"absolute path inside the git repository; defaults to the client's first root, then the server's working directory"`
}

// --- stack_view ---------------------------------------------------------

type viewInput struct {
	repoArg
	IncludeUntracked bool  `json:"include_untracked,omitempty" jsonschema:"also list local branches that are in no stack"`
	CurrentStack     bool  `json:"current_stack,omitempty" jsonschema:"only the current branch's stack and its trunk (from a trunk, every stack on it); every stack when the current branch is in none"`
	Fresh            *bool `json:"fresh,omitempty" jsonschema:"refresh pull request state from GitHub when the cache is stale (default true); false never touches the network"`
}

type prInfo struct {
	Number int    `json:"number"`
	State  string `json:"state,omitempty" jsonschema:"open, draft, merged, closed, or empty when unknown"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
}

type viewBranch struct {
	Name         string       `json:"name"`
	Parent       string       `json:"parent"`
	Head         string       `json:"head,omitempty"`
	PR           *prInfo      `json:"pr,omitempty"`
	NeedsRestack bool         `json:"needs_restack" jsonschema:"true when the parent's tip is not in this branch's history"`
	NeedsPush    bool         `json:"needs_push" jsonschema:"true when the local branch has moved on from what was pushed, so its PR is behind until stack_submit"`
	IsCurrent    bool         `json:"is_current"`
	Merged       bool         `json:"merged"`
	Worktree     string       `json:"worktree,omitempty" jsonschema:"path of another worktree the branch is checked out in"`
	Commits      []viewCommit `json:"commits,omitempty" jsonschema:"the branch's own commits (not on its parent), newest first, at most 10"`
	MoreCommits  int          `json:"more_commits,omitempty" jsonschema:"how many more of the branch's own commits there are beyond commits"`
}

type viewCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

type viewStack struct {
	Trunk    string       `json:"trunk"`
	Number   int          `json:"number,omitempty" jsonschema:"gh stack's stack number, when known"`
	Branches []viewBranch `json:"branches" jsonschema:"bottom (closest to trunk) to top"`
}

type viewOutput struct {
	CurrentBranch string      `json:"current_branch,omitempty"`
	Trunks        []string    `json:"trunks"`
	Stacks        []viewStack `json:"stacks"`
	Untracked     []string    `json:"untracked,omitempty"`
}

func (s *Server) view(ctx context.Context, req *mcp.CallToolRequest, in viewInput) (*mcp.CallToolResult, viewOutput, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, viewOutput{}, wrapErr(err)
	}
	mode := app.PRsFresh
	if in.Fresh != nil && !*in.Fresh {
		mode = app.PRsCached
	}
	v, err := a.View(ctx, repo, app.ViewOptions{IncludeUntracked: in.IncludeUntracked, CurrentStackOnly: in.CurrentStack, PRs: mode, Commits: true})
	if err != nil {
		return nil, viewOutput{}, wrapErr(err)
	}
	out := viewOutput{CurrentBranch: v.Current, Trunks: []string{}, Stacks: []viewStack{}}
	rowsByName := map[string]app.Row{}
	for _, r := range v.Rows {
		rowsByName[r.Name] = r
		if r.IsTrunk {
			out.Trunks = append(out.Trunks, r.Name)
		} else if !r.Tracked {
			out.Untracked = append(out.Untracked, r.Name)
		}
	}
	for _, st := range v.Graph.Stacks {
		if r, ok := rowsByName[st.Bottom()]; !ok || !r.Tracked {
			// Left out of the view (current_stack).
			continue
		}
		vs := viewStack{Trunk: st.Trunk, Number: st.Number, Branches: []viewBranch{}}
		parent := st.Trunk
		for _, b := range st.Branches {
			vb := viewBranch{Name: b.Name, Parent: parent, Merged: b.Merged()}
			if r, ok := rowsByName[b.Name]; ok {
				vb.Head, vb.NeedsRestack, vb.NeedsPush, vb.IsCurrent, vb.Worktree = r.Head, r.NeedsRestack, r.NeedsPush, r.IsCurrent, r.Worktree
				if r.PR != nil {
					vb.PR = &prInfo{Number: r.PR.Number, State: string(r.PR.State), URL: r.PR.URL, Title: r.PR.Title}
				}
				for _, c := range r.Commits {
					vb.Commits = append(vb.Commits, viewCommit{SHA: c.SHA, Subject: c.Subject})
				}
				vb.MoreCommits = r.MoreCommits
			}
			vs.Branches = append(vs.Branches, vb)
			parent = b.Name
		}
		out.Stacks = append(out.Stacks, vs)
	}
	return nil, out, nil
}

// --- stack_create -------------------------------------------------------

type createInput struct {
	repoArg
	Message string `json:"message" jsonschema:"commit message (subject line, blank line, optional body); required even when nothing is staged so the branch name can be derived"`
	Branch  string `json:"branch,omitempty" jsonschema:"branch name; derived from the message when omitted"`
	Staging string `json:"staging,omitempty" jsonschema:"what to stage before committing: all (git add -A), update (git add -u) or none (default)"`
	UseAI   bool   `json:"use_ai,omitempty" jsonschema:"let git-stack's own AI draft the branch name from the diff (opt-in; you normally write it yourself)"`
	Insert  bool   `json:"insert,omitempty" jsonschema:"put the branch right above the current one even when that is not the top of the stack, and restack the branches above onto it"`
}

func (s *Server) create(ctx context.Context, req *mcp.CallToolRequest, in createInput) (*mcp.CallToolResult, app.CreateResult, error) {
	if strings.TrimSpace(in.Message) == "" {
		return nil, app.CreateResult{}, wrapErr(stack.New(stack.KindInvalidArgs, "message is required"))
	}
	staging, err := parseStaging(in.Staging)
	if err != nil {
		return nil, app.CreateResult{}, wrapErr(err)
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.CreateResult{}, wrapErr(err)
	}
	res, err := a.Create(ctx, repo, app.CreateOptions{
		Name: in.Branch, Message: []string{in.Message}, Staging: staging, UseAI: in.UseAI, Insert: in.Insert,
	})
	if err != nil && res.Branch != "" && errors.Is(err, &stack.Error{Kind: stack.KindConflict}) {
		// The branch is in and committed; restacking the ones above hit a
		// conflict: keep both, as stack_reorder does.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.CreateResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_modify -------------------------------------------------------

type modifyInput struct {
	repoArg
	Mode     string `json:"mode,omitempty" jsonschema:"amend (default) rewrites the branch's commit; commit adds a new one. A branch with no commits of its own always gets a new commit"`
	Staging  string `json:"staging,omitempty" jsonschema:"all, update or none (default)"`
	Message  string `json:"message,omitempty" jsonschema:"new commit message; when amending without it the message is kept"`
	Continue bool   `json:"continue,omitempty" jsonschema:"continue an interrupted restack after resolving conflicts"`
	Abort    bool   `json:"abort,omitempty" jsonschema:"abort an interrupted restack and restore the branches"`
}

func (s *Server) modify(ctx context.Context, req *mcp.CallToolRequest, in modifyInput) (*mcp.CallToolResult, app.ModifyResult, error) {
	staging, err := parseStaging(in.Staging)
	if err != nil {
		return nil, app.ModifyResult{}, wrapErr(err)
	}
	var newCommit bool
	switch in.Mode {
	case "", "amend":
	case "commit":
		newCommit = true
	default:
		return nil, app.ModifyResult{}, wrapErr(stack.Newf(stack.KindInvalidArgs, "mode must be amend or commit, got %q", in.Mode))
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.ModifyResult{}, wrapErr(err)
	}
	o := app.ModifyOptions{NewCommit: newCommit, Staging: staging, Continue: in.Continue, Abort: in.Abort}
	if in.Message != "" {
		o.Message = []string{in.Message}
	}
	res, err := a.Modify(ctx, repo, o)
	if err != nil {
		return nil, app.ModifyResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_absorb -------------------------------------------------------

type absorbInput struct {
	repoArg
	Staging string `json:"staging,omitempty" jsonschema:"what to stage first: all (git add -A), update (git add -u) or none (default). The index is what gets absorbed"`
	DryRun  bool   `json:"dry_run,omitempty" jsonschema:"plan only: report where each staged hunk would go without rewriting any commit"`
}

func (s *Server) absorb(ctx context.Context, req *mcp.CallToolRequest, in absorbInput) (*mcp.CallToolResult, app.AbsorbResult, error) {
	staging, err := parseStaging(in.Staging)
	if err != nil {
		return nil, app.AbsorbResult{}, wrapErr(err)
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.AbsorbResult{}, wrapErr(err)
	}
	res, err := a.Absorb(ctx, repo, app.AbsorbOptions{Staging: staging, DryRun: in.DryRun, Force: true})
	if err != nil && res.Applied {
		// The commits were rewritten and the restack above them hit a
		// conflict: keep both, as stack_sync does.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.AbsorbResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_reorder / stack_move / stack_init ----------------------------

type reorderInput struct {
	repoArg
	Order []string `json:"order,omitempty" jsonschema:"required: the new order of the current stack's branches, bottom to top; every branch once"`
}

func (s *Server) reorder(ctx context.Context, req *mcp.CallToolRequest, in reorderInput) (*mcp.CallToolResult, app.ReorderResult, error) {
	if len(in.Order) == 0 {
		return nil, app.ReorderResult{}, wrapErr(stack.New(stack.KindInvalidArgs, "order is required: the stack's branches, bottom to top"))
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.ReorderResult{}, wrapErr(err)
	}
	res, err := a.Reorder(ctx, repo, app.ReorderOptions{Order: in.Order})
	if err != nil && res.Changed && errors.Is(err, &stack.Error{Kind: stack.KindConflict}) {
		// The new order is recorded and the restack hit a conflict: keep
		// both, as stack_absorb does.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.ReorderResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type moveInput struct {
	repoArg
	Source string `json:"source,omitempty" jsonschema:"the branch to move (default: the current branch)"`
	Onto   string `json:"onto,omitempty" jsonschema:"required: where to put it: a trunk (starts a new stack) or the top branch of another stack"`
	Only   bool   `json:"only,omitempty" jsonschema:"move just this branch; the branches above it stay on its old parent"`
}

func (s *Server) move(ctx context.Context, req *mcp.CallToolRequest, in moveInput) (*mcp.CallToolResult, app.MoveResult, error) {
	if in.Onto == "" {
		return nil, app.MoveResult{}, wrapErr(stack.New(stack.KindInvalidArgs, "onto is required: a trunk or the top branch of another stack"))
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.MoveResult{}, wrapErr(err)
	}
	res, err := a.Move(ctx, repo, app.MoveOptions{Source: in.Source, Onto: in.Onto, Only: in.Only})
	if err != nil && len(res.Moved) > 0 && errors.Is(err, &stack.Error{Kind: stack.KindConflict}) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.MoveResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type foldInput struct {
	repoArg
	Keep bool `json:"keep,omitempty" jsonschema:"keep the current branch's name and pull request instead of the parent's"`
}

func (s *Server) fold(ctx context.Context, req *mcp.CallToolRequest, in foldInput) (*mcp.CallToolResult, app.FoldResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.FoldResult{}, wrapErr(err)
	}
	res, err := a.Fold(ctx, repo, app.FoldOptions{Keep: in.Keep})
	if err != nil {
		return nil, app.FoldResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type untrackInput struct {
	repoArg
	Branch string `json:"branch,omitempty" jsonschema:"the branch to untrack (default: the current branch)"`
	Only   bool   `json:"only,omitempty" jsonschema:"untrack just this branch; the branches above it move down onto its parent and are restacked"`
}

func (s *Server) untrack(ctx context.Context, req *mcp.CallToolRequest, in untrackInput) (*mcp.CallToolResult, app.UntrackResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.UntrackResult{}, wrapErr(err)
	}
	res, err := a.Untrack(ctx, repo, app.UntrackOptions{Branch: in.Branch, Only: in.Only})
	if err != nil {
		return nil, app.UntrackResult{}, wrapErr(err)
	}
	branches, err := json.Marshal(res.Untracked)
	if err != nil {
		return nil, app.UntrackResult{}, wrapErr(err)
	}
	res.NextSteps = []string{"call stack_init with branches: " + string(branches)}
	return nil, res, nil
}

type doctorInput struct {
	repoArg
	Fix bool `json:"fix,omitempty" jsonschema:"fix what can be fixed automatically (install or upgrade gh-stack, move stack files kept per worktree into the shared one, forget tracked branches that are gone), then check again"`
}

func (s *Server) doctor(ctx context.Context, req *mcp.CallToolRequest, in doctorInput) (*mcp.CallToolResult, app.DoctorResult, error) {
	o := app.DoctorOptions{Fix: in.Fix, Extra: s.opts.Doctors}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if se, ok := errors.AsType[*stack.Error](err); ok && se.Kind == stack.KindNotRepo && in.RepoPath == "" && s.opts.NewBareApp != nil {
		// Outside a repository the checks that don't need one still run.
		bare, berr := s.opts.NewBareApp(ctx)
		if berr != nil {
			return nil, app.DoctorResult{}, wrapErr(berr)
		}
		res, err := bare.Doctor(ctx, nil, o)
		if err != nil {
			return nil, app.DoctorResult{}, wrapErr(err)
		}
		return nil, res, nil
	}
	if err != nil {
		return nil, app.DoctorResult{}, wrapErr(err)
	}
	res, err := a.Doctor(ctx, &repo, o)
	if err != nil {
		return nil, app.DoctorResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type renameInput struct {
	repoArg
	Name  string `json:"name" jsonschema:"the current branch's new name, used as given"`
	Local bool   `json:"local,omitempty" jsonschema:"rename only in this repository, leaving the remote branch and its pull request under the old name"`
}

func (s *Server) rename(ctx context.Context, req *mcp.CallToolRequest, in renameInput) (*mcp.CallToolResult, app.RenameResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.RenameResult{}, wrapErr(err)
	}
	res, err := a.Rename(ctx, repo, app.RenameOptions{Name: in.Name, Local: in.Local})
	if err != nil {
		return nil, app.RenameResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type initInput struct {
	repoArg
	Branches []string `json:"branches,omitempty" jsonschema:"existing branches to track, bottom to top (default: the current branch)"`
	Base     string   `json:"base,omitempty" jsonschema:"the trunk (default: the repository's trunk)"`
}

func (s *Server) initStack(ctx context.Context, req *mcp.CallToolRequest, in initInput) (*mcp.CallToolResult, app.InitResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.InitResult{}, wrapErr(err)
	}
	res, err := a.Init(ctx, repo, app.InitOptions{Branches: in.Branches, Base: in.Base})
	if err != nil {
		return nil, app.InitResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_get ---------------------------------------------------------

type getInput struct {
	repoArg
	Target string `json:"target" jsonschema:"the pull request to get: its number (123 or #123), its URL or its branch name"`
}

func (s *Server) get(ctx context.Context, req *mcp.CallToolRequest, in getInput) (*mcp.CallToolResult, app.GetResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.GetResult{}, wrapErr(err)
	}
	res, err := a.Get(ctx, repo, app.GetOptions{Target: in.Target})
	if err != nil && res.Branch != "" && errors.Is(err, &stack.Error{Kind: stack.KindPartial}) {
		// Got, but not checked out or a branch the remote is ahead of
		// couldn't move: keep the result so checkedOut and notUpdated say
		// which.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.GetResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_pop ---------------------------------------------------------

type popInput struct{ repoArg }

func (s *Server) pop(ctx context.Context, req *mcp.CallToolRequest, in popInput) (*mcp.CallToolResult, app.PopResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.PopResult{}, wrapErr(err)
	}
	res, err := a.Pop(ctx, repo)
	if err != nil && errors.Is(err, &stack.Error{Kind: stack.KindConflict}) {
		// The branch is already out of the stack and the restack above it
		// hit a conflict: keep both, as stack_reorder does.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.PopResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_undo -----------------------------------------------------------

type undoInput struct {
	repoArg
	List  bool `json:"list,omitempty" jsonschema:"return the history, newest first, without changing anything"`
	Force bool `json:"force,omitempty" jsonschema:"undo even when branches moved since the command, throwing away what changed on them; only with the user's say so"`
}

func (s *Server) undo(ctx context.Context, req *mcp.CallToolRequest, in undoInput) (*mcp.CallToolResult, app.UndoResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.UndoResult{}, wrapErr(err)
	}
	res, err := a.Undo(ctx, repo, app.UndoOptions{List: in.List, Force: in.Force})
	if err != nil {
		return nil, app.UndoResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_continue / stack_abort ---------------------------------------

type continueInput struct {
	repoArg
	StageAll bool `json:"stage_all,omitempty" jsonschema:"git add -A before continuing"`
}

func (s *Server) cont(ctx context.Context, req *mcp.CallToolRequest, in continueInput) (*mcp.CallToolResult, app.RestackResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	res, err := a.Restack(ctx, repo, app.RestackOptions{Continue: true, StageAll: in.StageAll})
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	return nil, res, nil
}

type abortInput struct{ repoArg }

func (s *Server) abort(ctx context.Context, req *mcp.CallToolRequest, in abortInput) (*mcp.CallToolResult, app.RestackResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	res, err := a.Restack(ctx, repo, app.RestackOptions{Abort: true})
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_restack ------------------------------------------------------

type restackInput struct {
	repoArg
	Scope    string `json:"scope,omitempty" jsonschema:"all (default), upstack (this branch and above), downstack (this branch and below) or only (this branch)"`
	Branch   string `json:"branch,omitempty" jsonschema:"work the scope out from this branch instead of the current one; nothing is checked out"`
	Continue bool   `json:"continue,omitempty" jsonschema:"continue an interrupted restack after the conflicts were resolved and git added"`
	Abort    bool   `json:"abort,omitempty" jsonschema:"abort an interrupted restack and put every moved branch back"`
	StageAll bool   `json:"stage_all,omitempty" jsonschema:"with continue: git add -A first"`
}

func (s *Server) restack(ctx context.Context, req *mcp.CallToolRequest, in restackInput) (*mcp.CallToolResult, app.RestackResult, error) {
	var scope stack.Scope
	switch in.Scope {
	case "", "all":
		scope = stack.ScopeAll
	case "upstack":
		scope = stack.ScopeUpstack
	case "downstack":
		scope = stack.ScopeDownstack
	case "only":
		scope = stack.ScopeOnly
	default:
		return nil, app.RestackResult{}, wrapErr(stack.Newf(stack.KindInvalidArgs, "scope must be all, upstack, downstack or only, got %q", in.Scope))
	}
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	res, err := a.Restack(ctx, repo, app.RestackOptions{Scope: scope, Branch: in.Branch, Continue: in.Continue, Abort: in.Abort, StageAll: in.StageAll})
	if err != nil {
		return nil, app.RestackResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_navigate -----------------------------------------------------

type navigateInput struct {
	repoArg
	Direction string `json:"direction,omitempty" jsonschema:"up, down, top or bottom (ignored when branch is given)"`
	Steps     int    `json:"steps,omitempty" jsonschema:"levels to move for up/down (default 1)"`
	Branch    string `json:"branch,omitempty" jsonschema:"check out this branch directly"`
}

type navigateOutput struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Moved   int    `json:"moved"`
	Clamped bool   `json:"clamped" jsonschema:"true when the request hit the end of the stack"`
	Message string `json:"message,omitempty"`
}

func (s *Server) navigate(ctx context.Context, req *mcp.CallToolRequest, in navigateInput) (*mcp.CallToolResult, navigateOutput, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, navigateOutput{}, wrapErr(err)
	}
	from, err := s.opts.Git.CurrentBranch(ctx, repo)
	if err != nil {
		from = ""
	}
	if in.Branch != "" {
		if err := a.Checkout(ctx, repo, in.Branch); err != nil {
			return nil, navigateOutput{}, wrapErr(err)
		}
		return nil, navigateOutput{From: from, To: in.Branch, Moved: 1}, nil
	}
	var dir stack.Direction
	switch in.Direction {
	case "up":
		dir = stack.Up
	case "down":
		dir = stack.Down
	case "top":
		dir = stack.Top
	case "bottom":
		dir = stack.Bottom
	default:
		return nil, navigateOutput{}, wrapErr(stack.Newf(stack.KindInvalidArgs, "direction must be up, down, top or bottom (or pass branch), got %q", in.Direction))
	}
	res, err := a.Navigate(ctx, repo, stack.NavRequest{From: from, Dir: dir, Steps: in.Steps})
	if err != nil {
		return nil, navigateOutput{}, wrapErr(err)
	}
	return nil, navigateOutput{From: from, To: res.Target, Moved: res.Moved, Clamped: res.Clamped, Message: res.Message}, nil
}

// --- stack_submit -------------------------------------------------------

type submitInput struct {
	repoArg
	Publish      bool                  `json:"publish,omitempty" jsonschema:"create new pull requests ready for review (the default unless git config stack.submit.default says draft) and, on a whole-stack submit, mark the stack's existing drafts ready; without it existing drafts stay drafts"`
	Draft        bool                  `json:"draft,omitempty" jsonschema:"create new pull requests as drafts"`
	DryRun       bool                  `json:"dry_run,omitempty" jsonschema:"report what would be submitted without pushing"`
	PullRequests map[string]app.PRText `json:"pull_requests,omitempty" jsonschema:"title and body per branch name; write these yourself for every branch that has no PR yet (see stack_view)"`
	UseAI        bool                  `json:"use_ai,omitempty" jsonschema:"let git-stack's own AI draft missing titles and bodies (opt-in)"`
	Force        bool                  `json:"force,omitempty" jsonschema:"push even when a branch has commits on the remote that aren't in the local branch, overwriting them; only with the user's say so"`
	Down         bool                  `json:"down,omitempty" jsonschema:"only submit the current branch and the ones below it; the ones above are left alone"`
	Branch       string                `json:"branch,omitempty" jsonschema:"only submit this branch and the ones below it, whichever branch is current"`
}

func (s *Server) submit(ctx context.Context, req *mcp.CallToolRequest, in submitInput) (*mcp.CallToolResult, app.SubmitResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.SubmitResult{}, wrapErr(err)
	}
	res, err := a.Submit(ctx, repo, app.SubmitOptions{
		Publish: in.Publish, Draft: in.Draft, NoEdit: true, DryRun: in.DryRun, UseAI: in.UseAI, Texts: in.PullRequests, Force: in.Force,
		Down: in.Down, Branch: in.Branch,
	})
	if err != nil && res.Sync != nil {
		// The sync before the submit ran, or failed part way: what it did is
		// in the result, so the agent sees what moved.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.SubmitResult{}, wrapErr(err)
	}
	if !in.DryRun && !in.UseAI {
		for _, pr := range res.PullRequests {
			if pr.Created && !pr.TextUpdated {
				res.Notices = append(res.Notices, fmt.Sprintf("%s: PR #%d was created with an auto-generated title; pass pull_requests[%q] to set a title and body", pr.Branch, pr.Number, pr.Branch))
			}
		}
	}
	return nil, res, nil
}

// --- stack_sync ---------------------------------------------------------

type syncInput struct {
	repoArg
	Prune     bool `json:"prune,omitempty" jsonschema:"delete merged or closed branches even when git config stack.sync.prune is ask or never (the default policy, always, deletes them anyway)"`
	Force     bool `json:"force,omitempty" jsonschema:"reset a trunk that has diverged from the remote, and delete merged or closed branches as prune does"`
	NoRestack bool `json:"no_restack,omitempty" jsonschema:"skip restacking"`
}

func (s *Server) sync(ctx context.Context, req *mcp.CallToolRequest, in syncInput) (*mcp.CallToolResult, app.SyncResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.SyncResult{}, wrapErr(err)
	}
	res, err := a.Sync(ctx, repo, app.SyncOptions{DeleteAll: in.Prune, Force: in.Force, NoRestack: in.NoRestack})
	if _, ok := errors.AsType[*stack.Error](err); ok {
		// The SDK drops the typed output when the handler returns an error,
		// and a conflict comes after everything else ran: keep both.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, res, wrapErr(err)
	}
	return nil, res, nil
}

// --- stack_merge --------------------------------------------------------

type mergeInput struct {
	repoArg
	Branch string `json:"branch,omitempty" jsonschema:"the highest branch to merge; every branch below it in the stack goes too (default: the current branch)"`
	Method string `json:"method,omitempty" jsonschema:"merge, squash or rebase; default: git config stack.merge.method, else the repository's default"`
	NoSync bool   `json:"no_sync,omitempty" jsonschema:"skip the sync that normally follows (deleting merged branches, restacking the rest)"`
	Force  bool   `json:"force,omitempty" jsonschema:"merge even when a pull request has a check that failed or is still running; GitHub's required checks still apply. Fix the checks or wait for them instead, and only pass this with the user's say so"`
}

func (s *Server) merge(ctx context.Context, req *mcp.CallToolRequest, in mergeInput) (*mcp.CallToolResult, app.MergeResult, error) {
	repo, a, err := s.appFor(ctx, req, in.RepoPath)
	if err != nil {
		return nil, app.MergeResult{}, wrapErr(err)
	}
	var method forge.MergeMethod
	switch in.Method {
	case "":
	case "merge", "squash", "rebase":
		method = forge.MergeMethod(in.Method)
	default:
		return nil, app.MergeResult{}, wrapErr(stack.Newf(stack.KindInvalidArgs, "method %q is not one of merge, squash, rebase", in.Method))
	}
	res, err := a.Merge(ctx, repo, app.MergeOptions{Branch: in.Branch, Method: method, NoSync: in.NoSync, Force: in.Force})
	if err != nil && res.Status != "" {
		// The merge landed and the sync afterwards hit a conflict: keep both.
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: wrapErr(err).Error()}}}, res, nil
	}
	if err != nil {
		return nil, app.MergeResult{}, wrapErr(err)
	}
	return nil, res, nil
}

// --- helpers ------------------------------------------------------------

func (s *Server) appFor(ctx context.Context, req *mcp.CallToolRequest, repoPath string) (git.Repo, *app.App, error) {
	repo, err := s.repo(ctx, req, repoPath)
	if err != nil {
		return git.Repo{}, nil, err
	}
	a, err := s.opts.NewApp(ctx, repo)
	if err != nil {
		return git.Repo{}, nil, err
	}
	return repo, a, nil
}

func parseStaging(s string) (app.StagingMode, error) {
	switch s {
	case "", "none":
		return app.StageNone, nil
	case "all":
		return app.StageAll, nil
	case "update":
		return app.StageUpdate, nil
	default:
		return app.StageNone, stack.Newf(stack.KindInvalidArgs, "staging must be all, update or none, got %q", s)
	}
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_view",
		Title:       "View stacks",
		Description: "Show every stack in the repository as a tree: trunks, branches with their parent, pull request number/state/URL/title, each branch's own commits (newest first, at most 10), whether each branch needs a restack, the current branch and (optionally) untracked branches. Read-only; may refresh PR state from GitHub.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolp(true), IdempotentHint: true},
	}, s.view)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_create",
		Title:       "Create a stacked branch",
		Description: "Create a new branch on top of the current branch, commit staged changes with the given message, and register it in the stack. From the trunk this starts a new stack. Fails with not_at_top when the current branch is not the top of its stack, unless insert is true: then the branch goes in right above the current one and the branches above are restacked onto it (a conflict comes back as code conflict with the result alongside; stack_continue finishes it, stack_abort puts those branches back and keeps the new branch), and the next stack_submit regroups the stack on GitHub. If the commit fails (signing_failed, a hook) the branch is removed again and the changes stay staged, so fix the cause and call it again; should removing it fail too, next_steps says what was left behind and how to commit on it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.create)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_modify",
		Title:       "Amend the current branch and restack",
		Description: "Amend the current branch's commit (or add a new commit with mode: commit) with the staged changes, then rebase every branch above it. On conflicts returns code conflict with the files; resolve, git add, then call again with continue: true.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.modify)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_absorb",
		Title:       "Absorb staged changes into the stack's commits",
		Description: "Fold each staged hunk into the commit of the current stack that last changed those lines (the current branch's commits and the branches below it, never trunk or a merged branch), rewrite those commits and everything above them keeping messages and authors, then restack the branches above the current one. The result's plan says where every hunk went; hunks no commit touched, new files and deleted files stay staged. Pass dry_run to see the plan without changing anything. Refuses with invalid_args when a branch below needs restacking first. On a conflict in the restack afterwards the commits are already rewritten and the result comes back with code conflict; resolve, git add, then stack_continue.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.absorb)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_reorder",
		Title:       "Reorder the current stack's branches",
		Description: "Change the order of the current stack's branches (order lists them bottom to top, every branch once) and restack them; nothing is checked out. A conflict comes back as code conflict with the result alongside; finish with stack_continue or undo with stack_abort, which also puts the old order back. A branch checked out with uncommitted changes in another worktree refuses the whole call with nothing changed. The next stack_submit dissolves the stale GitHub stack and creates it again in the new order.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.reorder)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_move",
		Title:       "Move a branch onto another stack",
		Description: "Move a branch (and, unless only is true, everything above it) onto the top of another stack, or onto a trunk as a new stack, then restack. A branch can't be moved within its own stack (use stack_reorder) or under another stack's branch. Conflicts and undo work as for stack_reorder.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.move)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_fold",
		Title:       "Fold the current branch into its parent",
		Description: "Merge the current branch into the branch below it: one branch, one pull request, both sets of commits. The parent survives and is checked out (local changes come along); with keep: true the current branch survives and takes the parent's place. Nothing is rebased or pushed. The pull request of the branch that went is closed at the next stack_submit (closing in the result). Refuses with invalid_args on a stack's bottom branch, when the branch isn't on its parent yet (stack_restack first) or when the parent is checked out in another worktree.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.fold)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_untrack",
		Title:       "Stop tracking a branch",
		Description: "Take a branch (default the current one) and every branch above it out of its stack; a stack is a single line, so it can't keep a gap. No commit, ref or checkout changes, and a stack left empty goes away. With only: true just that branch is untracked and the branches above it are restacked onto its parent, dropping its commits; conflicts and undo work as for stack_reorder. Pull requests stay open; a stack GitHub knows is regrouped at the next stack_submit. next_steps says how to track the branches again. Refuses with invalid_args on a trunk or when a branch in the stack has merged (stack_sync first), and not_in_stack on an untracked branch.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.untrack)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_doctor",
		Title:       "Check git-stack's setup",
		Description: "Check that git-stack has what it needs and that the repository's stacks are in good shape: git and its version, gh and its login, the gh-stack extension and its version (v0.3.0 or later), gh stack's stack file (stacks still kept per worktree by gh-stack 0.2 make gh stack fail with state_migration), an interrupted restack, tracked branches that are gone and empty branches under others. Each check has a status (ok, warn, fail, skipped, fixed), a summary, details, next_steps and, when it can put it right itself, fix; checks that hang off a failing one are skipped. With fix: true it runs those fixes and checks again (fix_error says why one didn't work). Without repo_path and outside a repository only the checks that need no repository run. git-stack's own aliases and release are checked too, but updating git-stack is left to the user (git stack update). Call it when a tool fails with not_installed or state_migration.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), OpenWorldHint: boolp(true)},
	}, s.doctor)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_rename",
		Title:       "Rename the current branch",
		Description: "Give the current branch a new name, keeping its place in the stack, its commits and its base; nothing is rebased or pushed. A branch that has been pushed is renamed on GitHub first (remote in the result), which keeps its pull request attached and retargets pull requests based on it; if GitHub refuses, nothing changes. With local: true only this repository changes and the pull request stays on the old name (a notice says so). Refuses with invalid_args on a trunk or a name already taken here or on the remote, and not_in_stack on an untracked branch.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(true)},
	}, s.rename)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_init",
		Title:       "Track existing branches as a stack",
		Description: "Track existing branches as a new stack on a trunk, bottom to top; nothing is committed, rebased or checked out. The result's needsRestack lists branches that aren't on their parent; stack_restack fixes them.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.initStack)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_get",
		Title:       "Get a pull request and its stack",
		Description: "Pull a pull request down from GitHub and check out its branch, by number, URL or branch name (target). A pull request in a stack on GitHub brings the whole stack; one that isn't comes with the open pull requests it is based on, tracked as a new stack on the first base with none (source says which: stack, prs, or local for a stack already tracked here, which is only brought up to date). Missing branches are created from the remote (created), ones the remote is ahead of are fast forwarded (updated) and diverged ones are left alone (behind); nothing is rebased or pushed. Code partial means the stack was got but either its branch couldn't be checked out (checkedOut is false; next_steps say why) or a branch in notUpdated couldn't be moved; undo still covers it. A URL for another repository is refused with invalid_args. Refuses with unsupported for a pull request from a fork or one based on a branch already in another local stack, and invalid_args for one that is merged, closed or doesn't exist.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), OpenWorldHint: boolp(true)},
	}, s.get)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_pop",
		Title:       "Pop the current branch out of its stack",
		Description: "Delete the current branch and take it out of its stack, leaving its changes staged on its parent (like git reset --soft onto the parent); the branches above are restacked onto the parent first. Refuses with invalid_args when tracked files have changes (untracked files are fine), when the branch isn't on its parent (stack_restack first) or when the parent is checked out in another worktree. A conflict comes back as code conflict with the result alongside; stack_continue finishes the restack and then the pop, stack_abort leaves everything as it was. The branch's open pull request is closed by the next stack_submit.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.pop)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_restack",
		Title:       "Restack",
		Description: "Rebase the stack's branches onto their parents locally (no fetch), including the bottom branch onto the local trunk. Scopes: all, upstack, downstack, only; branch selects where the scope starts. Only checks out a branch when a conflict needs a git rebase. On conflicts returns code conflict with the files; resolve, git add (or stage_all), then call stack_continue, or stack_abort to put the moved branches back. continue and abort also work on this tool.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.restack)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_continue",
		Title:       "Continue an interrupted restack",
		Description: "After a conflict from stack_restack or stack_modify: once the files are resolved and git added (or with stage_all), finish that branch's rebase and restack whatever was left above it. Returns the branches moved; after stack_pop, popped names the branch it then finished popping.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.cont)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_abort",
		Title:       "Abort an interrupted restack",
		Description: "Give up the rebase a restack or modify stopped on and put back every branch the operation had already moved.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.abort)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_undo",
		Title:       "Undo the last git-stack command",
		Description: "Undo the newest git-stack command run in this worktree that changed local state (create, modify, absorb, restack, reorder, move, fold, pop, untrack, init, sync, a local rename): branches, metadata and the checkout go back to how they were before it; call again to step further back, up to 20. After create, modify or absorb the changes they committed come back staged (staged: true); otherwise local changes are kept. list: true returns the history, newest first, with what each would put back, and changes nothing. It refuses (invalid_args) when nothing is left to undo (a successful stack_submit or stack_merge clears the history), when a branch moved since the command (force: true throws that away, only with the user's say so; uncommitted changes always stay) or when local changes are in the way, with nothing changed; and with rebase_active during a restack. It never touches GitHub.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(false)},
	}, s.undo)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_navigate",
		Title:       "Navigate the stack",
		Description: "Check out another branch of the stack: direction up/down/top/bottom with optional steps (down from the bottom branch lands on the trunk), or branch to check out a branch directly.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(false), IdempotentHint: true, OpenWorldHint: boolp(false)},
	}, s.navigate)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_submit",
		Title:       "Submit the stack",
		Description: "Push every branch of the current stack and create or update chained pull requests on GitHub; with down (or branch) only the current (or named) branch and the ones below it. New PRs are ready for review unless draft is true (or git config stack.submit.default says draft). Supply pull_requests {branch: {title, body}} for branches without a PR; use dry_run to see the plan first. When a pull request of the stack has merged since the last sync it runs stack_sync first, so the merged branch goes and the ones above are restacked onto trunk before anything is pushed (merged names those branches, sync says what the sync did; a dry run only names them). Refuses with invalid_args when a branch has commits on the remote that aren't local (someone else pushed); pull them in, or pass force only if the user agrees to overwrite them.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(true)},
	}, s.submit)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_merge",
		Title:       "Merge the stack",
		Description: "Merge the pull requests of the current stack up to and including branch (default: the current branch) into trunk, all or nothing, then sync so merged branches are deleted and the rest restacked. Every PR in the way must be open and ready for review; publish drafts with stack_submit and publish: true first. Nothing is merged while any of them has a check that failed (code checks_failing) or is still running (code checks_pending); the error's checks field lists each PR's failing and pending check names. Fix the failures and push with stack_submit, or wait and call again; pass force only with the user's say so. If the checks can't be read the merge goes ahead with a notice. method is merge, squash or rebase.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(true)},
	}, s.merge)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "stack_sync",
		Title:       "Sync the stack",
		Description: "Fetch from the remote, fast forward trunk, delete branches whose pull requests merged or closed (per stack.sync.prune, always by default; prune forces it), fast forward branches that moved on the remote, and restack every stack without checking anything out. Nothing is pushed; stack_submit pushes.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolp(true), OpenWorldHint: boolp(true)},
	}, s.sync)
}
