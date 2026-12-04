package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gh-agent/internal/policy"
)

// fakeToken is assembled at runtime so this file doesn't trip secret scanners.
var fakeToken = "gh" + "p_" + "Zq8Lm2Xw5Rt9Kp3Vn7Bc1Hd4Fg6Js0Ay2UeT"

func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", name)
	mustGit(t, dir, "commit", "-q", "-m", msg)
	return mustGit(t, dir, "rev-parse", "HEAD")
}

func expectCode(t *testing.T, want int, stdout, stderr string, got int, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: exit %d, want %d\nstdout: %s\nstderr: %s", what, got, want, stdout, stderr)
	}
}

// setupClone creates alice/<name> with gh-agent and clones it with plain git, the
// way an agent works: gh-agent for the API, git for everything git can do.
func setupClone(t *testing.T, f *fakeGitHub, name string) string {
	t.Helper()
	work := t.TempDir()
	if out, e, c := f.run(work, nil, "repo", "create", name); c != 0 {
		t.Fatalf("repo create: %s %s", out, e)
	}
	clone := filepath.Join(work, name)
	mustGit(t, work, "clone", "-q", "file://"+f.bare("alice", name), clone)
	return clone
}

// pushBranch makes a branch with one commit and pushes it with plain git.
func pushBranch(t *testing.T, clone, branch string) string {
	t.Helper()
	mustGit(t, clone, "switch", "-q", "-c", branch)
	sha := commitFile(t, clone, branch+".txt", branch+"\n", "Work on "+branch)
	mustGit(t, clone, "push", "-q", "-u", "origin", branch)
	return sha
}

func TestWorkflow(t *testing.T) {
	f := newFakeGitHub(t)
	work := t.TempDir()

	// Create a repository: private, initialized, with rulesets.
	out, errOut, code := f.run(work, nil, "repo", "create", "demo", "--json")
	expectCode(t, 0, out, errOut, code, "repo create")
	rp := f.repo("alice", "demo")
	if rp == nil || !rp.private {
		t.Fatal("repository was not created as private")
	}
	if len(rp.rulesets) != 2 || !rp.workflowRead {
		t.Fatalf("protections not applied: rulesets=%v workflowRead=%v", rp.rulesets, rp.workflowRead)
	}
	if f.refSHA("alice", "demo", "main") == "" {
		t.Fatal("repository has no initial commit")
	}

	// Public repositories are off by default, and nothing is sent to GitHub.
	_, errOut, code = f.run(work, nil, "repo", "create", "open-demo", "--public")
	expectCode(t, exitDenied, "", errOut, code, "public repo create")
	if f.repo("alice", "open-demo") != nil || f.sawRequest("POST /user/repos") && len(f.repos) != 1 {
		t.Fatal("public repository was created")
	}

	clone := filepath.Join(work, "demo")
	mustGit(t, work, "clone", "-q", "file://"+f.bare("alice", "demo"), clone)

	// A PR can't come from the default branch, and the head must be pushed.
	_, errOut, code = f.run(clone, nil, "pr", "create", "--title", "From main")
	expectCode(t, exitDenied, "", errOut, code, "pr create from main")
	mustGit(t, clone, "switch", "-q", "-c", "feat/hello")
	commitFile(t, clone, "hello.txt", "hello\n", "Add hello")
	_, errOut, code = f.run(clone, nil, "pr", "create", "--title", "Hello")
	expectCode(t, exitError, "", errOut, code, "pr create before pushing")
	if !strings.Contains(errOut, "git push") {
		t.Errorf("should tell the agent to push with git: %s", errOut)
	}
	mustGit(t, clone, "push", "-q", "-u", "origin", "feat/hello")

	// Open a PR, and don't duplicate it.
	out, errOut, code = f.run(clone, nil, "pr", "create", "--title", "Hello", "--body", "Adds hello", "--label", "agent")
	expectCode(t, 0, out, errOut, code, "pr create")
	out, errOut, code = f.run(clone, nil, "pr", "create", "--title", "Hello again")
	expectCode(t, 0, out, errOut, code, "pr create (duplicate)")
	if len(rp.pulls) != 1 || !strings.Contains(out, "already exists") {
		t.Fatalf("want exactly one PR, got %d; out=%s", len(rp.pulls), out)
	}
	pr := rp.pulls[0]
	if pr.Head != "feat/hello" || pr.Base != "main" || len(pr.Labels) != 1 {
		t.Fatalf("unexpected PR: %+v", pr)
	}

	// Edit it.
	out, errOut, code = f.run(clone, nil, "pr", "edit", "--title", "Hello 2", "--append-body", "More detail")
	expectCode(t, 0, out, errOut, code, "pr edit")
	if pr.Title != "Hello 2" || pr.Body != "Adds hello\n\nMore detail" {
		t.Fatalf("edit not applied: %+v", pr)
	}
	out, errOut, code = f.run(clone, nil, "pr", "draft")
	expectCode(t, 0, out, errOut, code, "pr draft")
	if !pr.Draft {
		t.Fatal("PR should be a draft")
	}
	out, errOut, code = f.run(clone, nil, "pr", "ready", "1")
	expectCode(t, 0, out, errOut, code, "pr ready")
	if pr.Draft {
		t.Fatal("PR should be ready")
	}
	out, errOut, code = f.run(clone, nil, "pr", "comment", "--body", "Ready for review")
	expectCode(t, 0, out, errOut, code, "pr comment")
	if len(rp.comments) != 1 {
		t.Fatal("comment not posted")
	}

	// Closing is off by default; it is a capability a human can turn on.
	_, errOut, code = f.run(clone, nil, "pr", "close")
	expectCode(t, exitDenied, "", errOut, code, "pr close")
	if pr.State != "open" {
		t.Fatal("PR was closed")
	}
	closer := testPolicy()
	closer.Capabilities["pr_close"] = true
	out, errOut, code = f.run(clone, closer, "pr", "close", "1")
	expectCode(t, 0, out, errOut, code, "pr close (allowed)")
	out, errOut, code = f.run(clone, nil, "pr", "reopen", "1")
	expectCode(t, 0, out, errOut, code, "pr reopen")
	if pr.State != "open" {
		t.Fatal("PR was not reopened")
	}

	// Read-only views.
	out, errOut, code = f.run(clone, nil, "pr", "checks", "--json")
	expectCode(t, 0, out, errOut, code, "pr checks")
	var checks struct{ Overall string }
	json.Unmarshal([]byte(out), &checks)
	if checks.Overall != "success" {
		t.Errorf("checks overall = %q", checks.Overall)
	}
	out, errOut, code = f.run(clone, nil, "status", "--json")
	expectCode(t, 0, out, errOut, code, "status")
	var st statusResult
	json.Unmarshal([]byte(out), &st)
	if st.Sync != "up-to-date" || st.PR == nil || st.PR.Number != 1 || st.Protected || len(st.Rulesets) != 2 {
		t.Errorf("unexpected status: %+v", st)
	}
	commitFile(t, clone, "more.txt", "more\n", "More")
	out, _, _ = f.run(clone, nil, "status", "--json")
	json.Unmarshal([]byte(out), &st)
	if st.Sync != "ahead" {
		t.Errorf("sync after a local commit = %q, want ahead", st.Sync)
	}
	mustGit(t, clone, "switch", "-q", "main")
	out, _, _ = f.run(clone, nil, "status", "--json")
	json.Unmarshal([]byte(out), &st)
	if !st.Protected {
		t.Error("status should flag main as protected")
	}
	out, _, _ = f.run(clone, nil, "issue", "list", "--json")
	if !strings.Contains(out, "A real issue") || strings.Contains(out, "A PR") {
		t.Errorf("issue list should show issues only: %s", out)
	}
	for _, args := range [][]string{{"pr", "view", "1", "--comments"}, {"pr", "list"}, {"pr", "diff", "1"}, {"issue", "list"}, {"repo", "view"}, {"repo", "list"}, {"policy"}, {"policy", "endpoints"}} {
		out, errOut, code = f.run(clone, nil, args...)
		expectCode(t, 0, out, errOut, code, strings.Join(args, " "))
	}
}

// Anything git can do itself is not part of gh-agent.
func TestGitOperationsAreNotCommands(t *testing.T) {
	f := newFakeGitHub(t)
	dir := t.TempDir()
	for _, args := range [][]string{
		{"push"}, {"fetch"}, {"clone", "alice/demo"},
		{"branch", "create", "x"}, {"branch", "list"},
		{"repo", "create", "demo", "--source", "."},
	} {
		out, errOut, code := f.run(dir, nil, args...)
		expectCode(t, exitUsage, out, errOut, code, strings.Join(args, " "))
	}
	for _, e := range f.requests {
		if strings.HasPrefix(e, "POST") || strings.HasPrefix(e, "PATCH") || strings.HasPrefix(e, "PUT") {
			t.Fatalf("a removed command sent %s", e)
		}
	}
}

func TestPRChecksFallsBackToActionsRuns(t *testing.T) {
	f := newFakeGitHub(t)
	f.fineGrained = true
	clone := setupClone(t, f, "demo")
	pushBranch(t, clone, "feat")
	f.run(clone, nil, "pr", "create", "--title", "A")
	out, errOut, code := f.run(clone, nil, "pr", "checks", "--json")
	expectCode(t, 0, out, errOut, code, "pr checks (fine-grained)")
	var res struct {
		Overall string
		Checks  []checkResult
	}
	json.Unmarshal([]byte(out), &res)
	if res.Overall != "failure" || len(res.Checks) != 1 || res.Checks[0].Name != "CI" {
		t.Errorf("expected the failing Actions run to be reported, got %s", out)
	}
}

func TestTextChecksAndReadOnlyGraphQL(t *testing.T) {
	f := newFakeGitHub(t)
	clone := setupClone(t, f, "demo")
	pushBranch(t, clone, "feat")

	_, errOut, code := f.run(clone, nil, "pr", "create", "--title", "A", "--body", "debug output:\nGH_TOKEN="+fakeToken)
	expectCode(t, exitDenied, "", errOut, code, "pr body with a token")
	if len(f.repo("alice", "demo").pulls) != 0 {
		t.Fatal("PR was created")
	}
	auditLog, _ := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "gh-agent", "audit.log"))
	if len(auditLog) == 0 || strings.Contains(string(auditLog), fakeToken) {
		t.Errorf("audit log should exist and redact the token")
	}

	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	os.MkdirAll(filepath.Join(cfg, "gh-agent"), 0o700)
	os.WriteFile(filepath.Join(cfg, "gh-agent", "token"), []byte("not-a-real-token\n"), 0o600)
	_, errOut, code = f.run(clone, nil, "pr", "create", "--title", "A", "--body-file", filepath.Join(cfg, "gh-agent", "token"))
	expectCode(t, exitDenied, "", errOut, code, "body-file from gh-agent's config dir")

	// Draft/ready on a read-only repository is refused.
	out, errOut, code := f.run(clone, nil, "pr", "create", "--title", "A", "--draft")
	expectCode(t, 0, out, errOut, code, "pr create")
	ro := testPolicy()
	ro.Repos = []string{"alice/other"}
	ro.ReadOnlyRepos = []string{"alice/demo"}
	_, errOut, code = f.run(clone, ro, "pr", "ready", "1")
	expectCode(t, exitDenied, "", errOut, code, "pr ready on a read-only repo")
	if !f.repo("alice", "demo").pulls[0].Draft {
		t.Fatal("draft state changed on a read-only repo")
	}
}

func TestAppendBodyOnlyChecksNewText(t *testing.T) {
	f := newFakeGitHub(t)
	clone := setupClone(t, f, "demo")
	pushBranch(t, clone, "feat")
	f.run(clone, nil, "pr", "create", "--title", "A", "--body", "start")
	// A human edited the body to include something token-shaped.
	f.repo("alice", "demo").pulls[0].Body = "example: " + fakeToken
	out, errOut, code := f.run(clone, nil, "pr", "edit", "--append-body", "progress update")
	expectCode(t, 0, out, errOut, code, "append to a body that already has a token-like string")
	out, errOut, code = f.run(clone, nil, "pr", "list", "-L", "0", "--json")
	expectCode(t, 0, out, errOut, code, "pr list -L 0")
}

func TestUsageAndExitCodes(t *testing.T) {
	f := newFakeGitHub(t)
	dir := t.TempDir()
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"nonsense"}, exitUsage},
		{[]string{"pr", "create"}, exitUsage},
		{[]string{"repo", "create"}, exitUsage},
		{[]string{"pr", "view", "abc", "--repo", "alice/demo"}, exitUsage},
		{[]string{"--version"}, exitOK},
	} {
		out, errOut, code := f.run(dir, nil, tc.args...)
		expectCode(t, tc.code, out, errOut, code, strings.Join(tc.args, " "))
	}
}

// loadToken's order for a user-level setup: the variable, then BWS through
// this machine's BWS env file. A user-level token file is never read. A
// system-managed setup reads only its own token file.
func TestTokenSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GH_AGENT_TOKEN", "")

	// A stand-in bws that answers with one secret, or fails when told to.
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ -e '" + filepath.Join(bin, "fail") + "' ]; then echo 'Error: network down' >&2; exit 1; fi\n" +
		`printf '[{"key":"GH_AGENT_TOKEN","value":"token-from-bws"}]'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "bws"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	load := func() (string, string, error) {
		a := &app{pol: policy.Default(), loc: policy.Location{Dir: filepath.Join(home, ".config", "gh-agent")}}
		tok, err := a.loadToken()
		return tok, a.tokenSource, err
	}

	if _, _, err := load(); err == nil || !strings.Contains(err.Error(), "no GitHub token is configured") {
		t.Fatalf("with nothing configured, got %v", err)
	}

	// A token file left by an older gh-agent is ignored.
	tokenFile := filepath.Join(home, ".config", "gh-agent", "token")
	os.MkdirAll(filepath.Dir(tokenFile), 0o700)
	os.WriteFile(tokenFile, []byte("token-from-file\n"), 0o600)
	if tok, _, err := load(); err == nil || tok != "" || !strings.Contains(err.Error(), "no GitHub token is configured") {
		t.Fatalf("a user-level token file must not be read: got %q, %v", tok, err)
	}

	envFile := filepath.Join(home, ".config", "bws", "gh-agent.env")
	os.MkdirAll(filepath.Dir(envFile), 0o700)
	os.WriteFile(envFile, []byte("export BWS_ACCESS_TOKEN='access'\n"), 0o600)
	if tok, src, err := load(); err != nil || tok != "token-from-bws" || !strings.HasPrefix(src, bwsSourcePrefix) {
		t.Fatalf("BWS: got %q from %q, %v", tok, src, err)
	}

	// Once BWS is set up, its failure is an error, not a silent fallback.
	os.WriteFile(filepath.Join(bin, "fail"), nil, 0o600)
	if tok, _, err := load(); err == nil || tok != "" || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("a BWS failure should be reported: got %q, %v", tok, err)
	}

	t.Setenv("GH_AGENT_TOKEN", "token-from-env")
	if tok, src, err := load(); err != nil || tok != "token-from-env" || src != "GH_AGENT_TOKEN environment variable" {
		t.Fatalf("the variable should win: got %q from %q, %v", tok, src, err)
	}

	// System-managed: the variable and BWS are both ignored.
	os.Remove(filepath.Join(bin, "fail"))
	systemDir := t.TempDir()
	os.WriteFile(filepath.Join(systemDir, "token"), []byte("token-from-system\n"), 0o600)
	a := &app{pol: policy.Default(), loc: policy.Location{Dir: systemDir, System: true}}
	if tok, err := a.loadToken(); err != nil || tok != "token-from-system" {
		t.Fatalf("system-managed setup: got %q, %v", tok, err)
	}

	// PR text must not be read from the BWS config directory either.
	f := newFakeGitHub(t)
	_, errOut, code := f.run(t.TempDir(), nil, "pr", "create", "--repo", "alice/demo", "--title", "A", "--body-file", envFile)
	expectCode(t, exitDenied, "", errOut, code, "body-file from the BWS config dir")
}

func TestGitCredentialHelper(t *testing.T) {
	newFakeGitHub(t) // points the audit log at a temporary directory
	ask := func(operation, request string) (string, int) {
		var out, errb strings.Builder
		a := &app{stdout: &out, stderr: &errb, stdin: strings.NewReader(request), dir: t.TempDir(), token: "test-token", pol: policy.Default()}
		code := a.run([]string{"auth", "git-credential", operation})
		return out.String(), code
	}
	auditLines := func() int {
		data, _ := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "gh-agent", "audit.log"))
		return strings.Count(string(data), "\n")
	}
	for _, tc := range []struct {
		name, operation, request, want string
	}{
		{"github over https", "get", "protocol=https\nhost=github.com\n\n", "username=x-access-token\npassword=test-token\n"},
		{"path and extra keys are ignored", "get", "protocol=https\nhost=github.com\npath=alice/demo.git\nwwwauth[]=Basic\n", "username=x-access-token\npassword=test-token\n"},
		{"another host gets nothing", "get", "protocol=https\nhost=gitlab.com\n\n", ""},
		{"a lookalike host gets nothing", "get", "protocol=https\nhost=github.com.example.test\n\n", ""},
		{"plain http gets nothing", "get", "protocol=http\nhost=github.com\n\n", ""},
		{"an empty request gets nothing", "get", "", ""},
		{"store is accepted and ignored", "store", "protocol=https\nhost=github.com\nusername=x\npassword=y\n\n", ""},
		{"erase is accepted and ignored", "erase", "protocol=https\nhost=github.com\n\n", ""},
	} {
		before := auditLines()
		got, code := ask(tc.operation, tc.request)
		if code != exitOK || got != tc.want {
			t.Errorf("%s: got %q (exit %d), want %q", tc.name, got, code, tc.want)
		}
		// Only "get" is recorded; git's routine store and erase calls are not.
		wantLines := 0
		if tc.operation == "get" {
			wantLines = 1
		}
		if added := auditLines() - before; added != wantLines {
			t.Errorf("%s: wrote %d audit line(s), want %d", tc.name, added, wantLines)
		}
	}
}

func TestSetupGit(t *testing.T) {
	newFakeGitHub(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	// gitCmd points git away from the global config, so use plain git here:
	// HOME is a temporary directory, and that is where --global writes.
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = home
		out, _ := cmd.Output()
		return strings.TrimRight(string(out), "\n")
	}
	// A helper configured for every host must stop answering for GitHub.
	git("config", "--global", "credential.helper", "store")
	run := func(args ...string) string {
		var out, errb strings.Builder
		a := &app{stdout: &out, stderr: &errb, stdin: strings.NewReader(""), dir: home, token: "test-token", pol: policy.Default()}
		if code := a.run(args); code != exitOK {
			t.Fatalf("%v: exit %d: %s", args, code, errb.String())
		}
		return out.String()
	}
	values := func(key string) string { return git("config", "--global", "--get-all", key) }
	exe, _ := os.Executable()
	wantHelpers := "\n!" + shellQuote(exe) + " auth git-credential"

	for i := 0; i < 2; i++ { // twice: running it again must change nothing
		run("auth", "setup-git")
		if got := values("credential.https://github.com.helper"); got != wantHelpers {
			t.Fatalf("run %d: helpers for github.com are %q, want %q", i+1, got, wantHelpers)
		}
	}
	if got := values("credential.helper"); got != "store" {
		t.Errorf("the helper for other hosts changed to %q", got)
	}
	if got := values("url.https://github.com/.insteadOf"); got != "" {
		t.Errorf("SSH remotes were rewritten without --rewrite-ssh: %q", got)
	}

	for i := 0; i < 2; i++ {
		run("auth", "setup-git", "--rewrite-ssh")
		if got := values("url.https://github.com/.insteadOf"); got != "git@github.com:\nssh://git@github.com/" {
			t.Fatalf("run %d: rewrite rules are %q", i+1, got)
		}
	}
	// git itself must apply the rule to an SSH-style remote.
	if got := git("ls-remote", "--get-url", "git@github.com:alice/demo.git"); got != "https://github.com/alice/demo.git" {
		t.Errorf("git resolves the SSH remote to %q", got)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/home/me/.local/bin/gh-agent": "/home/me/.local/bin/gh-agent",
		"/Users/My Name/bin/gh-agent":  "'/Users/My Name/bin/gh-agent'",
		"/tmp/it's/gh-agent":           `'/tmp/it'\''s/gh-agent'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPRMerge(t *testing.T) {
	f := newFakeGitHub(t)
	clone := setupClone(t, f, "demo")
	rp := f.repo("alice", "demo")

	// Create integration & protected-family branches on the remote.
	for _, b := range []string{"develop", "staging", "master", "production", "prod"} {
		mustGit(t, clone, "switch", "-q", "main")
		pushBranch(t, clone, b)
	}

	// Even with pr_merge on, agents can open PRs from develop -> main but
	// cannot merge into main/master/production/prod.
	mergePol := testPolicy()
	mergePol.Capabilities[string(policy.CapPRMerge)] = true
	mustGit(t, clone, "switch", "-q", "develop")
	out, errOut, code := f.run(clone, nil, "pr", "create", "--title", "Promote develop", "--base", "main")
	expectCode(t, 0, out, errOut, code, "pr create develop -> main")
	_, errOut, code = f.run(clone, mergePol, "pr", "merge", "1")
	expectCode(t, exitDenied, "", errOut, code, "pr merge into main")
	if rp.pulls[0].Merged || f.sawRequest("PUT /repos/alice/demo/pulls/1/merge") {
		t.Fatal("merge into main should never reach GitHub")
	}

	for _, protectedBase := range []string{"master", "production", "prod"} {
		mustGit(t, clone, "switch", "-q", "main")
		feat := "feat/to-" + protectedBase
		pushBranch(t, clone, feat)
		out, errOut, code = f.run(clone, nil, "pr", "create", "--title", "To "+protectedBase, "--base", protectedBase)
		expectCode(t, 0, out, errOut, code, "pr create -> "+protectedBase)
		n := len(rp.pulls)
		_, errOut, code = f.run(clone, mergePol, "pr", "merge")
		expectCode(t, exitDenied, "", errOut, code, "pr merge -> "+protectedBase)
		if rp.pulls[n-1].Merged || f.sawRequest("PUT /repos/alice/demo/pulls/"+strconv.Itoa(n)+"/merge") {
			t.Fatalf("PR #%d targeting %s was merged", n, protectedBase)
		}
	}

	// pr_merge is off by default, so even a non-protected target is refused.
	mustGit(t, clone, "switch", "-q", "develop")
	headSHA := pushBranch(t, clone, "feat/sub")
	out, errOut, code = f.run(clone, nil, "pr", "create", "--title", "Sub feature", "--base", "develop")
	expectCode(t, 0, out, errOut, code, "pr create -> develop")
	prNum := len(rp.pulls)
	_, errOut, code = f.run(clone, nil, "pr", "merge")
	expectCode(t, exitDenied, "", errOut, code, "pr merge with default policy")
	if rp.pulls[prNum-1].Merged || f.sawRequest("PUT /repos/alice/demo/pulls/"+strconv.Itoa(prNum)+"/merge") {
		t.Fatal("default policy must not merge")
	}

	// With pr_merge turned on, non-protected targets such as develop can be merged.

	// Multiple merge method flags are a usage error.
	_, errOut, code = f.run(clone, mergePol, "pr", "merge", "--squash", "--rebase")
	expectCode(t, exitUsage, "", errOut, code, "conflicting merge method flags")

	// Secrets in commit subject/body are blocked.
	_, errOut, code = f.run(clone, mergePol, "pr", "merge", "--body", "token="+fakeToken)
	expectCode(t, exitDenied, "", errOut, code, "pr merge with secret in body")

	// Actual squash merge succeeds and sends head SHA + metadata.
	out, errOut, code = f.run(clone, mergePol, "pr", "merge", "--squash", "--subject", "Sub feature (#5)", "--body", "Details", "--json")
	expectCode(t, 0, out, errOut, code, "pr merge -> develop")
	mergedPR := rp.pulls[prNum-1]
	if !mergedPR.Merged || mergedPR.MergeMethod != "squash" || mergedPR.MergeTitle != "Sub feature (#5)" || mergedPR.MergeMessage != "Details" || mergedPR.MergeSHA != headSHA {
		t.Fatalf("unexpected merged PR state: %+v", mergedPR)
	}

	// Policy can add extra blocked merge targets (e.g. staging).
	mustGit(t, clone, "switch", "-q", "staging")
	pushBranch(t, clone, "feat/to-staging")
	out, errOut, code = f.run(clone, nil, "pr", "create", "--title", "To staging", "--base", "staging")
	expectCode(t, 0, out, errOut, code, "pr create -> staging")
	stagingPRNum := len(rp.pulls)
	extraBlocked := testPolicy()
	extraBlocked.Capabilities[string(policy.CapPRMerge)] = true
	extraBlocked.ProtectedMergeBranches = []string{"staging"}
	_, errOut, code = f.run(clone, extraBlocked, "pr", "merge")
	expectCode(t, exitDenied, "", errOut, code, "pr merge -> extra protected target staging")
	if rp.pulls[stagingPRNum-1].Merged || f.sawRequest("PUT /repos/alice/demo/pulls/"+strconv.Itoa(stagingPRNum)+"/merge") {
		t.Fatal("PR targeting staging should have been denied by policy")
	}

	// HTTP 200 with merged=false must fail rather than reporting success.
	f.rejectMerge = true
	_, errOut, code = f.run(clone, mergePol, "pr", "merge")
	f.rejectMerge = false
	expectCode(t, exitError, "", errOut, code, "pr merge when GitHub returns merged=false")
	if rp.pulls[stagingPRNum-1].Merged {
		t.Fatal("PR should not be marked merged when server returned merged=false")
	}

	// Without the extra block, staging can be merged.
	out, errOut, code = f.run(clone, mergePol, "pr", "merge")
	expectCode(t, 0, out, errOut, code, "pr merge -> staging with pr_merge on")
	if !rp.pulls[stagingPRNum-1].Merged {
		t.Fatal("PR targeting staging was not merged")
	}
}
