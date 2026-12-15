package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gh-agent/internal/policy"
)

// fakeGitHub is a tiny stand-in for the GitHub API. Repositories are real
// bare git repositories on disk, which gh-agent pushes to over file://.
type fakeGitHub struct {
	t     *testing.T
	root  string
	srv   *httptest.Server
	login string

	mu       sync.Mutex
	repos    map[string]*fakeRepo
	requests []string
	// fineGrained makes check-runs answer 403, as GitHub does for fine-grained tokens.
	fineGrained bool
	// defaultBranch is the default branch of repositories created from now on ("main" if empty).
	defaultBranch string
	// pushBeforeMerge adds a commit to a pull request's head just before a
	// merge is checked, as if someone pushed after gh-agent read the PR.
	pushBeforeMerge bool
	// mergeRefusal, when set, makes every merge answer 405 with this message.
	mergeRefusal    string
	tradeRestricted bool
}

type fakeRepo struct {
	owner, name    string
	private        bool
	workflowRead   bool
	secretScanning bool
	rulesets       []string
	pulls          []*fakePull
	comments       []string
	defaultBranch  string
	// Merge methods the repository allows; hideMergeSettings leaves them
	// out, as GitHub does for tokens without Contents: write.
	allowRebase, allowSquash, allowMerge bool
	hideMergeSettings                    bool
}

type fakePull struct {
	Stack  map[string]any
	Number int
	Title  string
	Body   string
	Head   string
	Base   string
	State  string
	Draft  bool
	Labels []string
	Merged bool
	// MergeMethod is the method the pull request was merged with.
	MergeMethod string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, root: t.TempDir(), login: "alice", repos: map[string]*fakeRepo{}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return f
}

// testPolicy is the default policy with repo creation turned on, since the
// end-to-end tests start by creating a repository.
func testPolicy() *policy.Policy {
	p := policy.Default()
	p.Capabilities[string(policy.CapRepoCreatePrivate)] = true
	return p
}

// run invokes gh-agent in dir with a fresh process-like app.
func (f *fakeGitHub) run(dir string, pol *policy.Policy, args ...string) (string, string, int) {
	f.t.Helper()
	if pol == nil {
		pol = testPolicy()
	}
	var out, errb bytes.Buffer
	a := &app{
		stdout: &out, stderr: &errb, stdin: strings.NewReader(""), dir: dir,
		apiBase: f.srv.URL, gitBase: "file://" + f.root + "/", token: "test-token", pol: pol,
	}
	code := a.run(args)
	return out.String(), errb.String(), code
}

func (f *fakeGitHub) bare(owner, name string) string {
	return filepath.Join(f.root, owner, name+".git")
}

func (f *fakeGitHub) refSHA(owner, name, branch string) string {
	out, err := gitCmd(f.bare(owner, name), "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return out
}

func (f *fakeGitHub) repo(owner, name string) *fakeRepo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repos[strings.ToLower(owner+"/"+name)]
}

func (f *fakeGitHub) sawRequest(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return false
}

// gitCmd runs git for test setup with a fixed identity and no user config.
func gitCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %v: %v: %s", args, err, errb.String())
	}
	return strings.TrimSpace(out.String()), nil
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCmd(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) { writeJSON(w, 404, map[string]string{"message": "Not Found"}) }

var repoPathRe = regexp.MustCompile(`^/repos/([^/]+)/([^/]+)(/.*)?$`)

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodDelete {
		f.t.Errorf("fake GitHub received a DELETE: %s", r.URL.Path)
	}
	if got := r.Header.Get("X-GitHub-Api-Version"); r.URL.Path != "/graphql" && got != "2026-03-10" {
		f.t.Errorf("%s used GitHub API %q, want 2026-03-10", r.URL.Path, got)
	}
	if r.Header.Get("Authorization") != "Bearer test-token" {
		writeJSON(w, 401, map[string]string{"message": "Bad credentials"})
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/user":
		writeJSON(w, 200, map[string]string{"login": f.login})
	case r.Method == "GET" && r.URL.Path == "/user/repos":
		var list []map[string]any
		for _, rp := range f.repos {
			list = append(list, f.repoJSON(rp))
		}
		writeJSON(w, 200, list)
	case r.Method == "POST" && r.URL.Path == "/user/repos":
		f.createRepo(w, body)
	case r.Method == "POST" && r.URL.Path == "/graphql":
		f.graphql(w, body)
	default:
		m := repoPathRe.FindStringSubmatch(r.URL.Path)
		if m == nil {
			f.t.Errorf("fake GitHub: unexpected %s %s", r.Method, r.URL.Path)
			notFound(w)
			return
		}
		rp := f.repos[strings.ToLower(m[1]+"/"+m[2])]
		if rp == nil {
			notFound(w)
			return
		}
		f.repoRoute(w, r, rp, m[3], body)
	}
}

func (f *fakeGitHub) repoJSON(rp *fakeRepo) map[string]any {
	m := map[string]any{
		"name": rp.name, "full_name": rp.owner + "/" + rp.name, "owner": map[string]string{"login": rp.owner},
		"private": rp.private, "default_branch": rp.defaultBranch, "html_url": "https://github.example/" + rp.owner + "/" + rp.name,
	}
	if !rp.hideMergeSettings {
		m["allow_rebase_merge"], m["allow_squash_merge"], m["allow_merge_commit"] = rp.allowRebase, rp.allowSquash, rp.allowMerge
	}
	return m
}

func (f *fakeGitHub) createRepo(w http.ResponseWriter, body []byte) {
	if f.tradeRestricted {
		writeJSON(w, 451, map[string]string{"message": "Repository creation blocked by trade controls"})
		return
	}
	var req struct {
		Name     string `json:"name"`
		Private  bool   `json:"private"`
		AutoInit bool   `json:"auto_init"`
	}
	json.Unmarshal(body, &req)
	key := strings.ToLower(f.login + "/" + req.Name)
	if f.repos[key] != nil {
		writeJSON(w, 422, map[string]string{"message": "name already exists on this account"})
		return
	}
	def := f.defaultBranch
	if def == "" {
		def = "main"
	}
	path := f.bare(f.login, req.Name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if _, err := gitCmd(f.root, "init", "--bare", "-b", def, path); err != nil {
		f.t.Error(err)
	}
	if req.AutoInit {
		blob := pipeGit(f.t, path, "# "+req.Name+"\n", "hash-object", "-w", "--stdin")
		tree := pipeGit(f.t, path, "100644 blob "+blob+"\tREADME.md\n", "mktree")
		commit := pipeGit(f.t, path, "", "commit-tree", tree, "-m", "Initial commit")
		mustGit(f.t, path, "update-ref", "refs/heads/"+def, commit)
	}
	rp := &fakeRepo{owner: f.login, name: req.Name, private: req.Private, defaultBranch: def, allowRebase: true, allowSquash: true, allowMerge: true}
	f.repos[key] = rp
	writeJSON(w, 201, f.repoJSON(rp))
}

func pipeGit(t *testing.T, dir, stdin string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

var (
	pullNumRe  = regexp.MustCompile(`^/pulls/(\d+)$`)
	pullMrgRe  = regexp.MustCompile(`^/pulls/(\d+)/merge$`)
	pullSubRe  = regexp.MustCompile(`^/pulls/(\d+)/(requested_reviewers|reviews|comments)$`)
	issueSubRe = regexp.MustCompile(`^/issues/(\d+)/(comments|labels)$`)
	commitRe   = regexp.MustCompile(`^/commits/([0-9a-f]+)/(check-runs|status)$`)
)

func (f *fakeGitHub) pullJSON(rp *fakeRepo, p *fakePull) map[string]any {
	labels := []map[string]string{}
	for _, l := range p.Labels {
		labels = append(labels, map[string]string{"name": l})
	}
	return map[string]any{
		"stack":  p.Stack,
		"number": p.Number, "node_id": fmt.Sprintf("PR_kw%d", p.Number), "title": p.Title, "body": p.Body,
		"state": p.State, "draft": p.Draft, "merged": p.Merged, "html_url": fmt.Sprintf("https://github.example/%s/%s/pull/%d", rp.owner, rp.name, p.Number),
		"head": map[string]string{"ref": p.Head, "sha": f.refSHA(rp.owner, rp.name, p.Head)}, "base": map[string]string{"ref": p.Base},
		"user": map[string]string{"login": f.login}, "labels": labels,
	}
}

func (f *fakeGitHub) findPull(rp *fakeRepo, n string) *fakePull {
	num, _ := strconv.Atoi(n)
	for _, p := range rp.pulls {
		if p.Number == num {
			return p
		}
	}
	return nil
}

func (f *fakeGitHub) repoRoute(w http.ResponseWriter, r *http.Request, rp *fakeRepo, rest string, body []byte) {
	method := r.Method
	switch {
	case rest == "" && method == "GET":
		writeJSON(w, 200, f.repoJSON(rp))
	case rest == "" && method == "PATCH":
		rp.secretScanning = strings.Contains(string(body), `"enabled"`)
		writeJSON(w, 200, f.repoJSON(rp))
	case strings.HasPrefix(rest, "/git/ref/heads/") && method == "GET":
		branch := strings.TrimPrefix(rest, "/git/ref/heads/")
		if out, _ := gitCmd(f.bare(rp.owner, rp.name), "for-each-ref", "refs/heads"); out == "" {
			writeJSON(w, 409, map[string]string{"message": "Git Repository is empty."})
			return
		}
		sha := f.refSHA(rp.owner, rp.name, branch)
		if sha == "" {
			notFound(w)
			return
		}
		writeJSON(w, 200, map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"sha": sha, "type": "commit"}})
	case (rest == "/issues" || rest == "/issues/90") && method == "GET":
		issue := map[string]any{
			"number": 90, "title": "A real issue", "state": "open",
			"issue_dependencies_summary": map[string]int{"blocked_by": 2, "blocking": 3, "total_blocked_by": 5, "total_blocking": 6},
			"sub_issues_summary":         map[string]int{"completed": 4, "total": 7, "percent_completed": 57},
		}
		if rest == "/issues/90" {
			writeJSON(w, 200, issue)
			return
		}
		// The issues API also returns pull requests; gh-agent must filter them out.
		writeJSON(w, 200, []map[string]any{
			issue,
			{"number": 91, "title": "A PR", "state": "open", "pull_request": map[string]string{"url": "x"}},
		})
	case rest == "/rulesets" && method == "GET":
		list := []map[string]any{}
		for i, n := range rp.rulesets {
			list = append(list, map[string]any{"id": i + 1, "name": n, "enforcement": "active"})
		}
		writeJSON(w, 200, list)
	case rest == "/rulesets" && method == "POST":
		var req struct{ Name string }
		json.Unmarshal(body, &req)
		rp.rulesets = append(rp.rulesets, req.Name)
		writeJSON(w, 201, map[string]any{"id": len(rp.rulesets), "name": req.Name})
	case rest == "/actions/permissions/workflow" && method == "PUT":
		rp.workflowRead = strings.Contains(string(body), `"read"`)
		w.WriteHeader(204)
	case rest == "/pulls" && method == "GET":
		head, state := r.URL.Query().Get("head"), r.URL.Query().Get("state")
		list := []map[string]any{}
		for _, p := range rp.pulls {
			if (head == "" || head == rp.owner+":"+p.Head) && (state == "all" || state == p.State) {
				list = append(list, f.pullJSON(rp, p))
			}
		}
		writeJSON(w, 200, list)
	case rest == "/pulls" && method == "POST":
		var req struct {
			Title, Body, Head, Base string
			Draft                   bool
		}
		json.Unmarshal(body, &req)
		if f.refSHA(rp.owner, rp.name, req.Head) == "" {
			writeJSON(w, 422, map[string]string{"message": "Validation Failed"})
			return
		}
		p := &fakePull{Number: len(rp.pulls) + 1, Title: req.Title, Body: req.Body, Head: req.Head, Base: req.Base, State: "open", Draft: req.Draft}
		rp.pulls = append(rp.pulls, p)
		writeJSON(w, 201, f.pullJSON(rp, p))
	case pullNumRe.MatchString(rest):
		p := f.findPull(rp, pullNumRe.FindStringSubmatch(rest)[1])
		if p == nil {
			notFound(w)
			return
		}
		if method == "PATCH" {
			var req map[string]string
			json.Unmarshal(body, &req)
			for k, v := range req {
				switch k {
				case "title":
					p.Title = v
				case "body":
					p.Body = v
				case "base":
					p.Base = v
				case "state":
					p.State = v
				}
			}
		}
		writeJSON(w, 200, f.pullJSON(rp, p))
	case pullMrgRe.MatchString(rest) && method == "PUT":
		p := f.findPull(rp, pullMrgRe.FindStringSubmatch(rest)[1])
		if p == nil {
			notFound(w)
			return
		}
		f.merge(w, rp, p, body)
	case pullSubRe.MatchString(rest):
		writeJSON(w, map[string]int{"GET": 200, "POST": 201}[method], []any{})
	case issueSubRe.MatchString(rest):
		m := issueSubRe.FindStringSubmatch(rest)
		switch {
		case m[2] == "comments" && method == "POST":
			var req struct{ Body string }
			json.Unmarshal(body, &req)
			rp.comments = append(rp.comments, req.Body)
			writeJSON(w, 201, map[string]any{"id": len(rp.comments), "body": req.Body, "html_url": "https://github.example/c"})
		case m[2] == "labels" && method == "POST":
			var req struct{ Labels []string }
			json.Unmarshal(body, &req)
			if p := f.findPull(rp, m[1]); p != nil {
				p.Labels = append(p.Labels, req.Labels...)
			}
			writeJSON(w, 200, []any{})
		default:
			writeJSON(w, 200, []any{})
		}
	case rest == "/actions/runs" && method == "GET":
		writeJSON(w, 200, map[string]any{"workflow_runs": []map[string]string{{"name": "CI", "status": "completed", "conclusion": "failure"}}})
	case commitRe.MatchString(rest):
		if commitRe.FindStringSubmatch(rest)[2] == "check-runs" && f.fineGrained {
			w.Header().Set("X-Accepted-GitHub-Permissions", "checks=read")
			writeJSON(w, 403, map[string]string{"message": "Resource not accessible by personal access token"})
		} else if commitRe.FindStringSubmatch(rest)[2] == "check-runs" {
			writeJSON(w, 200, map[string]any{"total_count": 1, "check_runs": []map[string]string{{"name": "build", "status": "completed", "conclusion": "success"}}})
		} else {
			writeJSON(w, 200, map[string]any{"state": "success", "statuses": []any{}})
		}
	default:
		f.t.Errorf("fake GitHub: unexpected %s /repos/%s/%s%s", method, rp.owner, rp.name, rest)
		notFound(w)
	}
}

// merge answers PUT /pulls/{n}/merge the way GitHub does, and really moves
// the base branch in the bare repository. Every method lands as one new
// commit on the base with the merged tree, which is all the tests look at.
func (f *fakeGitHub) merge(w http.ResponseWriter, rp *fakeRepo, p *fakePull, body []byte) {
	var req struct {
		MergeMethod string `json:"merge_method"`
		SHA         string `json:"sha"`
	}
	json.Unmarshal(body, &req)
	bare := f.bare(rp.owner, rp.name)
	if f.pushBeforeMerge {
		head := f.refSHA(rp.owner, rp.name, p.Head)
		tree := mustGit(f.t, bare, "rev-parse", head+"^{tree}")
		next := pipeGit(f.t, bare, "", "commit-tree", tree, "-p", head, "-m", "Pushed after the check")
		mustGit(f.t, bare, "update-ref", "refs/heads/"+p.Head, next)
	}
	head, base := f.refSHA(rp.owner, rp.name, p.Head), f.refSHA(rp.owner, rp.name, p.Base)
	switch {
	case p.State != "open" || p.Draft:
		writeJSON(w, 405, map[string]string{"message": "Pull Request is not mergeable"})
		return
	case f.mergeRefusal != "":
		writeJSON(w, 405, map[string]string{"message": f.mergeRefusal})
		return
	case req.SHA != "" && req.SHA != head:
		writeJSON(w, 409, map[string]string{"message": "Head branch was modified. Review and try the merge again."})
		return
	}
	tree, err := gitCmd(bare, "merge-tree", "--write-tree", base, head)
	if err != nil {
		writeJSON(w, 405, map[string]string{"message": "Pull Request has merge conflicts"})
		return
	}
	args := []string{"commit-tree", strings.Fields(tree)[0], "-p", base}
	if req.MergeMethod == "merge" {
		args = append(args, "-p", head)
	}
	merged := pipeGit(f.t, bare, "", append(args, "-m", "Merge #"+strconv.Itoa(p.Number))...)
	mustGit(f.t, bare, "update-ref", "refs/heads/"+p.Base, merged)
	p.State, p.Merged, p.MergeMethod = "closed", true, req.MergeMethod
	writeJSON(w, 200, map[string]any{"sha": merged, "merged": true, "message": "Pull Request successfully merged"})
}

func (f *fakeGitHub) graphql(w http.ResponseWriter, body []byte) {
	var req struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	json.Unmarshal(body, &req)
	n, _ := strconv.Atoi(strings.TrimPrefix(req.Variables["id"], "PR_kw"))
	for _, rp := range f.repos {
		for _, p := range rp.pulls {
			if p.Number == n {
				p.Draft = strings.Contains(req.Query, "convertPullRequestToDraft")
			}
		}
	}
	writeJSON(w, 200, map[string]any{"data": map[string]any{}})
}
