package app_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/DomBlack/git-stack/pkg/app"
	"github.com/DomBlack/git-stack/pkg/forge"
	"github.com/DomBlack/git-stack/pkg/git"
	"github.com/DomBlack/git-stack/pkg/git/gittest"
	"github.com/DomBlack/git-stack/pkg/stack"
)

// branches lists the merged branches as "a,b".
func branches(res app.MergeResult) string {
	names := make([]string, len(res.PullRequests))
	for i, pr := range res.PullRequests {
		names[i] = pr.Branch
	}
	return strings.Join(names, ",")
}

// mergeFixture is the sync fixture (main -> a -> b, on b) with open PRs for
// both branches.
func mergeFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixture(t)
	f.forge.prs = append(f.forge.prs, forge.PullRequest{Number: 8, Head: "b", Base: "a", State: forge.StateOpen, URL: "u/b"})
	return f
}

func (f *syncFixture) merge(t *testing.T, o app.MergeOptions) (app.MergeResult, error) {
	t.Helper()
	return app.New(f.deps).Merge(context.Background(), f.repo, o)
}

func TestMergeUpToTheCurrentBranch(t *testing.T) {
	f := mergeFixture(t)
	f.deps.Config.MergeMethod = "rebase"
	res, err := f.merge(t, app.MergeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if branches(res) != "a,b" || res.PullRequests[1].Number != 8 || res.PullRequests[1].URL != "u/b" || res.Trunk != "main" {
		t.Errorf("result = %+v", res)
	}
	if res.Status != forge.MergeMerged || res.SHA != "feedface" {
		t.Errorf("status = %s %s", res.Status, res.SHA)
	}
	// One call to the forge, for the top PR, with the configured method.
	if len(f.forge.merges) != 1 || f.forge.merges[0] != (mergeCall{8, forge.MergeRebase}) {
		t.Errorf("forge calls = %+v", f.forge.merges)
	}
	if res.Sync == nil {
		t.Error("a sync should follow the merge")
	}
}

func TestMergeUpToALowerBranchWithoutSync(t *testing.T) {
	f := mergeFixture(t)
	res, err := f.merge(t, app.MergeOptions{Branch: "a", Method: forge.MergeSquash, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if branches(res) != "a" || res.Sync != nil {
		t.Errorf("result = %+v", res)
	}
	if len(f.forge.merges) != 1 || f.forge.merges[0] != (mergeCall{7, forge.MergeSquash}) {
		t.Errorf("forge calls = %+v", f.forge.merges)
	}
}

func TestMergeRefusals(t *testing.T) {
	kind := func(err error) stack.Kind {
		var se *stack.Error
		if errors.As(err, &se) {
			return se.Kind
		}
		return -1
	}

	f := mergeFixture(t)
	f.forge.prs[0].State = forge.StateDraft
	_, err := f.merge(t, app.MergeOptions{})
	if kind(err) != stack.KindInvalidArgs || !strings.Contains(err.Error(), "draft") || len(f.forge.merges) != 0 {
		t.Errorf("draft below: %v (merges %v)", err, f.forge.merges)
	}

	f = mergeFixture(t)
	f.forge.prs = f.forge.prs[:1] // b has no PR
	_, err = f.merge(t, app.MergeOptions{})
	if kind(err) != stack.KindInvalidArgs || !strings.Contains(err.Error(), "no pull request") {
		t.Errorf("missing PR: %v", err)
	}

	f = mergeFixture(t)
	gittest.Run(t, f.dir, "switch", "-q", "main")
	_, err = f.merge(t, app.MergeOptions{})
	if kind(err) != stack.KindNotInStack {
		t.Errorf("from trunk: %v", err)
	}

	f = mergeFixture(t)
	f.forge.prs[1].State = forge.StateMerged
	_, err = f.merge(t, app.MergeOptions{})
	if kind(err) != stack.KindInvalidArgs || !strings.Contains(err.Error(), "already merged") {
		t.Errorf("already merged: %v", err)
	}

	// A merged PR lower down is skipped, not an error.
	f = mergeFixture(t)
	f.forge.prs[0].State = forge.StateMerged
	res, err := f.merge(t, app.MergeOptions{NoSync: true})
	if err != nil || branches(res) != "b" {
		t.Errorf("merged below: %+v %v", res, err)
	}

	f = mergeFixture(t)
	f.forge.mergeErr = stack.New(stack.KindAPIFailure, "GitHub refused to merge the stack: checks failing")
	_, err = f.merge(t, app.MergeOptions{})
	if kind(err) != stack.KindAPIFailure {
		t.Errorf("forge refusal should pass through: %v", err)
	}
}

func TestMergeChecks(t *testing.T) {
	// withSteps records what each progress step returned, so a refusal can
	// be seen to come from inside the merge step.
	withSteps := func(f *syncFixture) *[]error {
		var errs []error
		f.deps.Progress = func(ctx context.Context, _ app.Phase, _ string, fn func(context.Context) error) error {
			err := fn(ctx)
			errs = append(errs, err)
			return err
		}
		return &errs
	}

	t.Run("failing refuses", func(t *testing.T) {
		f := mergeFixture(t)
		steps := withSteps(f)
		f.forge.checks = map[int]forge.CheckSummary{
			7: {Failing: []string{"lint", "test (ubuntu-latest)"}},
			8: {Pending: []string{"build"}},
		}
		_, err := f.merge(t, app.MergeOptions{})
		se, ok := errors.AsType[*stack.Error](err)
		if !ok || se.Kind != stack.KindChecksFailing || se.Msg != "1 pull request has failing checks; nothing was merged" {
			t.Fatalf("err = %v", err)
		}
		want := []stack.PRChecks{
			{Number: 7, Branch: "a", Failing: []string{"lint", "test (ubuntu-latest)"}},
			{Number: 8, Branch: "b", Pending: []string{"build"}},
		}
		if !reflect.DeepEqual(se.Checks, want) {
			t.Errorf("checks = %+v", se.Checks)
		}
		if len(se.NextSteps) != 1 || !strings.Contains(se.NextSteps[0], "git stack merge --force") {
			t.Errorf("steps = %q", se.NextSteps)
		}
		if len(f.forge.merges) != 0 {
			t.Errorf("nothing should be merged: %v", f.forge.merges)
		}
		if len(f.forge.checked) != 1 || !slices.Equal(f.forge.checked[0], []int{7, 8}) {
			t.Errorf("checks asked for %v, want one call for [7 8]", f.forge.checked)
		}
		if len(*steps) != 1 || !errors.Is((*steps)[0], err) {
			t.Errorf("the refusal should end the merge step: %v", *steps)
		}
	})

	t.Run("pending refuses", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.checks = map[int]forge.CheckSummary{8: {Pending: []string{"build", "test"}}}
		_, err := f.merge(t, app.MergeOptions{})
		se, ok := errors.AsType[*stack.Error](err)
		if !ok || se.Kind != stack.KindChecksPending || se.Msg != "1 pull request still has checks running; nothing was merged" {
			t.Fatalf("err = %v", err)
		}
		if len(se.Checks) != 1 || se.Checks[0].Number != 8 || !strings.Contains(se.NextSteps[0], "wait") {
			t.Errorf("error = %+v", se)
		}
		if len(f.forge.merges) != 0 {
			t.Errorf("nothing should be merged: %v", f.forge.merges)
		}
	})

	t.Run("several pending", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.checks = map[int]forge.CheckSummary{7: {Pending: []string{"a"}}, 8: {Pending: []string{"b"}}}
		_, err := f.merge(t, app.MergeOptions{})
		if err == nil || err.Error() != "2 pull requests still have checks running; nothing was merged" {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("clean merges", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.checks = map[int]forge.CheckSummary{7: {}} // 8 has no checks at all
		res, err := f.merge(t, app.MergeOptions{NoSync: true})
		if err != nil || res.Status != forge.MergeMerged || len(res.Notices) != 0 {
			t.Fatalf("merge = %+v, %v", res, err)
		}
		if len(f.forge.merges) != 1 {
			t.Errorf("merges = %v", f.forge.merges)
		}
	})

	t.Run("already merged PRs aren't checked", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.prs[0].State = forge.StateMerged
		if _, err := f.merge(t, app.MergeOptions{NoSync: true}); err != nil {
			t.Fatal(err)
		}
		if len(f.forge.checked) != 1 || !slices.Equal(f.forge.checked[0], []int{8}) {
			t.Errorf("checked %v, want [[8]]", f.forge.checked)
		}
	})

	t.Run("force skips the checks", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.checks = map[int]forge.CheckSummary{7: {Failing: []string{"lint"}}}
		res, err := f.merge(t, app.MergeOptions{NoSync: true, Force: true})
		if err != nil || res.Status != forge.MergeMerged {
			t.Fatalf("merge = %+v, %v", res, err)
		}
		if len(f.forge.checked) != 0 || len(f.forge.merges) != 1 {
			t.Errorf("checked %v, merged %v", f.forge.checked, f.forge.merges)
		}
	})

	t.Run("an unreadable rollup doesn't block", func(t *testing.T) {
		f := mergeFixture(t)
		f.forge.checksErr = stack.New(stack.KindAPIFailure, "GitHub request failed").WithDetail("gh: HTTP 502: Bad Gateway")
		res, err := f.merge(t, app.MergeOptions{NoSync: true})
		if err != nil || res.Status != forge.MergeMerged || len(f.forge.merges) != 1 {
			t.Fatalf("merge = %+v, %v", res, err)
		}
		if len(res.Notices) != 1 || !strings.Contains(res.Notices[0], "couldn't verify") || !strings.Contains(res.Notices[0], "(HTTP 502: Bad Gateway)") {
			t.Errorf("notices = %q", res.Notices)
		}
	})
}

// boundedForge simulates a PR older than the repository-wide listing window.
type boundedForge struct {
	forge.Forge
	omitted int
	openErr func(string) error
}

func (f boundedForge) ListPRs(ctx context.Context, repo git.Repo) ([]forge.PullRequest, error) {
	prs, err := f.Forge.ListPRs(ctx, repo)
	return slices.DeleteFunc(slices.Clone(prs), func(pr forge.PullRequest) bool { return pr.Number == f.omitted }), err
}

func (f boundedForge) OpenPRFor(ctx context.Context, repo git.Repo, head string) (forge.PullRequest, bool, error) {
	if f.openErr != nil {
		if err := f.openErr(head); err != nil {
			return forge.PullRequest{}, false, err
		}
	}
	return f.Forge.OpenPRFor(ctx, repo, head)
}

func TestMergeFindsOpenPRMissingFromSnapshot(t *testing.T) {
	f := mergeFixture(t)
	f.deps.Forge = boundedForge{Forge: f.forge, omitted: 8}
	res, err := f.merge(t, app.MergeOptions{NoSync: true})
	if err != nil || branches(res) != "a,b" || res.PullRequests[1].Number != 8 {
		t.Fatalf("merge = %+v, %v", res, err)
	}
}

func TestSubmitPlanFindsOpenPRMissingFromSnapshot(t *testing.T) {
	deps, sf, fg, repo, _ := submitFixture(t)
	fg.prs = append(fg.prs, forge.PullRequest{Number: 8, Head: "b", Base: "a", State: forge.StateOpen})
	deps.Forge = boundedForge{Forge: fg, omitted: 8}
	res, err := app.New(deps).Submit(context.Background(), repo, app.SubmitOptions{DryRun: true})
	if err != nil || len(res.PullRequests) != 2 || res.PullRequests[1].Number != 8 || res.PullRequests[1].WouldCreate || len(sf.opts) != 0 {
		t.Fatalf("plan = %+v, %v", res, err)
	}
}

func TestMergeChecksPRStateOutsideSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   forge.State
		omitted int
		want    string
	}{
		{"older draft", forge.StateDraft, 8, "still a draft"},
		{"no open PR", forge.StateClosed, 0, "was closed"},
		{"older open PR beats newer closed PR", forge.StateOpen, 8, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mergeFixture(t)
			f.forge.prs[1].State = tc.state
			if tc.want == "" {
				f.forge.prs = append(f.forge.prs, forge.PullRequest{Number: 9, Head: "b", State: forge.StateClosed})
			}
			f.deps.Forge = boundedForge{Forge: f.forge, omitted: tc.omitted}
			_, err := f.merge(t, app.MergeOptions{NoSync: true})
			if tc.want == "" {
				if err != nil || len(f.forge.merges) != 1 || f.forge.merges[0].number != 8 {
					t.Fatalf("merge calls %v; error %v", f.forge.merges, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || len(f.forge.merges) != 0 {
				t.Fatalf("merge calls %v; error %v", f.forge.merges, err)
			}
		})
	}
}

func TestLookupFailureStopsMergeOrSubmit(t *testing.T) {
	failure := stack.New(stack.KindAPIFailure, "lookup unavailable")
	fail := func(string) error { return failure }
	f := mergeFixture(t)
	f.deps.Forge = boundedForge{Forge: f.forge, omitted: 8, openErr: fail}
	_, err := f.merge(t, app.MergeOptions{NoSync: true})
	if !errors.Is(err, failure) || len(f.forge.merges) != 0 {
		t.Fatalf("merge calls %v; error %v", f.forge.merges, err)
	}
	deps, sf, fg, repo, _ := submitFixture(t)
	deps.Forge = boundedForge{Forge: fg, omitted: 7, openErr: fail}
	_, err = app.New(deps).Submit(context.Background(), repo, app.SubmitOptions{})
	if !errors.Is(err, failure) || len(sf.opts) != 0 {
		t.Fatalf("submit calls %v; error %v", sf.opts, err)
	}
}

func TestSubmitDoesNotLookUpBranchesAboveTarget(t *testing.T) {
	deps, _, fg, repo, _ := submitFixture(t)
	deps.Forge = boundedForge{Forge: fg, omitted: 7}
	_, err := app.New(deps).Submit(context.Background(), repo, app.SubmitOptions{Branch: "a", DryRun: true})
	if err != nil || !slices.Equal(fg.heads, []string{"a"}) {
		t.Fatalf("exact-head lookups = %v; error = %v", fg.heads, err)
	}
}

func TestSubmitRecoversOlderOpenPRBeforeAndAfterPush(t *testing.T) {
	for _, failAfter := range []bool{false, true} {
		deps, sf, fg, repo, _ := submitFixture(t)
		deps.Forge = boundedForge{Forge: fg, omitted: 7, openErr: func(string) error {
			if failAfter && len(sf.opts) > 0 {
				return errors.New("lookup unavailable after push")
			}
			return nil
		}}
		// With no AI configured, a mistaken attempt to draft a title for a would fail.
		res, err := app.New(deps).Submit(context.Background(), repo, app.SubmitOptions{
			UseAI: true, Texts: map[string]app.PRText{"b": {Title: "new PR"}},
		})
		if err != nil || len(sf.opts) != 1 || len(fg.prs) != 2 || len(res.PullRequests) != 2 {
			t.Fatalf("submit = %+v, %v; forge PRs = %v", res, err, fg.prs)
		}
		if res.PullRequests[0].Number != 7 || res.PullRequests[0].Created || res.PullRequests[0].WouldCreate || res.PullRequests[0].TextUpdated || !res.PullRequests[1].Created {
			t.Fatalf("PR results = %+v", res.PullRequests)
		}
		if !failAfter && !slices.Equal(fg.heads, []string{"a", "b", "a"}) {
			t.Fatalf("exact-head lookups = %v", fg.heads)
		}
		if noticed := strings.Contains(strings.Join(res.Notices, "\n"), "lookup unavailable after push"); noticed != failAfter {
			t.Fatalf("notices = %v; lookup failure = %v", res.Notices, failAfter)
		}
	}
}
