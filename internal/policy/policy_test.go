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
		"[capabilities]\npr_merged = true",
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

func TestBranchProtected(t *testing.T) {
	p := Default()
	for _, b := range []string{"main", "MAIN", "Master", "release/1.0", "release/1/2", "gh-pages", "trunk-default"} {
		def := "trunk-default"
		if prot, _ := p.BranchProtected(b, def); !prot {
			t.Errorf("%q should be protected", b)
		}
	}
	for _, b := range []string{"feature/x", "mainline-fix", "fix/main", "agent/release"} {
		if prot, why := p.BranchProtected(b, "main"); prot {
			t.Errorf("%q should not be protected (%s)", b, why)
		}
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
	// Parse overlays the example on Default(), so a key missing from the
	// example would still match the defaults; check the keys are written out.
	for _, key := range []string{"protected_branches", "merge_protected_bases = []", "pr_merge            = true"} {
		if !strings.Contains(Example, key) {
			t.Errorf("example lost %q", key)
		}
	}
}

func TestPRMergeIsOnByDefault(t *testing.T) {
	if !Default().Capabilities["pr_merge"] {
		t.Error("pr_merge should be on in the defaults")
	}
	// A policy file written before pr_merge existed gets the default.
	p, err := Parse("[capabilities]\npr_close = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Capabilities["pr_merge"] {
		t.Error("pr_merge should be on for a file that does not mention it")
	}
	p, err = Parse("[capabilities]\npr_merge = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if p.Capabilities["pr_merge"] {
		t.Error("pr_merge = false should turn it off")
	}
}

func TestMergeBaseProtected(t *testing.T) {
	for _, src := range []string{"", "merge_protected_bases = []\n"} {
		p, err := Parse(src)
		if err != nil {
			t.Fatal(err)
		}
		for _, base := range []string{"main", "MAIN", "master", "Master", "production", "PRODUCTION", "prod", "Prod", "trunk", "Trunk"} {
			prot, why := p.MergeBaseProtected(base, "trunk")
			if !prot {
				t.Errorf("policy %q: merging into %q should be refused", src, base)
			}
			if why == "" {
				t.Errorf("policy %q: refusing %q gave no reason", src, base)
			}
		}
		// Only exact names are protected, not variants.
		for _, base := range []string{"prod/x", "production-eu", "main2", "fix/main", "develop", "staging", "release/1.0", "gh-pages"} {
			if prot, why := p.MergeBaseProtected(base, "trunk"); prot {
				t.Errorf("policy %q: merging into %q should be allowed (%s)", src, base, why)
			}
		}
	}

	p, err := Parse(`merge_protected_bases = ["staging", "release/*"]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"staging", "STAGING", "release/1.0", "main", "prod"} {
		if prot, _ := p.MergeBaseProtected(base, "trunk"); !prot {
			t.Errorf("merging into %q should be refused", base)
		}
	}
	if prot, why := p.MergeBaseProtected("develop", "trunk"); prot {
		t.Errorf("develop should stay mergeable (%s)", why)
	}

	if prot, why := Default().MergeBaseProtected("feature/x", ""); !prot || !strings.Contains(why, "default branch is unknown") {
		t.Errorf("an unknown default branch should refuse the merge, got %v %q", prot, why)
	}
}
