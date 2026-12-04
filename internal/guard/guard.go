// Package guard is the last line of defense inside gh-agent: an http.RoundTripper
// that inspects every request before it leaves the process.
//
// Only requests that match an entry in the routes table below are sent. The
// table is the complete list of GitHub endpoints gh-agent can ever call. DELETE
// requests are refused unconditionally, before any matching happens.
package guard

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gh-agent/internal/policy"
)

// DeniedError means a policy or allowlist check refused an action.
type DeniedError struct {
	Reason string
	Hint   string
}

func (e *DeniedError) Error() string { return "denied: " + e.Reason }

// Deny builds a DeniedError.
func Deny(reason, hint string) *DeniedError { return &DeniedError{Reason: reason, Hint: hint} }

// Lookup answers questions the guard needs to make a decision. Implementations
// must only send read-only requests.
type Lookup interface {
	DefaultBranch(ctx context.Context, owner, repo string) (string, error)
	IsPullRequest(ctx context.Context, owner, repo string, number int) (bool, error)
	// PullNodeID returns the GraphQL ID of pull request #number.
	PullNodeID(ctx context.Context, owner, repo string, number int) (string, error)
	// PullBase returns the base branch of pull request #number, read fresh
	// (never cached), since a pull request's base can be changed.
	PullBase(ctx context.Context, owner, repo string, number int) (string, error)
	// CreatedThisRun reports whether this process created owner/repo.
	CreatedThisRun(owner, repo string) bool
}

// Target names the pull request a GraphQL request acts on. GraphQL URLs carry
// no repository, so callers attach it to the request context and the guard
// checks it against the policy and against GitHub's own ID for that PR.
type Target struct {
	Owner, Repo string
	Number      int
}

type targetKey struct{}

// WithTarget attaches the pull request a GraphQL request acts on.
func WithTarget(ctx context.Context, t Target) context.Context {
	return context.WithValue(ctx, targetKey{}, t)
}

// Guard enforces the allowlist and policy on outgoing requests.
type Guard struct {
	Base    http.RoundTripper
	BaseURL *url.URL
	Policy  *policy.Policy
	Lookup  Lookup
}

// GraphQL documents gh-agent may send, byte-for-byte. GraphQL can express any
// mutation, so only these exact strings are accepted.
const (
	GQLMarkReady = `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { number isDraft } } }`
	GQLToDraft   = `mutation($id: ID!) { convertPullRequestToDraft(input: {pullRequestId: $id}) { pullRequest { number isDraft } } }`
)

var graphqlOps = map[string]policy.Capability{
	GQLMarkReady: policy.CapPREdit,
	GQLToDraft:   policy.CapPREdit,
}

type params struct {
	owner, repo, org, rest string
	n                      int
}

func (p params) full() string { return p.owner + "/" + p.repo }

type checkFunc func(g *Guard, r *http.Request, p params, body []byte) error

type route struct {
	method string
	path   string // segments; {owner} {repo} {org} {n} are placeholders, {rest} matches 1+ trailing segments
	caps   []policy.Capability
	write  bool
	check  checkFunc
	parts  []string
}

var (
	read       = []policy.Capability{policy.CapRead}
	createRepo = []policy.Capability{policy.CapRepoCreatePrivate, policy.CapRepoCreatePublic}
	protect    = []policy.Capability{policy.CapRepoProtect, policy.CapRepoCreatePrivate, policy.CapRepoCreatePublic}
	prUpdate   = []policy.Capability{policy.CapPREdit, policy.CapPRClose, policy.CapPRReopen}
)

// routes is the complete allowlist.
var routes = []*route{
	// Identity lookup. Always allowed: gh-agent needs to know who "@me" is.
	{method: "GET", path: "/user"},

	// Read-only.
	{method: "GET", path: "/user/repos", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/git/ref/{rest}", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/rulesets", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/pulls", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/pulls/{n}", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/pulls/{n}/comments", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/pulls/{n}/reviews", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/pulls/{n}/files", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/issues", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/issues/{n}", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/issues/{n}/comments", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/commits/{rest}/check-runs", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/commits/{rest}/status", caps: read},
	{method: "GET", path: "/repos/{owner}/{repo}/actions/runs", caps: read},

	// Repository creation and (additive-only) protection.
	{method: "POST", path: "/user/repos", caps: createRepo, write: true, check: checkCreateUserRepo},
	{method: "POST", path: "/orgs/{org}/repos", caps: createRepo, write: true, check: checkCreateOrgRepo},
	{method: "POST", path: "/repos/{owner}/{repo}/rulesets", caps: protect, write: true, check: checkRuleset},
	{method: "PUT", path: "/repos/{owner}/{repo}/actions/permissions/workflow", caps: protect, write: true, check: checkWorkflowPerms},
	{method: "PATCH", path: "/repos/{owner}/{repo}", caps: protect, write: true, check: checkRepoPatch},

	// Pull requests.
	{method: "POST", path: "/repos/{owner}/{repo}/pulls", caps: []policy.Capability{policy.CapPRCreate}, write: true, check: checkCreatePull},
	{method: "PATCH", path: "/repos/{owner}/{repo}/pulls/{n}", caps: prUpdate, write: true, check: checkUpdatePull},
	// Only the synchronous merge endpoint: merge-async accepts bypass_rules.
	{method: "PUT", path: "/repos/{owner}/{repo}/pulls/{n}/merge", caps: []policy.Capability{policy.CapPRMerge}, write: true, check: checkMergePull},
	{method: "POST", path: "/repos/{owner}/{repo}/pulls/{n}/requested_reviewers", caps: []policy.Capability{policy.CapPREdit}, write: true, check: keysOnly("reviewers", "team_reviewers")},
	{method: "POST", path: "/repos/{owner}/{repo}/issues/{n}/comments", caps: []policy.Capability{policy.CapPRComment}, write: true, check: onPR(keysOnly("body"))},
	{method: "POST", path: "/repos/{owner}/{repo}/issues/{n}/labels", caps: []policy.Capability{policy.CapPREdit}, write: true, check: onPR(keysOnly("labels"))},
	{method: "POST", path: "/repos/{owner}/{repo}/issues/{n}/assignees", caps: []policy.Capability{policy.CapPREdit}, write: true, check: onPR(keysOnly("assignees"))},

	// GraphQL, restricted to the exact documents in graphqlOps.
	{method: "POST", path: "/graphql", write: true, check: checkGraphQL},
}

func init() {
	for _, r := range routes {
		r.parts = strings.Split(strings.TrimPrefix(r.path, "/"), "/")
	}
}

// Endpoints returns "METHOD /path" for every allowlisted route.
func Endpoints() []string {
	out := make([]string, len(routes))
	for i, r := range routes {
		out[i] = r.method + " " + r.path
	}
	return out
}

// RoundTrip implements http.RoundTripper.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.Check(req); err != nil {
		return nil, err
	}
	return g.Base.RoundTrip(req)
}

// Check decides whether req may be sent.
func (g *Guard) Check(req *http.Request) error {
	if req.Method == http.MethodDelete {
		return Deny("gh-agent never sends DELETE requests", "")
	}
	if req.URL.Scheme != g.BaseURL.Scheme || req.URL.Host != g.BaseURL.Host {
		return Deny(fmt.Sprintf("request to unexpected host %s", req.URL.Host), "")
	}
	segs, err := pathSegments(req.URL, g.BaseURL.Path)
	if err != nil {
		return Deny(err.Error(), "")
	}
	rt, p, ok := match(req.Method, segs)
	if !ok {
		return Deny(fmt.Sprintf("%s /%s is not on gh-agent's allowlist", req.Method, strings.Join(segs, "/")), "")
	}
	if len(rt.caps) > 0 && !g.anyCap(rt.caps) {
		return Deny(fmt.Sprintf("capability %s is turned off", rt.caps[0]), "run `gh-agent policy` to see what is allowed")
	}
	if p.owner != "" {
		if rt.write && !g.Policy.RepoWritable(p.full()) {
			return Deny(fmt.Sprintf("repository %s is not in the policy's writable repos", p.full()), "")
		}
		if !rt.write && !g.Policy.RepoReadable(p.full()) {
			return Deny(fmt.Sprintf("repository %s is not in the policy's readable repos", p.full()), "")
		}
	}
	if rt.check == nil {
		if rt.write {
			return Deny("write route without a body check", "")
		}
		return nil
	}
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return Deny("request body cannot be inspected", "")
		}
		rc, err := req.GetBody()
		if err != nil {
			return Deny("request body cannot be inspected", "")
		}
		body, err = io.ReadAll(io.LimitReader(rc, 4<<20))
		rc.Close()
		if err != nil {
			return Deny("request body cannot be inspected", "")
		}
	}
	return rt.check(g, req, p, body)
}

func (g *Guard) anyCap(caps []policy.Capability) bool {
	for _, c := range caps {
		if g.Policy.Allows(c) {
			return true
		}
	}
	return false
}

func pathSegments(u *url.URL, basePath string) ([]string, error) {
	raw := u.EscapedPath()
	if bp := strings.TrimSuffix(basePath, "/"); bp != "" {
		if !strings.HasPrefix(raw, bp+"/") {
			return nil, fmt.Errorf("unexpected path %s", raw)
		}
		raw = strings.TrimPrefix(raw, bp)
	}
	if !strings.HasPrefix(raw, "/") {
		return nil, fmt.Errorf("unexpected path %s", raw)
	}
	parts := strings.Split(raw[1:], "/")
	for i, s := range parts {
		dec, err := url.PathUnescape(s)
		if err != nil || dec == "" || dec == "." || dec == ".." || strings.Contains(dec, "/") {
			return nil, fmt.Errorf("suspicious path %s", raw)
		}
		parts[i] = dec
	}
	return parts, nil
}

func match(method string, segs []string) (*route, params, bool) {
	for _, rt := range routes {
		if rt.method != method {
			continue
		}
		if p, ok := matchParts(rt.parts, segs); ok {
			return rt, p, true
		}
	}
	return nil, params{}, false
}

func matchParts(pattern, segs []string) (params, bool) {
	var p params
	i := 0
	for pi, part := range pattern {
		if part == "{rest}" {
			// {rest} absorbs as many segments as needed so the remaining
			// literal parts of the pattern still line up at the end.
			tail := pattern[pi+1:]
			n := len(segs) - i - len(tail)
			if n < 1 {
				return p, false
			}
			p.rest = strings.Join(segs[i:i+n], "/")
			i += n
			continue
		}
		if i >= len(segs) {
			return p, false
		}
		s := segs[i]
		switch part {
		case "{owner}":
			p.owner = s
		case "{repo}":
			p.repo = s
		case "{org}":
			p.org = s
		case "{n}":
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 || strconv.Itoa(n) != s {
				return p, false
			}
			p.n = n
		default:
			if part != s {
				return p, false
			}
		}
		i++
	}
	return p, i == len(segs)
}

// ---- body checks ----

func object(body []byte) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, Deny("request body is not a JSON object", "")
	}
	return m, nil
}

func onlyKeys(m map[string]json.RawMessage, allowed ...string) error {
	for k := range m {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			return Deny(fmt.Sprintf("field %q is not allowed in this request", k), "")
		}
	}
	return nil
}

func keysOnly(allowed ...string) checkFunc {
	return func(_ *Guard, _ *http.Request, _ params, body []byte) error {
		m, err := object(body)
		if err != nil {
			return err
		}
		return onlyKeys(m, allowed...)
	}
}

func str(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func onPR(next checkFunc) checkFunc {
	return func(g *Guard, r *http.Request, p params, body []byte) error {
		isPR, err := g.Lookup.IsPullRequest(r.Context(), p.owner, p.repo, p.n)
		if err != nil {
			return Deny(fmt.Sprintf("could not confirm #%d is a pull request: %v", p.n, err), "")
		}
		if !isPR {
			return Deny(fmt.Sprintf("#%d is an issue, not a pull request; gh-agent only acts on pull requests", p.n), "")
		}
		return next(g, r, p, body)
	}
}

func checkCreateUserRepo(g *Guard, r *http.Request, p params, body []byte) error {
	if g.Policy.Me == "" {
		return Deny("cannot create a repository before the token's user is known", "")
	}
	return checkCreateRepo(g, g.Policy.Me, body)
}

func checkCreateOrgRepo(g *Guard, r *http.Request, p params, body []byte) error {
	return checkCreateRepo(g, p.org, body)
}

func checkCreateRepo(g *Guard, owner string, body []byte) error {
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "name", "description", "private", "auto_init"); err != nil {
		return err
	}
	name, _ := str(m, "name")
	if err := policy.ValidRepoName(name); err != nil {
		return Deny(err.Error(), "")
	}
	private := false
	if raw, ok := m["private"]; ok {
		if json.Unmarshal(raw, &private) != nil {
			return Deny("field \"private\" must be a boolean", "")
		}
	}
	if private && !g.Policy.Allows(policy.CapRepoCreatePrivate) {
		return Deny("creating private repositories is turned off (repo_create_private)", "")
	}
	if !private && !g.Policy.Allows(policy.CapRepoCreatePublic) {
		return Deny("creating public repositories is turned off (repo_create_public)", "create it as private instead")
	}
	if !g.Policy.CanCreateIn(owner) {
		return Deny(fmt.Sprintf("repositories may not be created under %q", owner), "")
	}
	if !g.Policy.RepoWritable(owner + "/" + name) {
		return Deny(fmt.Sprintf("%s/%s does not match the policy's writable repos", owner, name), "")
	}
	return nil
}

// protectAllowed: protections may be added to any writable repo with
// repo_protect, or to a repo this same run just created.
func (g *Guard) protectAllowed(p params) error {
	if g.Policy.Allows(policy.CapRepoProtect) || g.Lookup.CreatedThisRun(p.owner, p.repo) {
		return nil
	}
	return Deny("changing protections on an existing repository needs repo_protect", "")
}

// checkRuleset only lets through rulesets that add restrictions.
func checkRuleset(g *Guard, r *http.Request, p params, body []byte) error {
	if err := g.protectAllowed(p); err != nil {
		return err
	}
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "name", "target", "enforcement", "bypass_actors", "conditions", "rules"); err != nil {
		return err
	}
	var rs struct {
		Name         string            `json:"name"`
		Target       string            `json:"target"`
		Enforcement  string            `json:"enforcement"`
		BypassActors []json.RawMessage `json:"bypass_actors"`
		Rules        []struct {
			Type string `json:"type"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(body, &rs); err != nil {
		return Deny("malformed ruleset", "")
	}
	if !strings.HasPrefix(rs.Name, "gh-agent:") || rs.Target != "branch" || rs.Enforcement != "active" || len(rs.BypassActors) > 0 || len(rs.Rules) == 0 {
		return Deny("only gh-agent's own restrictive rulesets may be created", "")
	}
	for _, rule := range rs.Rules {
		switch rule.Type {
		case "deletion", "non_fast_forward", "pull_request":
		default:
			return Deny(fmt.Sprintf("ruleset rule type %q is not allowed", rule.Type), "")
		}
	}
	return nil
}

func checkWorkflowPerms(g *Guard, r *http.Request, p params, body []byte) error {
	if err := g.protectAllowed(p); err != nil {
		return err
	}
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "default_workflow_permissions", "can_approve_pull_request_reviews"); err != nil {
		return err
	}
	if v, _ := str(m, "default_workflow_permissions"); v != "read" {
		return Deny("workflow permissions may only be lowered to read", "")
	}
	if raw, ok := m["can_approve_pull_request_reviews"]; ok && string(raw) != "false" {
		return Deny("workflows may not be allowed to approve pull requests", "")
	}
	return nil
}

// checkRepoPatch only allows turning security features on.
func checkRepoPatch(g *Guard, r *http.Request, p params, body []byte) error {
	if err := g.protectAllowed(p); err != nil {
		return err
	}
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "security_and_analysis"); err != nil {
		return err
	}
	var sa map[string]json.RawMessage
	if json.Unmarshal(m["security_and_analysis"], &sa) != nil {
		return Deny("malformed security_and_analysis", "")
	}
	if err := onlyKeys(sa, "secret_scanning", "secret_scanning_push_protection"); err != nil {
		return err
	}
	for _, v := range sa {
		var s struct {
			Status string `json:"status"`
		}
		inner, _ := object(v)
		if inner == nil || onlyKeys(inner, "status") != nil || json.Unmarshal(v, &s) != nil || s.Status != "enabled" {
			return Deny("security features may only be enabled, never disabled", "")
		}
	}
	return nil
}

func checkCreatePull(g *Guard, r *http.Request, p params, body []byte) error {
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "title", "body", "head", "base", "draft", "maintainer_can_modify"); err != nil {
		return err
	}
	head, _ := str(m, "head")
	if o, b, ok := strings.Cut(head, ":"); ok {
		if !strings.EqualFold(o, p.owner) {
			return Deny("pull requests from other accounts' forks are not supported", "")
		}
		head = b
	}
	if err := policy.ValidBranchName(head); err != nil {
		return Deny(err.Error(), "")
	}
	def, err := g.Lookup.DefaultBranch(r.Context(), p.owner, p.repo)
	if err != nil {
		return Deny(fmt.Sprintf("could not look up the default branch: %v", err), "")
	}
	if prot, why := g.Policy.BranchProtected(head, def); prot {
		return Deny(fmt.Sprintf("a pull request's head cannot be %s", why), "")
	}
	return nil
}

func checkUpdatePull(g *Guard, r *http.Request, p params, body []byte) error {
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "title", "body", "base", "state", "maintainer_can_modify"); err != nil {
		return err
	}
	for _, k := range []string{"title", "body", "base", "maintainer_can_modify"} {
		if _, ok := m[k]; ok && !g.Policy.Allows(policy.CapPREdit) {
			return Deny("editing pull requests is turned off (pr_edit)", "")
		}
	}
	if _, ok := m["state"]; ok {
		state, _ := str(m, "state")
		switch state {
		case "closed":
			if !g.Policy.Allows(policy.CapPRClose) {
				return Deny("closing pull requests is turned off (pr_close)", "")
			}
		case "open":
			if !g.Policy.Allows(policy.CapPRReopen) {
				return Deny("reopening pull requests is turned off (pr_reopen)", "")
			}
		default:
			return Deny(fmt.Sprintf("unknown pull request state %q", state), "")
		}
	}
	return nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// checkMergePull refuses a merge unless it names a method and the head commit
// it expects, and the pull request's current base is not a protected merge
// base. Whether the head still matches is left to GitHub, which answers 409.
func checkMergePull(g *Guard, r *http.Request, p params, body []byte) error {
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "merge_method", "sha"); err != nil {
		return err
	}
	method, _ := str(m, "merge_method")
	if !slices.Contains(policy.MergeMethods, method) {
		return Deny(fmt.Sprintf("merge_method must be one of %s, got %q", strings.Join(policy.MergeMethods, ", "), method), "merge with gh-agent pr merge [--method ...]")
	}
	if sha, _ := str(m, "sha"); !shaRe.MatchString(sha) {
		return Deny("a merge must name the head commit it expects (sha, 40 lowercase hex characters)", "merge with gh-agent pr merge, which sends the head it checked")
	}
	base, err := g.Lookup.PullBase(r.Context(), p.owner, p.repo, p.n)
	if err != nil {
		return Deny(fmt.Sprintf("could not look up pull request #%d's base branch: %v", p.n, err), "check the number with gh-agent pr view, then retry; if it keeps failing, run gh-agent auth status")
	}
	def, err := g.Lookup.DefaultBranch(r.Context(), p.owner, p.repo)
	if err != nil {
		return Deny(fmt.Sprintf("could not look up the default branch: %v", err), "retry; if it keeps failing, run gh-agent auth status")
	}
	if prot, why := g.Policy.MergeBaseProtected(base, def); prot {
		return Deny(fmt.Sprintf("pull request #%d cannot be merged into %q: it is %s", p.n, base, why), "a human merges into protected branches; leave the pull request open for them")
	}
	return nil
}

func checkGraphQL(g *Guard, r *http.Request, p params, body []byte) error {
	m, err := object(body)
	if err != nil {
		return err
	}
	if err := onlyKeys(m, "query", "variables"); err != nil {
		return err
	}
	q, _ := str(m, "query")
	c, ok := graphqlOps[q]
	if !ok {
		return Deny("this GraphQL operation is not on gh-agent's allowlist", "")
	}
	if !g.Policy.Allows(c) {
		return Deny(fmt.Sprintf("capability %s is turned off", c), "")
	}
	var vars map[string]json.RawMessage
	if json.Unmarshal(m["variables"], &vars) != nil || onlyKeys(vars, "id") != nil {
		return Deny("unexpected GraphQL variables", "")
	}
	id, _ := str(vars, "id")
	if !isPullRequestNodeID(id) {
		return Deny("GraphQL operations may only target pull requests", "")
	}
	t, ok := r.Context().Value(targetKey{}).(Target)
	if !ok || t.Number <= 0 {
		return Deny("GraphQL request does not name its repository", "")
	}
	full := t.Owner + "/" + t.Repo
	if !g.Policy.RepoWritable(full) {
		return Deny(fmt.Sprintf("repository %s is not in the policy's writable repos", full), "")
	}
	actual, err := g.Lookup.PullNodeID(r.Context(), t.Owner, t.Repo, t.Number)
	if err != nil {
		return Deny(fmt.Sprintf("could not look up pull request #%d: %v", t.Number, err), "")
	}
	if actual != id {
		return Deny("GraphQL ID does not belong to the named pull request", "")
	}
	return nil
}

func isPullRequestNodeID(id string) bool {
	if strings.HasPrefix(id, "PR_") && len(id) > 3 {
		return true
	}
	// Legacy global IDs are base64 of "<len>:PullRequest<id>".
	dec, err := base64.StdEncoding.DecodeString(id)
	return err == nil && strings.Contains(string(dec), ":PullRequest")
}
