package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// mergeSetup creates alice/demo with a branch base (pushed from the default
// branch) and a pull request #1 from feat into base.
func mergeSetup(t *testing.T, f *fakeGitHub, base string) (clone string, rp *fakeRepo) {
	t.Helper()
	clone = setupClone(t, f, "demo")
	rp = f.repo("alice", "demo")
	if base != rp.defaultBranch {
		pushBranch(t, clone, base)
	}
	pushBranch(t, clone, "feat")
	out, errOut, code := f.run(clone, nil, "pr", "create", "--title", "Feat", "--base", base)
	expectCode(t, 0, out, errOut, code, "pr create")
	return clone, rp
}

// expectNotMerged checks that nothing was merged: no merge request reached
// GitHub, the pull request is unmerged, and the base branch did not move.
func expectNotMerged(t *testing.T, f *fakeGitHub, rp *fakeRepo, baseBefore string) {
	t.Helper()
	pr := rp.pulls[0]
	if f.sawRequest("PUT /repos/alice/demo/pulls/1/merge") {
		t.Error("a merge request reached GitHub")
	}
	if pr.Merged {
		t.Error("pull request was merged")
	}
	if got := f.refSHA("alice", "demo", pr.Base); got != baseBefore {
		t.Errorf("base branch %s moved from %s to %s", pr.Base, baseBefore, got)
	}
}

func TestPRMergeIntoUnprotectedBase(t *testing.T) {
	f := newFakeGitHub(t)
	clone, rp := mergeSetup(t, f, "stack/base")
	baseBefore := f.refSHA("alice", "demo", "stack/base")

	// Without a number, the current branch's pull request is merged.
	out, errOut, code := f.run(clone, nil, "pr", "merge", "--json")
	expectCode(t, 0, out, errOut, code, "pr merge")
	var res mergeResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("bad JSON %q: %v", out, err)
	}
	if res.Number != 1 || res.Base != "stack/base" || res.Method != "rebase" || !res.Merged || res.SHA == "" {
		t.Errorf("unexpected result: %+v", res)
	}
	pr := rp.pulls[0]
	if !pr.Merged || pr.MergeMethod != "rebase" {
		t.Errorf("pull request not merged by rebase: %+v", pr)
	}
	after := f.refSHA("alice", "demo", "stack/base")
	if after == baseBefore || after != res.SHA {
		t.Errorf("base branch is %s, want the merge commit %s (was %s)", after, res.SHA, baseBefore)
	}
	if _, err := gitCmd(f.bare("alice", "demo"), "cat-file", "-e", "stack/base:feat.txt"); err != nil {
		t.Errorf("the pull request's change is not on the base branch: %v", err)
	}
	if f.refSHA("alice", "demo", "main") == after {
		t.Error("the default branch moved")
	}
}

func TestPRMergeRefusesProtectedBases(t *testing.T) {
	for _, tc := range []struct {
		name, defaultBranch, base, want string
	}{
		{"default branch", "trunk", "trunk", "the repository's default branch"},
		{"main when it is not the default", "trunk", "main", "always protected"},
		{"master", "", "master", "always protected"},
		{"production", "", "production", "always protected"},
		{"prod", "", "prod", "always protected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGitHub(t)
			f.defaultBranch = tc.defaultBranch
			clone, rp := mergeSetup(t, f, tc.base)
			baseBefore := f.refSHA("alice", "demo", tc.base)

			_, errOut, code := f.run(clone, nil, "pr", "merge", "1")
			expectCode(t, exitDenied, "", errOut, code, "pr merge into "+tc.base)
			if !strings.Contains(errOut, tc.want) {
				t.Errorf("denial should say %q: %s", tc.want, errOut)
			}
			expectNotMerged(t, f, rp, baseBefore)
		})
	}
}

func TestPRMergeRefusesAPatternInMergeProtectedBases(t *testing.T) {
	f := newFakeGitHub(t)
	clone, rp := mergeSetup(t, f, "staging")
	baseBefore := f.refSHA("alice", "demo", "staging")
	pol := testPolicy()
	pol.MergeProtectedBases = []string{"stag*"}

	_, errOut, code := f.run(clone, pol, "pr", "merge", "1")
	expectCode(t, exitDenied, "", errOut, code, "pr merge into staging")
	if !strings.Contains(errOut, `matches "stag*"`) {
		t.Errorf("denial should name the pattern: %s", errOut)
	}
	expectNotMerged(t, f, rp, baseBefore)
}

func TestPRMergeNeedsPRMergeAndRead(t *testing.T) {
	for _, capability := range []string{"pr_merge", "read"} {
		t.Run(capability, func(t *testing.T) {
			f := newFakeGitHub(t)
			clone, rp := mergeSetup(t, f, "stack/base")
			baseBefore := f.refSHA("alice", "demo", "stack/base")
			pol := testPolicy()
			pol.Capabilities[capability] = false

			_, errOut, code := f.run(clone, pol, "pr", "merge", "1")
			expectCode(t, exitDenied, "", errOut, code, "pr merge with "+capability+" off")
			if !strings.Contains(errOut, capability) {
				t.Errorf("denial should name %s: %s", capability, errOut)
			}
			expectNotMerged(t, f, rp, baseBefore)
		})
	}
}

func TestPRMergeMethodChoice(t *testing.T) {
	t.Run("rebase not allowed", func(t *testing.T) {
		// The next preferred method is used.
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		rp.allowRebase = false
		out, errOut, code := f.run(clone, nil, "pr", "merge", "1")
		expectCode(t, 0, out, errOut, code, "pr merge without rebase allowed")
		if rp.pulls[0].MergeMethod != "squash" || !strings.Contains(out, "(squash)") {
			t.Errorf("want a squash merge, got %q (%s)", rp.pulls[0].MergeMethod, out)
		}
	})

	t.Run("explicit method", func(t *testing.T) {
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		out, errOut, code := f.run(clone, nil, "pr", "merge", "1", "--method", "merge")
		expectCode(t, 0, out, errOut, code, "pr merge --method merge")
		if rp.pulls[0].MergeMethod != "merge" {
			t.Errorf("want a merge commit, got %q", rp.pulls[0].MergeMethod)
		}
	})

	t.Run("explicit method not allowed", func(t *testing.T) {
		// Refused, not swapped for another method.
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		rp.allowMerge = false
		baseBefore := f.refSHA("alice", "demo", "stack/base")
		_, errOut, code := f.run(clone, nil, "pr", "merge", "1", "--method", "merge")
		expectCode(t, exitError, "", errOut, code, "pr merge --method merge when disallowed")
		if !strings.Contains(errOut, "does not allow merge merges") || !strings.Contains(errOut, "it allows: rebase, squash") {
			t.Errorf("should say which methods are allowed: %s", errOut)
		}
		expectNotMerged(t, f, rp, baseBefore)
	})
}

func TestPRMergeWithoutMergeSettingsNamesThePermission(t *testing.T) {
	f := newFakeGitHub(t)
	clone, rp := mergeSetup(t, f, "stack/base")
	rp.hideMergeSettings = true
	baseBefore := f.refSHA("alice", "demo", "stack/base")
	_, errOut, code := f.run(clone, nil, "pr", "merge", "1")
	expectCode(t, exitError, "", errOut, code, "pr merge without merge settings")
	if !strings.Contains(errOut, "Contents: read and write") {
		t.Errorf("should name the missing token permission: %s", errOut)
	}
	expectNotMerged(t, f, rp, baseBefore)
}

// expectRefusedByGitHub checks that GitHub was asked once and nothing
// merged: the pull request is unmerged and the base branch did not move.
func expectRefusedByGitHub(t *testing.T, f *fakeGitHub, rp *fakeRepo, baseBefore string) {
	t.Helper()
	pr := rp.pulls[0]
	if !f.sawRequest("PUT /repos/alice/demo/pulls/1/merge") {
		t.Error("the merge request should have been sent")
	}
	if pr.Merged || pr.MergeMethod != "" {
		t.Errorf("pull request was merged (method %q)", pr.MergeMethod)
	}
	if got := f.refSHA("alice", "demo", pr.Base); got != baseBefore {
		t.Errorf("base branch %s moved from %s to %s", pr.Base, baseBefore, got)
	}
}

// Each case builds its own fake GitHub inside t.Run, so no case can check
// another case's pull request or base branch.
func TestPRMergeReportsGitHubRefusals(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		// A real conflict: both branches change the same file.
		f := newFakeGitHub(t)
		clone := setupClone(t, f, "demo")
		rp := f.repo("alice", "demo")
		pushBranch(t, clone, "stack/base")
		mustGit(t, clone, "switch", "-q", "-c", "feat")
		commitFile(t, clone, "shared.txt", "feature\n", "Feature side")
		mustGit(t, clone, "push", "-q", "-u", "origin", "feat")
		mustGit(t, clone, "switch", "-q", "stack/base")
		commitFile(t, clone, "shared.txt", "base\n", "Base side")
		mustGit(t, clone, "push", "-q", "origin", "stack/base")
		mustGit(t, clone, "switch", "-q", "feat")
		out, errOut, code := f.run(clone, nil, "pr", "create", "--title", "Conflicts", "--base", "stack/base")
		expectCode(t, 0, out, errOut, code, "pr create")
		baseBefore := f.refSHA("alice", "demo", "stack/base")
		_, errOut, code = f.run(clone, nil, "pr", "merge")
		expectCode(t, exitError, "", errOut, code, "pr merge with conflicts")
		if !strings.Contains(errOut, "Pull Request has merge conflicts") || !strings.Contains(errOut, "update the branch") {
			t.Errorf("should pass on GitHub's reason and say what to do: %s", errOut)
		}
		expectRefusedByGitHub(t, f, rp, baseBefore)
	})

	t.Run("native stack", func(t *testing.T) {
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "feature/base")
		rp.pulls[0].Stack = map[string]any{"base": map[string]string{"ref": "main", "sha": "abc"}}
		f.mergeRefusal = "Cannot merge a stacked pull request"
		baseBefore := f.refSHA("alice", "demo", "feature/base")

		out, errOut, code := f.run(clone, nil, "pr", "merge", "1")
		expectCode(t, exitError, out, errOut, code, "pr merge in a stack")
		if !strings.Contains(errOut, f.mergeRefusal) || !strings.Contains(errOut, "human") || strings.Contains(errOut, "--method") {
			t.Errorf("expected GitHub's reason and a human handoff: %s", errOut)
		}
		expectRefusedByGitHub(t, f, rp, baseBefore)
	})

	t.Run("rebase refused", func(t *testing.T) {
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		f.mergeRefusal = "This branch can't be rebased"
		baseBefore := f.refSHA("alice", "demo", "stack/base")
		_, errOut, code := f.run(clone, nil, "pr", "merge", "1")
		expectCode(t, exitError, "", errOut, code, "pr merge refused by GitHub")
		if !strings.Contains(errOut, "This branch can't be rebased") || !strings.Contains(errOut, "--method squash") {
			t.Errorf("should pass on GitHub's reason and suggest another method: %s", errOut)
		}
		expectRefusedByGitHub(t, f, rp, baseBefore)
	})

	t.Run("squash refused", func(t *testing.T) {
		// A refused squash is not answered with "try --method squash".
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		f.mergeRefusal = "Merge method not allowed by a ruleset"
		baseBefore := f.refSHA("alice", "demo", "stack/base")
		_, errOut, code := f.run(clone, nil, "pr", "merge", "1", "--method", "squash")
		expectCode(t, exitError, "", errOut, code, "pr merge --method squash refused by GitHub")
		if !strings.Contains(errOut, "Merge method not allowed by a ruleset") || strings.Contains(errOut, "--method squash") {
			t.Errorf("should pass on GitHub's reason without suggesting the method that failed: %s", errOut)
		}
		expectRefusedByGitHub(t, f, rp, baseBefore)
	})

	t.Run("head moved", func(t *testing.T) {
		// Someone pushes to the head after gh-agent read it: GitHub answers 409.
		f := newFakeGitHub(t)
		clone, rp := mergeSetup(t, f, "stack/base")
		f.pushBeforeMerge = true
		baseBefore := f.refSHA("alice", "demo", "stack/base")
		_, errOut, code := f.run(clone, nil, "pr", "merge", "1")
		expectCode(t, exitError, "", errOut, code, "pr merge after a push")
		if !strings.Contains(errOut, "Head branch was modified") || !strings.Contains(errOut, "head changed after gh-agent checked it") {
			t.Errorf("should explain the head moved: %s", errOut)
		}
		expectRefusedByGitHub(t, f, rp, baseBefore)
	})
}

func TestPRMergeRefusesPRsThatAreNotOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*fakePull)
		want string
	}{
		{"draft", func(p *fakePull) { p.Draft = true }, "is a draft"},
		{"closed", func(p *fakePull) { p.State = "closed" }, "is closed"},
		{"merged", func(p *fakePull) { p.State, p.Merged = "closed", true }, "already merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGitHub(t)
			clone, rp := mergeSetup(t, f, "stack/base")
			tc.set(rp.pulls[0])
			merged := rp.pulls[0].Merged
			baseBefore := f.refSHA("alice", "demo", "stack/base")
			_, errOut, code := f.run(clone, nil, "pr", "merge", "1")
			expectCode(t, exitError, "", errOut, code, "pr merge of a "+tc.name+" PR")
			if !strings.Contains(errOut, tc.want) {
				t.Errorf("should say %q: %s", tc.want, errOut)
			}
			if f.sawRequest("PUT /repos/alice/demo/pulls/1/merge") || rp.pulls[0].Merged != merged || f.refSHA("alice", "demo", "stack/base") != baseBefore {
				t.Error("a merge was attempted")
			}
		})
	}
}

func TestPRMergeRejectsUnknownMethod(t *testing.T) {
	f := newFakeGitHub(t)
	out, errOut, code := f.run(t.TempDir(), nil, "pr", "merge", "1", "--repo", "alice/demo", "--method", "fast-forward")
	expectCode(t, exitUsage, out, errOut, code, "pr merge --method fast-forward")
	if len(f.requests) != 0 {
		t.Errorf("a usage error sent requests: %v", f.requests)
	}
}
