package guard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gh-agent/internal/policy"
)

type fakeLookup struct {
	prs     map[int]bool
	bases   map[int]string // pull request number -> base branch
	created string
}

func (f fakeLookup) PullBase(_ context.Context, _, _ string, n int) (string, error) {
	b, ok := f.bases[n]
	if !ok {
		return "", fmt.Errorf("no pull request #%d", n)
	}
	return b, nil
}

func (f fakeLookup) PullNodeID(_ context.Context, owner, repo string, n int) (string, error) {
	return fmt.Sprintf("PR_%s_%s_%d", owner, repo, n), nil
}
func (f fakeLookup) CreatedThisRun(owner, repo string) bool { return owner+"/"+repo == f.created }

func (f fakeLookup) DefaultBranch(context.Context, string, string) (string, error) {
	return "trunk", nil
}
func (f fakeLookup) IsPullRequest(_ context.Context, _, _ string, n int) (bool, error) {
	return f.prs[n], nil
}

type okTransport struct{ sent []string }

func (o *okTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	o.sent = append(o.sent, r.Method+" "+r.URL.Path)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
}

func newGuard(mut func(*policy.Policy)) (*Guard, *okTransport) {
	p := policy.Default()
	p.Me = "alice"
	p.ReadOnlyRepos = []string{"golang/*"}
	p.Capabilities[string(policy.CapRepoCreatePrivate)] = true
	if mut != nil {
		mut(p)
	}
	base, _ := url.Parse("https://api.github.com")
	ot := &okTransport{}
	return &Guard{Base: ot, BaseURL: base, Policy: p, Lookup: fakeLookup{prs: map[int]bool{1: true}}}, ot
}

func allCaps(p *policy.Policy) {
	for _, c := range policy.Catalog {
		p.Capabilities[string(c.Name)] = true
	}
}

func req(method, rawURL, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r, _ = http.NewRequest(method, rawURL, nil)
	} else {
		r, _ = http.NewRequest(method, rawURL, bytes.NewReader([]byte(body)))
	}
	return r
}

const api = "https://api.github.com"

func expectDenied(t *testing.T, g *Guard, method, path, body string) {
	t.Helper()
	err := g.Check(req(method, api+path, body))
	var d *DeniedError
	if !errors.As(err, &d) {
		t.Errorf("%s %s %s: allowed, want denied", method, path, body)
	}
}

func expectAllowed(t *testing.T, g *Guard, method, path, body string) {
	t.Helper()
	if err := g.Check(req(method, api+path, body)); err != nil {
		t.Errorf("%s %s %s: %v, want allowed", method, path, body, err)
	}
}

func TestDeleteIsAlwaysDenied(t *testing.T) {
	g, ot := newGuard(allCaps)
	for _, p := range []string{
		"/repos/alice/x", "/repos/alice/x/git/refs/heads/feature", "/repos/alice/x/issues/comments/1",
		"/repos/alice/x/issues/1/labels/bug", "/repos/alice/x/rulesets/1", "/user/repos",
	} {
		resp, err := g.RoundTrip(req("DELETE", api+p, ""))
		if err == nil || resp != nil {
			t.Errorf("DELETE %s was sent", p)
		}
	}
	if len(ot.sent) != 0 {
		t.Errorf("requests leaked to the network: %v", ot.sent)
	}
}

func TestDangerousEndpointsAreNotOnTheAllowlist(t *testing.T) {
	g, _ := newGuard(allCaps)
	cases := []struct{ method, path, body string }{
		{"PUT", "/repos/alice/x/pulls/1/merge-async", `{"merge_method":"squash","bypass_rules":true}`},
		{"POST", "/repos/alice/x/merges", `{"base":"main","head":"x"}`},
		{"PUT", "/repos/alice/x/contents/README.md", `{"message":"m","content":"eA=="}`},
		{"PATCH", "/repos/alice/x/git/refs/heads/main", `{"sha":"` + strings.Repeat("a", 40) + `","force":true}`},
		{"POST", "/repos/alice/x/git/refs", `{"ref":"refs/heads/x","sha":"` + strings.Repeat("a", 40) + `"}`},
		{"GET", "/repos/alice/x/branches", ``},
		{"POST", "/repos/alice/x/git/commits", `{}`},
		{"PUT", "/repos/alice/x/collaborators/mallory", `{}`},
		{"POST", "/repos/alice/x/hooks", `{}`},
		{"POST", "/repos/alice/x/keys", `{}`},
		{"PUT", "/repos/alice/x/actions/secrets/X", `{}`},
		{"POST", "/repos/alice/x/transfer", `{}`},
		{"POST", "/repos/alice/x/forks", `{}`},
		{"POST", "/gists", `{}`},
		{"PUT", "/repos/alice/x/rulesets/1", `{}`},
		{"PUT", "/repos/alice/x/branches/main/protection", `{}`},
		{"POST", "/repos/alice/x/issues", `{"title":"t"}`},
		{"POST", "/repos/alice/x/releases", `{}`},
		{"POST", "/repos/alice/x/actions/workflows/ci.yml/dispatches", `{}`},
		{"PATCH", "/repos/alice/x/issues/comments/5", `{"body":""}`},
		{"PATCH", "/user", `{}`},
	}
	for _, c := range cases {
		expectDenied(t, g, c.method, c.path, c.body)
	}
}

func TestHostAndPathTricks(t *testing.T) {
	g, _ := newGuard(allCaps)
	for _, u := range []string{
		"https://evil.example/user",
		"http://api.github.com/user",
		api + "/repos/alice/x/../../user/repos",
		api + "/repos/alice/x/pulls/1%2F..%2F..",
		api + "/repos/alice/x/",
		api + "//user",
	} {
		if err := g.Check(req("GET", u, "")); err == nil {
			t.Errorf("GET %s allowed", u)
		}
	}
}

func TestRepoAllowlist(t *testing.T) {
	g, _ := newGuard(nil)
	expectAllowed(t, g, "GET", "/repos/alice/x", "")
	expectAllowed(t, g, "GET", "/repos/golang/go/pulls", "")
	expectDenied(t, g, "GET", "/repos/bob/x", "")
	expectDenied(t, g, "POST", "/repos/golang/go/pulls", `{"title":"t","head":"f","base":"master"}`)
	expectDenied(t, g, "POST", "/repos/bob/x/pulls", `{"title":"t","head":"f","base":"main"}`)
}

func TestReadCapabilityOff(t *testing.T) {
	g, _ := newGuard(func(p *policy.Policy) { p.Capabilities["read"] = false })
	expectDenied(t, g, "GET", "/repos/alice/x/pulls", "")
	expectAllowed(t, g, "GET", "/user", "") // identity lookup still works
}

func TestCreateRepoOffByDefault(t *testing.T) {
	g, _ := newGuard(func(p *policy.Policy) { *p = *policy.Default(); p.Me = "alice" })
	expectDenied(t, g, "POST", "/user/repos", `{"name":"demo","private":true}`)
}

func TestCreateRepo(t *testing.T) {
	g, _ := newGuard(nil)
	expectAllowed(t, g, "POST", "/user/repos", `{"name":"demo","private":true,"auto_init":true}`)
	expectDenied(t, g, "POST", "/user/repos", `{"name":"demo","private":false}`)
	expectDenied(t, g, "POST", "/user/repos", `{"name":"demo"}`) // GitHub defaults to public
	expectDenied(t, g, "POST", "/user/repos", `{"name":"demo","private":true,"visibility":"public"}`)
	expectDenied(t, g, "POST", "/orgs/acme/repos", `{"name":"demo","private":true}`)
	g2, _ := newGuard(func(p *policy.Policy) { p.Repos = []string{"@me/agent-*"} })
	expectDenied(t, g2, "POST", "/user/repos", `{"name":"demo","private":true}`)
	expectAllowed(t, g2, "POST", "/user/repos", `{"name":"agent-demo","private":true}`)
}

func TestRepoSettingsOnlyAddSecurity(t *testing.T) {
	g, _ := newGuard(nil)
	g.Lookup = fakeLookup{created: "alice/x"}
	on := `{"security_and_analysis":{"secret_scanning":{"status":"enabled"},"secret_scanning_push_protection":{"status":"enabled"}}}`
	expectAllowed(t, g, "PATCH", "/repos/alice/x", on)
	expectDenied(t, g, "PATCH", "/repos/alice/x", `{"private":false}`)
	expectDenied(t, g, "PATCH", "/repos/alice/x", `{"name":"renamed"}`)
	expectDenied(t, g, "PATCH", "/repos/alice/x", `{"archived":true}`)
	expectDenied(t, g, "PATCH", "/repos/alice/x", `{"security_and_analysis":{"secret_scanning":{"status":"disabled"}}}`)
	expectAllowed(t, g, "PUT", "/repos/alice/x/actions/permissions/workflow", `{"default_workflow_permissions":"read","can_approve_pull_request_reviews":false}`)
	expectDenied(t, g, "PUT", "/repos/alice/x/actions/permissions/workflow", `{"default_workflow_permissions":"write"}`)
	expectDenied(t, g, "PUT", "/repos/alice/x/actions/permissions/workflow", `{"default_workflow_permissions":"read","can_approve_pull_request_reviews":true}`)
}

func TestRulesetsMustOnlyRestrict(t *testing.T) {
	g, _ := newGuard(func(p *policy.Policy) { p.Capabilities["repo_protect"] = true })
	good := `{"name":"gh-agent: x","target":"branch","enforcement":"active","bypass_actors":[],"conditions":{},"rules":[{"type":"deletion"},{"type":"non_fast_forward"}]}`
	expectAllowed(t, g, "POST", "/repos/alice/x/rulesets", good)
	for _, bad := range []string{
		strings.Replace(good, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}]`, 1),
		strings.Replace(good, `"active"`, `"disabled"`, 1),
		strings.Replace(good, `"gh-agent: x"`, `"mine"`, 1),
		strings.Replace(good, `"deletion"`, `"update"`, 1),
		strings.Replace(good, `"branch"`, `"push"`, 1),
	} {
		expectDenied(t, g, "POST", "/repos/alice/x/rulesets", bad)
	}
}

func TestPullRequests(t *testing.T) {
	g, _ := newGuard(nil)
	expectAllowed(t, g, "POST", "/repos/alice/x/pulls", `{"title":"t","head":"feature","base":"trunk"}`)
	expectAllowed(t, g, "POST", "/repos/alice/x/pulls", `{"title":"t","head":"alice:feature","base":"trunk"}`)
	expectDenied(t, g, "POST", "/repos/alice/x/pulls", `{"title":"t","head":"trunk","base":"feature"}`)
	expectDenied(t, g, "POST", "/repos/alice/x/pulls", `{"title":"t","head":"mallory:feature","base":"trunk"}`)
	expectDenied(t, g, "POST", "/repos/alice/x/pulls", `{"title":"t","head":"f","base":"trunk","issue":5}`)

	expectAllowed(t, g, "PATCH", "/repos/alice/x/pulls/1", `{"title":"new","body":"b","base":"trunk"}`)
	expectAllowed(t, g, "PATCH", "/repos/alice/x/pulls/1", `{"state":"open"}`)
	expectDenied(t, g, "PATCH", "/repos/alice/x/pulls/1", `{"state":"closed"}`) // pr_close is off by default
	expectDenied(t, g, "PATCH", "/repos/alice/x/pulls/1", `{"state":"merged"}`)

	expectAllowed(t, g, "POST", "/repos/alice/x/issues/1/comments", `{"body":"hi"}`)
	expectDenied(t, g, "POST", "/repos/alice/x/issues/2/comments", `{"body":"hi"}`) // #2 is an issue
	expectAllowed(t, g, "POST", "/repos/alice/x/issues/1/labels", `{"labels":["bug"]}`)
	expectDenied(t, g, "PUT", "/repos/alice/x/issues/1/labels", `{"labels":[]}`) // replacing would remove labels
}

func TestGraphQLExactMatch(t *testing.T) {
	g, _ := newGuard(nil)
	tg := &Target{"alice", "x", 1}
	const id = "PR_alice_x_1"
	check := func(r *http.Request, allowed bool, what string) {
		t.Helper()
		if err := g.Check(r); (err == nil) != allowed {
			t.Errorf("%s: allowed=%v, err=%v", what, allowed, err)
		}
	}
	check(gqlReq(GQLMarkReady, id, tg), true, "ready")
	check(gqlReq(GQLToDraft, id, tg), true, "draft")
	check(gqlReq(GQLMarkReady+" ", id, tg), false, "near-miss document")
	check(gqlReq(`mutation($id: ID!) { deleteRef(input: {refId: $id}) { clientMutationId } }`, "REF_x", tg), false, "deleteRef")
	check(gqlReq(GQLMarkReady, "REF_kwDOabc", tg), false, "non-PR id")
	extra := req("POST", api+"/graphql", `{"query":`+jsonString(GQLMarkReady)+`,"variables":{"id":"`+id+`","other":1}}`)
	check(extra.WithContext(WithTarget(extra.Context(), *tg)), false, "extra variables")
	g, _ = newGuard(func(p *policy.Policy) { p.Capabilities["pr_edit"] = false })
	check(gqlReq(GQLMarkReady, id, tg), false, "pr_edit off")
}

func TestEveryWriteRouteHasACheck(t *testing.T) {
	for _, r := range routes {
		if r.method != "GET" && r.check == nil {
			t.Errorf("%s %s has no body check", r.method, r.path)
		}
		if r.method == "DELETE" {
			t.Errorf("DELETE route on the allowlist: %s", r.path)
		}
	}
}

func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func gqlReq(q, id string, t *Target) *http.Request {
	r := req("POST", api+"/graphql", `{"query":`+jsonString(q)+`,"variables":{"id":"`+id+`"}}`)
	if t != nil {
		r = r.WithContext(WithTarget(r.Context(), *t))
	}
	return r
}

func TestGraphQLTargetsMustBeWritableAndMatch(t *testing.T) {
	g, _ := newGuard(nil)
	ok := &Target{"alice", "x", 1}
	if err := g.Check(gqlReq(GQLMarkReady, "PR_alice_x_1", ok)); err != nil {
		t.Errorf("matching target denied: %v", err)
	}
	for name, r := range map[string]*http.Request{
		"no target":      gqlReq(GQLMarkReady, "PR_alice_x_1", nil),
		"read-only repo": gqlReq(GQLMarkReady, "PR_golang_go_1", &Target{"golang", "go", 1}),
		"other repo":     gqlReq(GQLMarkReady, "PR_bob_x_1", &Target{"bob", "x", 1}),
		"id of other PR": gqlReq(GQLMarkReady, "PR_golang_go_1", ok),
		"mutation":       gqlReq(`mutation($id: ID!) { mergePullRequest(input: {pullRequestId: $id}) { clientMutationId } }`, "PR_alice_x_1", ok),
	} {
		if err := g.Check(r); err == nil {
			t.Errorf("%s: allowed", name)
		}
	}
}

func TestProtectionsNeedCapabilityOrNewRepo(t *testing.T) {
	rs := `{"name":"gh-agent: x","target":"branch","enforcement":"active","bypass_actors":[],"conditions":{},"rules":[{"type":"deletion"}]}`
	g, _ := newGuard(nil) // repo_protect off, repo_create_private on
	expectDenied(t, g, "POST", "/repos/alice/existing/rulesets", rs)
	expectDenied(t, g, "PUT", "/repos/alice/existing/actions/permissions/workflow", `{"default_workflow_permissions":"read"}`)
	g.Lookup = fakeLookup{created: "alice/fresh"}
	expectAllowed(t, g, "POST", "/repos/alice/fresh/rulesets", rs)
}

const headSHA = "0123456789abcdef0123456789abcdef01234567"

func mergeBody(method string) string {
	return `{"merge_method":"` + method + `","sha":"` + headSHA + `"}`
}

func mergeGuard(mut func(*policy.Policy)) (*Guard, *okTransport) {
	g, ot := newGuard(func(p *policy.Policy) {
		allCaps(p)
		if mut != nil {
			mut(p)
		}
	})
	g.Lookup = fakeLookup{prs: map[int]bool{}, bases: map[int]string{
		1: "feature/base", 2: "trunk", 3: "Trunk", 4: "main", 5: "MASTER", 6: "production", 7: "Prod",
		8: "staging", 9: "prod/eu", 10: "develop",
	}}
	return g, ot
}

func expectDeniedWith(t *testing.T, g *Guard, method, path, body, want string) {
	t.Helper()
	err := g.Check(req(method, api+path, body))
	var d *DeniedError
	if !errors.As(err, &d) {
		t.Errorf("%s %s %s: allowed, want denied", method, path, body)
		return
	}
	if !strings.Contains(d.Reason, want) {
		t.Errorf("%s %s %s: denied with %q, want it to mention %q", method, path, body, d.Reason, want)
	}
}

func TestMergeIntoUnprotectedBaseIsAllowed(t *testing.T) {
	g, _ := mergeGuard(nil)
	for _, n := range []string{"1", "9", "10"} {
		for _, method := range []string{"rebase", "squash", "merge"} {
			expectAllowed(t, g, "PUT", "/repos/alice/x/pulls/"+n+"/merge", mergeBody(method))
		}
	}
}

func TestMergeIntoProtectedBaseIsDenied(t *testing.T) {
	g, ot := mergeGuard(func(p *policy.Policy) { p.MergeProtectedBases = []string{"staging"} })
	cases := map[string]string{
		"2": "the repository's default branch", // the default branch is "trunk"
		"3": "the repository's default branch",
		"4": "always protected",
		"5": "always protected",
		"6": "always protected",
		"7": "always protected",
		"8": `matches "staging"`,
	}
	for n, want := range cases {
		r := req("PUT", api+"/repos/alice/x/pulls/"+n+"/merge", mergeBody("squash"))
		if _, err := g.RoundTrip(r); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("merge of #%s: got %v, want a denial mentioning %q", n, err, want)
		}
	}
	if len(ot.sent) != 0 {
		t.Errorf("requests leaked to the network: %v", ot.sent)
	}
}

func TestMergeRequestShape(t *testing.T) {
	g, _ := mergeGuard(nil)
	path := "/repos/alice/x/pulls/1/merge"
	for body, want := range map[string]string{
		``: "not a JSON object",
		`{"merge_method":"squash","sha":"` + headSHA + `","commit_title":"x"}`:   `"commit_title" is not allowed`,
		`{"merge_method":"squash","sha":"` + headSHA + `","commit_message":"x"}`: `"commit_message" is not allowed`,
		`{"merge_method":"squash","sha":"` + headSHA + `","bypass_rules":true}`:  `"bypass_rules" is not allowed`,
		`{"merge_method":"squash"}`:                                          "head commit",
		`{"merge_method":"squash","sha":"abc"}`:                              "head commit",
		`{"merge_method":"squash","sha":"` + strings.ToUpper(headSHA) + `"}`: "head commit",
		`{"sha":"` + headSHA + `"}`:                                          "merge_method must be one of",
		`{"merge_method":"fast-forward","sha":"` + headSHA + `"}`:            "merge_method must be one of",
	} {
		expectDeniedWith(t, g, "PUT", path, body, want)
	}
}

func TestMergeNeedsCapabilityWritableRepoAndKnownPR(t *testing.T) {
	g, _ := mergeGuard(func(p *policy.Policy) { p.Capabilities[string(policy.CapPRMerge)] = false })
	expectDeniedWith(t, g, "PUT", "/repos/alice/x/pulls/1/merge", mergeBody("squash"), "pr_merge is turned off")

	g, _ = mergeGuard(nil)
	expectDeniedWith(t, g, "PUT", "/repos/golang/go/pulls/1/merge", mergeBody("squash"), "not in the policy's writable repos")
	expectDeniedWith(t, g, "PUT", "/repos/alice/x/pulls/99/merge", mergeBody("squash"), "could not look up pull request #99")
}
