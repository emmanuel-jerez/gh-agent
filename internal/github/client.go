// Package github is a small REST client covering only the endpoints gh-agent uses.
// Every request passes through guard.Guard before it is sent.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gh-agent/internal/guard"
	"gh-agent/internal/policy"
)

// DefaultAPI is the GitHub REST API root.
const DefaultAPI = "https://api.github.com"

// Client talks to GitHub through the guard.
type Client struct {
	base *url.URL
	http *http.Client // guarded
	raw  *http.Client // GET-only, unguarded; used by the guard's own lookups
	ua   string

	mu       sync.Mutex
	defaults map[string]string
	created  map[string]bool
}

// New builds a client whose requests are checked against pol.
func New(apiBase, token string, pol *policy.Policy, version string) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(apiBase, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad API URL %q", apiBase)
	}
	auth := &authTransport{token: token, host: u.Host, base: http.DefaultTransport}
	c := &Client{base: u, ua: "gh-agent/" + version, defaults: map[string]string{}, created: map[string]bool{}}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.raw = &http.Client{Transport: getOnly{auth}, Timeout: 30 * time.Second, CheckRedirect: noRedirect}
	g := &guard.Guard{Base: auth, BaseURL: u, Policy: pol, Lookup: c}
	c.http = &http.Client{Transport: g, Timeout: 90 * time.Second, CheckRedirect: noRedirect}
	return c, nil
}

type authTransport struct {
	token string
	host  string
	base  http.RoundTripper
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	if req.Body != nil && req.GetBody != nil {
		b, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		r.Body = b
	}
	if r.URL.Host == t.host && t.token != "" {
		r.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.base.RoundTrip(r)
}

type getOnly struct{ base http.RoundTripper }

func (t getOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return nil, guard.Deny("internal lookups are read-only", "")
	}
	return t.base.RoundTrip(req)
}

// APIError is a non-2xx response from GitHub.
type APIError struct {
	Status  int
	Method  string
	Path    string
	Message string
	Details []string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("GitHub API %s %s returned %d", e.Method, e.Path, e.Status)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if len(e.Details) > 0 {
		msg += " (" + strings.Join(e.Details, "; ") + ")"
	}
	return msg
}

// IsNotFound reports whether err is a 404 from GitHub.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

type request struct {
	method string
	path   string
	query  url.Values
	body   any
	accept string
}

func (c *Client) send(ctx context.Context, hc *http.Client, rq request) (*http.Response, []byte, error) {
	// rq.path is already escaped segment by segment, so parse it rather than
	// assigning it to URL.Path (which would escape it a second time).
	u, err := url.Parse(c.base.String() + rq.path)
	if err != nil {
		return nil, nil, err
	}
	if rq.query != nil {
		u.RawQuery = rq.query.Encode()
	}
	var body io.Reader
	var payload []byte
	if rq.body != nil {
		payload, err = json.Marshal(rq.body)
		if err != nil {
			return nil, nil, err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, u.String(), body)
	if err != nil {
		return nil, nil, err
	}
	if rq.accept == "" {
		rq.accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", rq.accept)
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("User-Agent", c.ua)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		var d *guard.DeniedError
		if errors.As(err, &d) {
			return nil, nil, d
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		ae := &APIError{Status: resp.StatusCode, Method: rq.method, Path: rq.path}
		if resp.StatusCode < 400 {
			ae.Message = "GitHub redirected this request; the repository was probably renamed or transferred. Update the remote URL (git remote set-url origin ...) or pass --repo with the new name"
			return resp, data, ae
		}
		var e struct {
			Message string `json:"message"`
			Errors  []struct {
				Message  string `json:"message"`
				Code     string `json:"code"`
				Field    string `json:"field"`
				Resource string `json:"resource"`
			} `json:"errors"`
		}
		if json.Unmarshal(data, &e) == nil {
			ae.Message = e.Message
			for _, d := range e.Errors {
				switch {
				case d.Message != "":
					ae.Details = append(ae.Details, d.Message)
				case d.Code != "":
					ae.Details = append(ae.Details, strings.TrimSpace(d.Resource+" "+d.Field+" "+d.Code))
				}
			}
		}
		if need := resp.Header.Get("X-Accepted-GitHub-Permissions"); need != "" && resp.StatusCode == http.StatusForbidden {
			ae.Details = append(ae.Details, "token needs permission: "+need)
		}
		return resp, data, ae
	}
	return resp, data, nil
}

func (c *Client) do(ctx context.Context, rq request, out any) error {
	_, data, err := c.send(ctx, c.http, rq)
	if err != nil {
		return err
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decoding %s %s: %w", rq.method, rq.path, err)
		}
	}
	return nil
}

func esc(s string) string { return url.PathEscape(s) }

// escRef escapes a branch name but keeps "/" as a separator, which is how
// GitHub expects ref names in URLs.
func escRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func repoPath(owner, repo string) string { return "/repos/" + esc(owner) + "/" + esc(repo) }

// ---- types ----

type Account struct {
	Login string `json:"login"`
	Type  string `json:"type,omitempty"`
}

type User struct {
	Login   string `json:"login"`
	Name    string `json:"name,omitempty"`
	HTMLURL string `json:"html_url"`
}

type Repo struct {
	Name          string  `json:"name"`
	FullName      string  `json:"full_name"`
	Owner         Account `json:"owner"`
	Private       bool    `json:"private"`
	Visibility    string  `json:"visibility,omitempty"`
	Description   string  `json:"description,omitempty"`
	DefaultBranch string  `json:"default_branch"`
	HTMLURL       string  `json:"html_url"`
	CloneURL      string  `json:"clone_url"`
	Archived      bool    `json:"archived"`
	Fork          bool    `json:"fork"`
	PushedAt      string  `json:"pushed_at,omitempty"`
	// Merge methods the repository allows. GitHub returns them only to
	// tokens with Contents: read and write, so nil means "not told".
	AllowRebaseMerge *bool `json:"allow_rebase_merge,omitempty"`
	AllowSquashMerge *bool `json:"allow_squash_merge,omitempty"`
	AllowMergeCommit *bool `json:"allow_merge_commit,omitempty"`
}

type Branch struct {
	Name   string `json:"name"`
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
	Protected bool `json:"protected"`
}

type Label struct {
	Name string `json:"name"`
}

type PRRef struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo,omitempty"`
}

type PullRequestStack struct {
	ID       int64 `json:"id,omitempty"`
	Number   int   `json:"number,omitempty"`
	Position int   `json:"position,omitempty"`
	Size     int   `json:"size,omitempty"`
	Base     PRRef `json:"base"`
}

type PullRequest struct {
	Number         int       `json:"number"`
	NodeID         string    `json:"node_id"`
	Title          string    `json:"title"`
	Body           string    `json:"body"`
	State          string    `json:"state"`
	Draft          bool      `json:"draft"`
	Merged         bool      `json:"merged"`
	Mergeable      *bool     `json:"mergeable"`
	MergeableState string    `json:"mergeable_state,omitempty"`
	HTMLURL        string    `json:"html_url"`
	User           Account   `json:"user"`
	Head           PRRef     `json:"head"`
	Base           PRRef     `json:"base"`
	Labels         []Label   `json:"labels"`
	Reviewers      []Account `json:"requested_reviewers"`
	Commits        int       `json:"commits,omitempty"`
	Additions      int       `json:"additions,omitempty"`
	Deletions      int       `json:"deletions,omitempty"`
	ChangedFiles   int       `json:"changed_files,omitempty"`
	CreatedAt      string    `json:"created_at"`
	UpdatedAt      string    `json:"updated_at"`

	Stack *PullRequestStack `json:"stack,omitempty"`
}

type Comment struct {
	ID        int64   `json:"id"`
	User      Account `json:"user"`
	Body      string  `json:"body"`
	Path      string  `json:"path,omitempty"`
	Line      *int    `json:"line,omitempty"`
	CreatedAt string  `json:"created_at"`
	HTMLURL   string  `json:"html_url"`
}

type Review struct {
	ID          int64   `json:"id"`
	User        Account `json:"user"`
	Body        string  `json:"body"`
	State       string  `json:"state"`
	SubmittedAt string  `json:"submitted_at"`
}

type CheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
}

type Status struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
}

type CombinedStatus struct {
	State    string   `json:"state"`
	Statuses []Status `json:"statuses"`
}

type Issue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	User        Account   `json:"user"`
	Labels      []Label   `json:"labels"`
	Assignees   []Account `json:"assignees"`
	Comments    int       `json:"comments"`
	HTMLURL     string    `json:"html_url"`
	CreatedAt   string    `json:"created_at"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`

	Dependencies *struct {
		BlockedBy      int `json:"blocked_by"`
		Blocking       int `json:"blocking"`
		TotalBlockedBy int `json:"total_blocked_by"`
		TotalBlocking  int `json:"total_blocking"`
	} `json:"issue_dependencies_summary,omitempty"`
	SubIssues *struct {
		Total            int `json:"total"`
		Completed        int `json:"completed"`
		PercentCompleted int `json:"percent_completed"`
	} `json:"sub_issues_summary,omitempty"`
}

type Ruleset struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Target      string `json:"target"`
	Enforcement string `json:"enforcement"`
}

// ---- lookups used by the guard (read-only, unguarded) ----

// DefaultBranch returns a repository's default branch, cached per process.
func (c *Client) DefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	key := strings.ToLower(owner + "/" + repo)
	c.mu.Lock()
	d, ok := c.defaults[key]
	c.mu.Unlock()
	if ok {
		return d, nil
	}
	var r Repo
	_, data, err := c.send(ctx, c.raw, request{method: "GET", path: repoPath(owner, repo)})
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "", fmt.Errorf("GitHub did not report a default branch for %s/%s", owner, repo)
	}
	c.remember(r)
	return r.DefaultBranch, nil
}

// IsPullRequest reports whether #number in owner/repo is a pull request.
func (c *Client) IsPullRequest(ctx context.Context, owner, repo string, number int) (bool, error) {
	_, _, err := c.send(ctx, c.raw, request{method: "GET", path: repoPath(owner, repo) + "/pulls/" + strconv.Itoa(number)})
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// PullNodeID returns the GraphQL ID of pull request #number.
func (c *Client) PullNodeID(ctx context.Context, owner, repo string, number int) (string, error) {
	_, data, err := c.send(ctx, c.raw, request{method: "GET", path: repoPath(owner, repo) + "/pulls/" + strconv.Itoa(number)})
	if err != nil {
		return "", err
	}
	var pr PullRequest
	if err := json.Unmarshal(data, &pr); err != nil {
		return "", err
	}
	return pr.NodeID, nil
}

// PullBase returns the base branch of pull request #number, read fresh from
// GitHub on every call.
func (c *Client) PullBase(ctx context.Context, owner, repo string, number int) (string, error) {
	_, data, err := c.send(ctx, c.raw, request{method: "GET", path: repoPath(owner, repo) + "/pulls/" + strconv.Itoa(number)})
	if err != nil {
		return "", err
	}
	var pr PullRequest
	if err := json.Unmarshal(data, &pr); err != nil {
		return "", err
	}
	return pr.Base.Ref, nil
}

// CreatedThisRun reports whether this client created owner/repo.
func (c *Client) CreatedThisRun(owner, repo string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.created[strings.ToLower(owner+"/"+repo)]
}

func (c *Client) remember(r Repo) {
	if r.FullName == "" || r.DefaultBranch == "" {
		return
	}
	c.mu.Lock()
	c.defaults[strings.ToLower(r.FullName)] = r.DefaultBranch
	c.mu.Unlock()
}

// ---- users & repositories ----

func (c *Client) GetUser(ctx context.Context) (*User, error) {
	var u User
	return &u, c.do(ctx, request{method: "GET", path: "/user"}, &u)
}

// TokenInfo describes the token in use.
type TokenInfo struct {
	Login   string   `json:"login"`
	Scopes  []string `json:"scopes,omitempty"` // classic tokens only
	Classic bool     `json:"classic_scopes_reported"`
	Expires string   `json:"expires,omitempty"` // set when the token has an expiry
}

// TokenInfo asks GitHub who the token belongs to and what it can do.
func (c *Client) TokenInfo(ctx context.Context) (*TokenInfo, error) {
	resp, data, err := c.send(ctx, c.http, request{method: "GET", path: "/user"})
	if err != nil {
		return nil, err
	}
	var u User
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, err
	}
	ti := &TokenInfo{Login: u.Login, Expires: resp.Header.Get("GitHub-Authentication-Token-Expiration")}
	if vals, ok := resp.Header["X-Oauth-Scopes"]; ok {
		ti.Classic = true
		for _, s := range strings.Split(strings.Join(vals, ","), ",") {
			if s = strings.TrimSpace(s); s != "" {
				ti.Scopes = append(ti.Scopes, s)
			}
		}
	}
	return ti, nil
}

func (c *Client) GetRepo(ctx context.Context, owner, repo string) (*Repo, error) {
	var r Repo
	if err := c.do(ctx, request{method: "GET", path: repoPath(owner, repo)}, &r); err != nil {
		return nil, err
	}
	c.remember(r)
	return &r, nil
}

func (c *Client) ListMyRepos(ctx context.Context, limit int, keep func(Repo) bool) ([]Repo, error) {
	q := url.Values{"sort": {"pushed"}, "affiliation": {"owner,collaborator,organization_member"}}
	return getPages(ctx, c, "/user/repos", q, limit, keep)
}

// CreateRepo creates a repository under org, or under the token's user when org is "".
func (c *Client) CreateRepo(ctx context.Context, org, name, description string, private, autoInit bool) (*Repo, error) {
	body := map[string]any{"name": name, "private": private, "auto_init": autoInit}
	if description != "" {
		body["description"] = description
	}
	path := "/user/repos"
	if org != "" {
		path = "/orgs/" + esc(org) + "/repos"
	}
	var r Repo
	if err := c.do(ctx, request{method: "POST", path: path, body: body}, &r); err != nil {
		return nil, err
	}
	c.remember(r)
	c.mu.Lock()
	c.created[strings.ToLower(r.FullName)] = true
	c.mu.Unlock()
	return &r, nil
}

func (c *Client) ListRulesets(ctx context.Context, owner, repo string) ([]Ruleset, error) {
	return getPages[Ruleset](ctx, c, repoPath(owner, repo)+"/rulesets", nil, 1000, nil)
}

func (c *Client) CreateRuleset(ctx context.Context, owner, repo string, ruleset map[string]any) error {
	return c.do(ctx, request{method: "POST", path: repoPath(owner, repo) + "/rulesets", body: ruleset}, nil)
}

func (c *Client) SetWorkflowTokenReadOnly(ctx context.Context, owner, repo string) error {
	body := map[string]any{"default_workflow_permissions": "read", "can_approve_pull_request_reviews": false}
	return c.do(ctx, request{method: "PUT", path: repoPath(owner, repo) + "/actions/permissions/workflow", body: body}, nil)
}

func (c *Client) EnableSecretScanning(ctx context.Context, owner, repo string) error {
	on := map[string]string{"status": "enabled"}
	body := map[string]any{"security_and_analysis": map[string]any{"secret_scanning": on, "secret_scanning_push_protection": on}}
	return c.do(ctx, request{method: "PATCH", path: repoPath(owner, repo), body: body}, nil)
}

// ---- branches ----

// BranchSHA returns the commit a branch points to, and whether it exists.
func (c *Client) BranchSHA(ctx context.Context, owner, repo, branch string) (string, bool, error) {
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := c.do(ctx, request{method: "GET", path: repoPath(owner, repo) + "/git/ref/heads/" + escRef(branch)}, &ref)
	if IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		var ae *APIError
		// An empty repository answers 409 "Git Repository is empty".
		if errors.As(err, &ae) && ae.Status == http.StatusConflict {
			return "", false, nil
		}
		return "", false, err
	}
	if ref.Ref != "refs/heads/"+branch {
		return "", false, nil
	}
	return ref.Object.SHA, true, nil
}

// ---- pull requests ----

func (c *Client) ListPulls(ctx context.Context, owner, repo, state, head string, limit int) ([]PullRequest, error) {
	q := url.Values{"state": {state}}
	if head != "" {
		q.Set("head", head)
	}
	return getPages[PullRequest](ctx, c, repoPath(owner, repo)+"/pulls", q, limit, nil)
}

func (c *Client) GetPull(ctx context.Context, owner, repo string, n int) (*PullRequest, error) {
	var pr PullRequest
	return &pr, c.do(ctx, request{method: "GET", path: fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), n)}, &pr)
}

func (c *Client) GetPullDiff(ctx context.Context, owner, repo string, n int) (string, error) {
	_, data, err := c.send(ctx, c.http, request{method: "GET", path: fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), n), accept: "application/vnd.github.diff"})
	return string(data), err
}

type NewPull struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft,omitempty"`
}

func (c *Client) CreatePull(ctx context.Context, owner, repo string, np NewPull) (*PullRequest, error) {
	var pr PullRequest
	return &pr, c.do(ctx, request{method: "POST", path: repoPath(owner, repo) + "/pulls", body: np}, &pr)
}

// UpdatePull sends a PATCH with the given fields (title, body, base, state).
func (c *Client) UpdatePull(ctx context.Context, owner, repo string, n int, fields map[string]any) (*PullRequest, error) {
	var pr PullRequest
	return &pr, c.do(ctx, request{method: "PATCH", path: fmt.Sprintf("%s/pulls/%d", repoPath(owner, repo), n), body: fields}, &pr)
}

// MergeResult is GitHub's answer to a merge request.
type MergeResult struct {
	SHA     string `json:"sha"`
	Merged  bool   `json:"merged"`
	Message string `json:"message"`
}

// MergePull merges pull request #n with method ("rebase", "squash", or
// "merge"), only if its head is still sha.
func (c *Client) MergePull(ctx context.Context, owner, repo string, n int, method, sha string) (*MergeResult, error) {
	var res MergeResult
	body := map[string]any{"merge_method": method, "sha": sha}
	return &res, c.do(ctx, request{method: "PUT", path: fmt.Sprintf("%s/pulls/%d/merge", repoPath(owner, repo), n), body: body}, &res)
}

func (c *Client) AddLabels(ctx context.Context, owner, repo string, n int, labels []string) error {
	return c.do(ctx, request{method: "POST", path: fmt.Sprintf("%s/issues/%d/labels", repoPath(owner, repo), n), body: map[string]any{"labels": labels}}, nil)
}

func (c *Client) AddAssignees(ctx context.Context, owner, repo string, n int, users []string) error {
	return c.do(ctx, request{method: "POST", path: fmt.Sprintf("%s/issues/%d/assignees", repoPath(owner, repo), n), body: map[string]any{"assignees": users}}, nil)
}

func (c *Client) RequestReviewers(ctx context.Context, owner, repo string, n int, users []string) error {
	return c.do(ctx, request{method: "POST", path: fmt.Sprintf("%s/pulls/%d/requested_reviewers", repoPath(owner, repo), n), body: map[string]any{"reviewers": users}}, nil)
}

func (c *Client) AddComment(ctx context.Context, owner, repo string, n int, body string) (*Comment, error) {
	var cm Comment
	return &cm, c.do(ctx, request{method: "POST", path: fmt.Sprintf("%s/issues/%d/comments", repoPath(owner, repo), n), body: map[string]string{"body": body}}, &cm)
}

func (c *Client) ListComments(ctx context.Context, owner, repo string, n int) ([]Comment, error) {
	return getPages[Comment](ctx, c, fmt.Sprintf("%s/issues/%d/comments", repoPath(owner, repo), n), nil, 1000, nil)
}

func (c *Client) ListReviewComments(ctx context.Context, owner, repo string, n int) ([]Comment, error) {
	return getPages[Comment](ctx, c, fmt.Sprintf("%s/pulls/%d/comments", repoPath(owner, repo), n), nil, 1000, nil)
}

func (c *Client) ListReviews(ctx context.Context, owner, repo string, n int) ([]Review, error) {
	return getPages[Review](ctx, c, fmt.Sprintf("%s/pulls/%d/reviews", repoPath(owner, repo), n), nil, 1000, nil)
}

func (c *Client) CheckRuns(ctx context.Context, owner, repo, sha string) ([]CheckRun, error) {
	var out struct {
		CheckRuns []CheckRun `json:"check_runs"`
	}
	err := c.do(ctx, request{method: "GET", path: fmt.Sprintf("%s/commits/%s/check-runs", repoPath(owner, repo), esc(sha)), query: url.Values{"per_page": {"100"}}}, &out)
	return out.CheckRuns, err
}

// WorkflowRun is a GitHub Actions run.
type WorkflowRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
}

// WorkflowRuns lists Actions runs for a commit. Unlike check runs, this works
// with fine-grained tokens (Actions: read).
func (c *Client) WorkflowRuns(ctx context.Context, owner, repo, sha string) ([]WorkflowRun, error) {
	var out struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	err := c.do(ctx, request{method: "GET", path: repoPath(owner, repo) + "/actions/runs", query: url.Values{"head_sha": {sha}, "per_page": {"50"}}}, &out)
	return out.Runs, err
}

func (c *Client) CombinedStatus(ctx context.Context, owner, repo, sha string) (*CombinedStatus, error) {
	var cs CombinedStatus
	return &cs, c.do(ctx, request{method: "GET", path: fmt.Sprintf("%s/commits/%s/status", repoPath(owner, repo), esc(sha))}, &cs)
}

// SetDraft converts a PR to draft (true) or marks it ready for review (false).
// SetDraft converts pull request #n to a draft (true) or marks it ready (false).
func (c *Client) SetDraft(ctx context.Context, owner, repo string, n int, nodeID string, draft bool) error {
	q := guard.GQLMarkReady
	if draft {
		q = guard.GQLToDraft
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	ctx = guard.WithTarget(ctx, guard.Target{Owner: owner, Repo: repo, Number: n})
	if err := c.do(ctx, request{method: "POST", path: "/graphql", body: map[string]any{"query": q, "variables": map[string]string{"id": nodeID}}}, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("GitHub GraphQL error: %s", out.Errors[0].Message)
	}
	return nil
}

// ---- issues (read-only) ----

// ListIssues lists issues, leaving out pull requests (which the issues API also returns).
func (c *Client) ListIssues(ctx context.Context, owner, repo, state string, limit int) ([]Issue, error) {
	q := url.Values{"state": {state}}
	return getPages(ctx, c, repoPath(owner, repo)+"/issues", q, limit, func(is Issue) bool { return is.PullRequest == nil })
}

func (c *Client) GetIssue(ctx context.Context, owner, repo string, n int) (*Issue, error) {
	var is Issue
	return &is, c.do(ctx, request{method: "GET", path: fmt.Sprintf("%s/issues/%d", repoPath(owner, repo), n)}, &is)
}

// getPages fetches a list endpoint page by page until it has limit items
// (that pass keep, if given) or runs out.
func getPages[T any](ctx context.Context, c *Client, path string, q url.Values, limit int, keep func(T) bool) ([]T, error) {
	if q == nil {
		q = url.Values{}
	}
	if limit <= 0 {
		limit = 30
	}
	per := 100
	if keep == nil && limit < per {
		per = limit
	}
	var out []T
	for page := 1; page <= 50; page++ {
		q.Set("per_page", strconv.Itoa(per))
		q.Set("page", strconv.Itoa(page))
		var batch []T
		if err := c.do(ctx, request{method: "GET", path: path, query: q}, &batch); err != nil {
			return out, err
		}
		for _, it := range batch {
			if keep == nil || keep(it) {
				out = append(out, it)
				if len(out) >= limit {
					return out, nil
				}
			}
		}
		if len(batch) < per {
			break
		}
	}
	return out, nil
}

// ---- rulesets gh-agent applies ----

// DefaultBranchRuleset requires pull requests for the default branch and
// blocks deleting it or force-pushing to it. No one can bypass it.
func DefaultBranchRuleset(requiredApprovals int) map[string]any {
	return map[string]any{
		"name":          "gh-agent: protect default branch",
		"target":        "branch",
		"enforcement":   "active",
		"bypass_actors": []any{},
		"conditions":    map[string]any{"ref_name": map[string]any{"include": []string{"~DEFAULT_BRANCH"}, "exclude": []string{}}},
		"rules": []any{
			map[string]any{"type": "deletion"},
			map[string]any{"type": "non_fast_forward"},
			map[string]any{"type": "pull_request", "parameters": map[string]any{
				"required_approving_review_count":   requiredApprovals,
				"dismiss_stale_reviews_on_push":     requiredApprovals > 0,
				"require_code_owner_review":         false,
				"require_last_push_approval":        requiredApprovals > 0,
				"required_review_thread_resolution": false,
			}},
		},
	}
}

// AllBranchesRuleset blocks deleting or force-pushing any branch.
func AllBranchesRuleset() map[string]any {
	return map[string]any{
		"name":          "gh-agent: no branch deletion or force-push",
		"target":        "branch",
		"enforcement":   "active",
		"bypass_actors": []any{},
		"conditions":    map[string]any{"ref_name": map[string]any{"include": []string{"~ALL"}, "exclude": []string{}}},
		"rules": []any{
			map[string]any{"type": "deletion"},
			map[string]any{"type": "non_fast_forward"},
		},
	}
}
