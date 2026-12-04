// Package policy decides what gh-agent is allowed to do on this machine.
//
// A policy is a list of capabilities (each one a narrow action, off or on)
// plus rules about which repositories and branches may be touched. Anything
// not described here is not possible at all: there is no generic escape hatch.
package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Capability names one narrow action the agent can be allowed to take.
type Capability string

const (
	CapRead              Capability = "read"
	CapRepoCreatePrivate Capability = "repo_create_private"
	CapRepoCreatePublic  Capability = "repo_create_public"
	CapRepoProtect       Capability = "repo_protect"
	CapPRCreate          Capability = "pr_create"
	CapPREdit            Capability = "pr_edit"
	CapPRComment         Capability = "pr_comment"
	CapPRMerge           Capability = "pr_merge"
	CapPRReopen          Capability = "pr_reopen"
	CapPRClose           Capability = "pr_close"
)

// Risk groups capabilities by how much damage misuse could cause.
type Risk string

const (
	RiskRead       Risk = "read-only"
	RiskCreate     Risk = "create"
	RiskModify     Risk = "modify"
	RiskReversible Risk = "reversible"
)

// CapInfo describes a capability for humans and agents.
type CapInfo struct {
	Name    Capability
	Risk    Risk
	Default bool
	Summary string
}

// Catalog lists every capability gh-agent knows about, in display order.
var Catalog = []CapInfo{
	{CapRead, RiskRead, true, "View repos, pull requests, issues, and CI checks"},
	{CapRepoCreatePrivate, RiskCreate, false, "Create private repositories (guardrail rulesets are added automatically)"},
	{CapRepoCreatePublic, RiskCreate, false, "Create public repositories (anything pushed becomes world-readable)"},
	{CapRepoProtect, RiskModify, false, "Add gh-agent's guardrail rulesets to an existing repository"},
	{CapPRCreate, RiskCreate, true, "Open pull requests"},
	{CapPREdit, RiskModify, true, "Edit PR title/body/base, toggle draft, add labels, reviewers, assignees"},
	{CapPRComment, RiskCreate, true, "Comment on pull requests"},
	{CapPRMerge, RiskModify, false, "Merge pull requests (never into the default branch, main, master, production, or prod)"},
	{CapPRReopen, RiskModify, true, "Reopen closed pull requests"},
	{CapPRClose, RiskReversible, false, "Close pull requests (they can be reopened)"},
}

// AlwaysProtectedMergeBranches can never be merged into through gh-agent,
// regardless of policy. Each repository's default branch is always blocked too.
var AlwaysProtectedMergeBranches = []string{"main", "master", "production", "prod"}

// NeverAllowed lists actions gh-agent never permits, regardless of policy.
var NeverAllowed = []string{
	"Anything git itself can do: clone, fetch, push, create or delete branches and tags (use git; GitHub rulesets guard those)",
	"Delete a repository, comment, or label",
	"Merge pull requests into the default branch, main, master, production, or prod",
	"Change repository visibility, name, owner, or settings (other than adding protections)",
	"Remove or weaken rulesets and branch protection",
	"Edit or delete comments and reviews",
	"Manage collaborators, teams, secrets, deploy keys, webhooks, or Actions",
	"Send arbitrary API requests (there is no `api` passthrough)",
}

// Policy is the effective configuration.
type Policy struct {
	// Repos the agent may act on, as OWNER/NAME globs. "@me" is the token's user.
	Repos []string `toml:"repos"`
	// ReadOnlyRepos may be read (viewed, cloned) but never written.
	ReadOnlyRepos []string `toml:"read_only_repos"`
	// ProtectedBranches can never be used as a pull request's head branch.
	// Each repository's real default branch is always protected as well.
	ProtectedBranches []string `toml:"protected_branches"`
	// ProtectedMergeBranches are extra branch patterns pull requests can never
	// be merged into, on top of each repository's default branch and
	// AlwaysProtectedMergeBranches.
	ProtectedMergeBranches []string `toml:"protected_merge_branches"`
	// RepoCreateOwners are the accounts/orgs new repositories may be created under.
	RepoCreateOwners []string `toml:"repo_create_owners"`

	Capabilities map[string]bool `toml:"capabilities"`
	RepoCreate   RepoCreate      `toml:"repo_create"`
	PR           PR              `toml:"pr"`

	// Source is where the policy was loaded from (a path, or "built-in defaults").
	Source string `toml:"-"`
	// SystemManaged is true when the policy lives in /etc/gh-agent (owned by root).
	SystemManaged bool `toml:"-"`
	// Me is the GitHub login the token belongs to; it replaces "@me" in patterns.
	Me string `toml:"-"`
}

// RepoCreate controls the guardrails added to new repositories.
type RepoCreate struct {
	// Protect adds GitHub rulesets to every repository gh-agent creates.
	Protect bool `toml:"protect"`
	// ProtectAllBranches also blocks deletion and force-push on every branch,
	// not just the default branch.
	ProtectAllBranches bool `toml:"protect_all_branches"`
	// RequiredApprovals is the number of approving reviews required to merge
	// into the default branch. Keep 0 if the agent uses your own GitHub account
	// (you cannot approve your own PRs); use 1+ with a separate agent account.
	RequiredApprovals int `toml:"required_approvals"`
	// ReadOnlyWorkflowToken makes the Actions GITHUB_TOKEN read-only by default.
	ReadOnlyWorkflowToken bool `toml:"read_only_workflow_token"`
	// SecretScanning turns on secret scanning push protection for public repos.
	SecretScanning bool `toml:"secret_scanning"`
}

// PR controls pull request behaviour.
type PR struct {
	// BodyFooter is appended to every PR body gh-agent creates (e.g. an "opened by an agent" note).
	BodyFooter string `toml:"body_footer"`
}

// Default returns the built-in policy used when no policy file exists.
func Default() *Policy {
	caps := make(map[string]bool, len(Catalog))
	for _, c := range Catalog {
		caps[string(c.Name)] = c.Default
	}
	return &Policy{
		Repos:                  []string{"@me/*"},
		ReadOnlyRepos:          []string{},
		ProtectedBranches:      []string{"main", "master", "production", "prod"},
		ProtectedMergeBranches: []string{},
		RepoCreateOwners:       []string{"@me"},
		Capabilities:           caps,
		RepoCreate: RepoCreate{
			Protect:               true,
			ProtectAllBranches:    true,
			RequiredApprovals:     0,
			ReadOnlyWorkflowToken: true,
			SecretScanning:        true,
		},
		Source: "built-in defaults",
	}
}

// SystemDir holds a root-managed policy and token. When it contains a policy,
// that policy always wins and cannot be overridden by the current user.
const SystemDir = "/etc/gh-agent"

// Location says where gh-agent reads its policy and token from.
type Location struct {
	Dir    string
	System bool
}

// PolicyPath is the policy file inside the location.
func (l Location) PolicyPath() string { return filepath.Join(l.Dir, "policy.toml") }

// TokenPath is the token file inside the location.
func (l Location) TokenPath() string { return filepath.Join(l.Dir, "token") }

// UserDir is the per-user config directory (~/.config/gh-agent).
func UserDir() (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "gh-agent"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".config", "gh-agent"), nil
}

// Locate picks the system location if it has a policy, else the user location.
func Locate() (Location, error) {
	if fi, err := os.Stat(filepath.Join(SystemDir, "policy.toml")); err == nil && !fi.IsDir() {
		return Location{Dir: SystemDir, System: true}, nil
	}
	d, err := UserDir()
	if err != nil {
		return Location{}, err
	}
	return Location{Dir: d}, nil
}

// Load reads the policy at loc, falling back to defaults when no file exists.
func Load(loc Location) (*Policy, error) {
	path := loc.PolicyPath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if loc.System {
			return nil, fmt.Errorf("system policy %s disappeared", path)
		}
		return Default(), nil
	}
	p, err := LoadFile(path)
	if err != nil {
		return nil, err
	}
	p.SystemManaged = loc.System
	return p, nil
}

// LoadFile parses a policy file on top of the defaults. Unknown keys and
// unknown capability names are errors, so typos never silently grant or drop access.
func LoadFile(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, err := Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	p.Source = path
	return p, nil
}

// Parse decodes policy TOML on top of the defaults.
func Parse(data string) (*Policy, error) {
	p := Default()
	md, err := toml.Decode(data, p)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown policy keys: %s", strings.Join(keys, ", "))
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Policy) validate() error {
	known := map[string]bool{}
	for _, c := range Catalog {
		known[string(c.Name)] = true
	}
	var unknown []string
	for k := range p.Capabilities {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown capabilities: %s", strings.Join(unknown, ", "))
	}
	for _, list := range [][]string{p.Repos, p.ReadOnlyRepos} {
		for _, r := range list {
			if strings.Count(r, "/") != 1 || strings.HasPrefix(r, "/") || strings.HasSuffix(r, "/") {
				return fmt.Errorf("repo pattern %q must look like OWNER/NAME (globs allowed, e.g. \"@me/*\")", r)
			}
		}
	}
	for _, o := range p.RepoCreateOwners {
		if o == "" || strings.Contains(o, "/") {
			return fmt.Errorf("repo_create_owners entry %q must be an account or org name", o)
		}
	}
	for field, pats := range map[string][]string{
		"protected_branches":       p.ProtectedBranches,
		"protected_merge_branches": p.ProtectedMergeBranches,
	} {
		for _, pat := range pats {
			trimmed := strings.TrimSpace(pat)
			if trimmed == "" || trimmed != pat {
				return fmt.Errorf("%s entry %q must be a non-empty branch pattern without leading or trailing whitespace", field, pat)
			}
			if strings.HasPrefix(strings.ToLower(pat), "refs/") {
				return fmt.Errorf("%s entry %q must use the short branch name, not refs/...", field, pat)
			}
		}
	}
	if p.RepoCreate.RequiredApprovals < 0 || p.RepoCreate.RequiredApprovals > 10 {
		return fmt.Errorf("repo_create.required_approvals must be between 0 and 10")
	}
	return nil
}

// Allows reports whether a capability is turned on.
func (p *Policy) Allows(c Capability) bool { return p.Capabilities[string(c)] }

// expand replaces a leading "@me" owner with the token's login.
func (p *Policy) expand(pattern string) (string, bool) {
	if pattern == "@me" || strings.HasPrefix(pattern, "@me/") {
		if p.Me == "" {
			return "", false
		}
		return p.Me + strings.TrimPrefix(pattern, "@me"), true
	}
	return pattern, true
}

func (p *Policy) matchAny(patterns []string, s string) bool {
	for _, pat := range patterns {
		if e, ok := p.expand(pat); ok && Glob(e, s) {
			return true
		}
	}
	return false
}

// RepoWritable reports whether the agent may change OWNER/NAME.
func (p *Policy) RepoWritable(fullName string) bool { return p.matchAny(p.Repos, fullName) }

// RepoReadable reports whether the agent may read OWNER/NAME.
func (p *Policy) RepoReadable(fullName string) bool {
	return p.RepoWritable(fullName) || p.matchAny(p.ReadOnlyRepos, fullName)
}

// CanCreateIn reports whether new repositories may be created under owner.
func (p *Policy) CanCreateIn(owner string) bool {
	for _, o := range p.RepoCreateOwners {
		if e, ok := p.expand(o); ok && strings.EqualFold(e, owner) {
			return true
		}
	}
	return false
}

func normalizeBranchRef(ref string) string {
	s := strings.TrimSpace(ref)
	if len(s) >= len("refs/heads/") && strings.EqualFold(s[:len("refs/heads/")], "refs/heads/") {
		s = strings.TrimSpace(s[len("refs/heads/"):])
	}
	return s
}

// BranchProtected reports whether branch is off-limits as a PR head, and why.
// Matching is case-insensitive and fails closed when branch or defaultBranch is
// empty.
func (p *Policy) BranchProtected(branch, defaultBranch string) (bool, string) {
	branch = normalizeBranchRef(branch)
	defaultBranch = normalizeBranchRef(defaultBranch)
	if branch == "" {
		return true, "an unknown branch"
	}
	if defaultBranch == "" {
		return true, "an unverified branch (repository default branch is unknown)"
	}
	if strings.EqualFold(branch, defaultBranch) {
		return true, "the repository's default branch"
	}
	for _, pat := range p.ProtectedBranches {
		if Glob(pat, branch) {
			return true, fmt.Sprintf("a protected branch (matches %q)", pat)
		}
	}
	return false, ""
}

// MergeTargetProtected reports whether a pull request targeting base may not
// be merged, and why. Each repository's default branch and
// AlwaysProtectedMergeBranches are always blocked regardless of policy;
// ProtectedMergeBranches can only add further restrictions. Fails closed when
// base or defaultBranch is empty.
func (p *Policy) MergeTargetProtected(base, defaultBranch string) (bool, string) {
	base = normalizeBranchRef(base)
	defaultBranch = normalizeBranchRef(defaultBranch)
	if base == "" {
		return true, "an unknown branch"
	}
	if defaultBranch == "" {
		return true, "an unverified branch (repository default branch is unknown)"
	}
	if strings.EqualFold(base, defaultBranch) {
		return true, "the repository's default branch"
	}
	for _, b := range AlwaysProtectedMergeBranches {
		if strings.EqualFold(base, b) {
			return true, fmt.Sprintf("a protected merge target (%q is never mergeable)", b)
		}
	}
	for _, pat := range p.ProtectedMergeBranches {
		if Glob(pat, base) {
			return true, fmt.Sprintf("a protected merge target (matches %q)", pat)
		}
	}
	return false, ""
}

// Glob matches s against a pattern where "*" matches any run of characters
// (including "/") and "?" matches one character. Matching ignores case.
func Glob(pattern, s string) bool {
	var b strings.Builder
	b.WriteString("(?is)^")
	for _, r := range pattern {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return err == nil && re.MatchString(s)
}

// ValidBranchName applies git's ref-name rules (conservatively) so that
// odd names can't be used to smuggle options or path tricks.
func ValidBranchName(name string) error {
	bad := func(why string) error { return fmt.Errorf("invalid branch name %q: %s", name, why) }
	switch {
	case name == "":
		return bad("empty")
	case len(name) > 200:
		return bad("too long")
	case name == "HEAD" || name == "@":
		return bad("reserved name")
	case strings.HasPrefix(name, "-"):
		return bad("cannot start with '-'")
	case strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/"):
		return bad("cannot start or end with '/'")
	case strings.HasSuffix(name, "."):
		return bad("cannot end with '.'")
	case strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{"):
		return bad("cannot contain '..', '//', or '@{'")
	case strings.HasPrefix(name, "refs/"):
		return bad("give the short branch name, not refs/...")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return bad(fmt.Sprintf("character %q is not allowed", r))
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return bad("path components cannot start with '.' or end with '.lock'")
		}
	}
	return nil
}

var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// ValidRepoName checks a repository name (without owner).
func ValidRepoName(name string) error {
	if !repoNameRe.MatchString(name) || name == "." || name == ".." || strings.HasSuffix(strings.ToLower(name), ".git") {
		return fmt.Errorf("invalid repository name %q (use letters, digits, '.', '-', '_')", name)
	}
	return nil
}

var ownerRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// ParseSlug splits "OWNER/NAME" and validates both parts.
func ParseSlug(s string) (owner, name string, err error) {
	o, n, ok := strings.Cut(s, "/")
	if !ok || !ownerRe.MatchString(o) {
		return "", "", fmt.Errorf("expected OWNER/NAME, got %q", s)
	}
	if err := ValidRepoName(n); err != nil {
		return "", "", err
	}
	return o, n, nil
}
