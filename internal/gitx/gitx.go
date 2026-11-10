// Package gitx reads the local git repository gh-agent is run from, so commands
// can default to the current branch and the "origin" remote.
//
// gh-agent never uses git to talk to GitHub. Everything here is local, and
// read-only apart from `gh-agent auth setup-git`, which edits the user's global
// git configuration so git asks gh-agent for the token.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Error is a failed git invocation.
type Error struct {
	Args   []string
	Stderr string
	Code   int
}

func (e *Error) Error() string {
	msg := "git " + strings.Join(e.Args, " ") + " failed"
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

// ExitCode returns git's exit code, or -1 if err is not a git error.
func ExitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return -1
}

// Repo is a local working copy.
type Repo struct {
	Dir string
}

// cleanEnv drops inherited GIT_* variables (GIT_DIR and friends), so gh-agent
// always reads the repository in Dir.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

// Git runs a local git command in the repository.
func (r Repo) Git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Dir
	cmd.Env = cleanEnv()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		stderr := strings.TrimSpace(errb.String())
		if stderr == "" {
			stderr = err.Error()
		}
		return out.String(), &Error{Args: args, Stderr: stderr, Code: code}
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// CurrentBranch returns the checked-out branch, or an error if HEAD is detached.
func (r Repo) CurrentBranch(ctx context.Context) (string, error) {
	out, err := r.Git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || out == "" {
		return "", errors.New("HEAD is detached or this is not a git repository; pass the branch or PR number explicitly")
	}
	return out, nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// IsSHA reports whether s is a full commit hash.
func IsSHA(s string) bool { return shaRe.MatchString(s) }

// BranchCommit resolves a local branch to its commit hash.
func (r Repo) BranchCommit(ctx context.Context, branch string) (string, error) {
	out, err := r.Git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/heads/"+branch+"^{commit}")
	if err != nil || !IsSHA(out) {
		return "", fmt.Errorf("there is no local branch named %q", branch)
	}
	return out, nil
}

// HasCommit reports whether the commit exists locally.
func (r Repo) HasCommit(ctx context.Context, sha string) bool {
	if !IsSHA(sha) {
		return false
	}
	_, err := r.Git(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func (r Repo) IsAncestor(ctx context.Context, a, b string) (bool, error) {
	_, err := r.Git(ctx, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// ConfigGet reads a config value; missing keys return "".
func (r Repo) ConfigGet(ctx context.Context, key string) string {
	out, _ := r.Git(ctx, "config", "--get", key)
	return out
}

var (
	httpsRemote = regexp.MustCompile(`^https?://(?:[^@/]+@)?github\.com/([A-Za-z0-9-]+)/([A-Za-z0-9._-]+?)(?:\.git)?/?$`)
	sshRemote   = regexp.MustCompile(`^(?:ssh://)?git@github\.com[:/]([A-Za-z0-9-]+)/([A-Za-z0-9._-]+?)(?:\.git)?/?$`)
)

// ParseRemote extracts owner and repo from a GitHub remote URL. gitBase is
// also accepted as a prefix (used for non-GitHub test remotes).
func ParseRemote(url, gitBase string) (owner, repo string, ok bool) {
	url = strings.TrimSpace(url)
	if gitBase != "" && strings.HasPrefix(url, gitBase) {
		rest := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(url, gitBase), "/"), ".git")
		o, n, found := strings.Cut(rest, "/")
		if found && o != "" && n != "" && !strings.Contains(n, "/") {
			return o, n, true
		}
	}
	for _, re := range []*regexp.Regexp{httpsRemote, sshRemote} {
		if m := re.FindStringSubmatch(url); m != nil {
			return m[1], m[2], true
		}
	}
	return "", "", false
}
