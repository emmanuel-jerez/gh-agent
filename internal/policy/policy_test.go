package policy

import (
	"reflect"
	"strings"
	"testing"
)

func TestExampleMatchesDefaults(t *testing.T) {
	p, err := Parse(Example)
	if err != nil {
		t.Fatalf("example policy does not parse: %v", err)
	}
	d := Default()
	p.Source, d.Source = "", ""
	if !reflect.DeepEqual(p, d) {
		t.Fatalf("example.toml drifted from Default():\nexample: %+v\ndefault: %+v", p, d)
	}
}

func TestUnknownKeysAreErrors(t *testing.T) {
	for _, src := range []string{
		"pr_merge = true",
		"[capabilities]\nrepo_delete = true",
		"[capabilities]\npr_mege = true",
		"[push]\nsecret_scan = true",
		`push_branches = ["*"]`,
		"[capabilities]\npush = true",
	} {
		if _, err := Parse(src); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", src)
		}
	}
}

func TestOverlayKeepsOtherDefaults(t *testing.T) {
	p, err := Parse("[capabilities]\npr_close = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Allows(CapPRClose) {
		t.Error("pr_close should be on")
	}
	if !p.Allows(CapPRCreate) || p.Allows(CapRepoCreatePublic) {
		t.Error("other capabilities should keep their defaults")
	}
	if len(p.ProtectedBranches) == 0 {
		t.Error("protected branches should keep their defaults")
	}
}

func TestBadPatterns(t *testing.T) {
	for _, src := range []string{
		`repos = ["alice"]`,
		`repos = ["a/b/c"]`,
		`repo_create_owners = ["a/b"]`,
		`protected_branches = [""]`,
		`protected_branches = ["refs/heads/main"]`,
		`protected_merge_branches = [""]`,
		`protected_merge_branches = [" staging "]`,
		`protected_merge_branches = ["refs/heads/staging"]`,
		"[repo_create]\nrequired_approvals = -1",
	} {
		if _, err := Parse(src); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", src)
		}
	}
}

func TestRepoMatching(t *testing.T) {
	p := Default()
	if p.RepoWritable("alice/x") {
		t.Error("@me must not match anything before the user is known")
	}
	p.Me = "alice"
	p.ReadOnlyRepos = []string{"golang/*"}
	cases := map[string][2]bool{ // repo -> {writable, readable}
		"alice/x":    {true, true},
		"ALICE/x":    {true, true},
		"bob/x":      {false, false},
		"golang/go":  {false, true},
		"alice2/x":   {false, false},
		"xalice/foo": {false, false},
	}
	for repo, want := range cases {
		if got := p.RepoWritable(repo); got != want[0] {
			t.Errorf("RepoWritable(%s) = %v, want %v", repo, got, want[0])
		}
		if got := p.RepoReadable(repo); got != want[1] {
			t.Errorf("RepoReadable(%s) = %v, want %v", repo, got, want[1])
		}
	}
	if !p.CanCreateIn("Alice") || p.CanCreateIn("some-org") {
		t.Error("CanCreateIn wrong")
	}
}

// A policy file written before pr_merge existed must not gain it on upgrade:
// Parse decodes on top of Default(), so the default is what such files get.
func TestPRMergeOffForExistingPolicyFiles(t *testing.T) {
	p, err := Parse("[capabilities]\npr_edit = true\npr_close = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if p.Allows(CapPRMerge) {
		t.Fatal("pr_merge must stay off unless a policy file turns it on")
	}
	p, err = Parse("[capabilities]\npr_merge = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Allows(CapPRMerge) {
		t.Fatal("pr_merge = true should turn it on")
	}
}

func TestBranchProtected(t *testing.T) {
	p := Default()
	for _, b := range []string{"main", "MAIN", "Master", "production", "PROD", "trunk-default"} {
		def := "trunk-default"
		if prot, _ := p.BranchProtected(b, def); !prot {
			t.Errorf("%q should be protected", b)
		}
	}
	for _, b := range []string{"develop", "staging", "release/1.0", "feature/x", "mainline-fix", "fix/main", "agent/release"} {
		if prot, why := p.BranchProtected(b, "main"); prot {
			t.Errorf("%q should not be protected (%s)", b, why)
		}
	}
	p.ProtectedBranches = append(p.ProtectedBranches, "release/*")
	if prot, _ := p.BranchProtected("release/1.0", "main"); !prot {
		t.Error("custom protected_branches glob should be respected")
	}
}

func TestMergeTargetProtected(t *testing.T) {
	p := Default()
	// Always blocked even with an empty policy list, including refs/heads/ prefixes and empty/whitespace.
	p.ProtectedMergeBranches = nil
	for _, b := range []string{"", "   ", "refs/heads/ ", "refs/heads/ main", "main", "MAIN", "refs/heads/main", "refs/heads/trunk-default", "master", "Master", "production", "PRODUCTION", "prod", "Prod", "trunk-default"} {
		if prot, _ := p.MergeTargetProtected(b, "trunk-default"); !prot {
			t.Errorf("%q should always be protected as a merge target", b)
		}
	}
	if prot, _ := p.MergeTargetProtected("develop", ""); !prot {
		t.Error("MergeTargetProtected should fail closed when defaultBranch is empty")
	}
	if prot, _ := p.BranchProtected("develop", ""); !prot {
		t.Error("BranchProtected should fail closed when defaultBranch is empty")
	}
	if prot, _ := p.BranchProtected("refs/heads/ main", "main"); !prot {
		t.Error("BranchProtected should normalize refs/heads/ and whitespace")
	}
	for _, b := range []string{"develop", "staging", "release/1.0", "feat/parent", "mainline", "prod-hotfix", "fix/main"} {
		if prot, why := p.MergeTargetProtected(b, "main"); prot {
			t.Errorf("%q should be mergeable by default (%s)", b, why)
		}
	}
	// Policy can add extra blocked merge targets, and never removes the built-in floor.
	p, err := Parse(`protected_merge_branches = ["staging", "release/*"]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"main", "master", "production", "prod", "staging", "STAGING", "release/2.0"} {
		if prot, _ := p.MergeTargetProtected(b, "main"); !prot {
			t.Errorf("%q should be protected with custom policy", b)
		}
	}
	if prot, why := p.MergeTargetProtected("develop", "main"); prot {
		t.Errorf("develop should still be mergeable (%s)", why)
	}
}

func TestValidBranchName(t *testing.T) {
	good := []string{"feature/x", "fix-123", "agent/claude/task_1", "a.b"}
	bad := []string{"", "-rf", "/x", "x/", "a..b", "a//b", "a b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "x.lock", ".hidden", "a/.b", "HEAD", "@", "a@{1}", "refs/heads/x", "x.", "tab\tname"}
	for _, n := range good {
		if err := ValidBranchName(n); err != nil {
			t.Errorf("ValidBranchName(%q) = %v", n, err)
		}
	}
	for _, n := range bad {
		if err := ValidBranchName(n); err == nil {
			t.Errorf("ValidBranchName(%q) accepted a bad name", n)
		}
	}
}

func TestParseSlug(t *testing.T) {
	if o, n, err := ParseSlug("alice/my-repo.js"); err != nil || o != "alice" || n != "my-repo.js" {
		t.Errorf("got %q %q %v", o, n, err)
	}
	for _, s := range []string{"alice", "alice/", "/repo", "a/b/c", "alice/..", "-bad/x", "alice/x.git"} {
		if _, _, err := ParseSlug(s); err == nil {
			t.Errorf("ParseSlug(%q) accepted", s)
		}
	}
}

func TestGlob(t *testing.T) {
	if !Glob("agent/*", "agent/a/b") || Glob("agent/*", "agents/x") || !Glob("*", "anything/at/all") || Glob("a.b", "aXb") {
		t.Error("glob semantics changed")
	}
	if !strings.Contains(Example, "protected_branches") {
		t.Error("example lost a key")
	}
}
