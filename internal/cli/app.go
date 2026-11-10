// Package cli implements the gh-agent command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"gh-agent/internal/audit"
	"gh-agent/internal/bws"
	"gh-agent/internal/github"
	"gh-agent/internal/gitx"
	"gh-agent/internal/guard"
	"gh-agent/internal/policy"
	"gh-agent/internal/secrets"
)

// Version is set at build time with -ldflags "-X gh-agent/internal/cli.Version=...".
var Version = "dev"

// Exit codes. Agents can rely on 3 meaning "the policy said no".
const (
	exitOK     = 0
	exitError  = 1
	exitUsage  = 2
	exitDenied = 3
)

type app struct {
	stdout, stderr io.Writer
	stdin          io.Reader
	dir            string
	jsonOut        bool
	repoFlag       string

	apiBase string
	gitBase string
	token   string // injected by tests; otherwise loaded from env or BWS
	// skipAudit is set by commands that did nothing worth recording.
	skipAudit bool

	pol         *policy.Policy
	loc         policy.Location
	tokenSource string
	gh          *github.Client
	auditRepo   string
}

func newApp() *app {
	return &app{
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		stdin:   os.Stdin,
		dir:     ".",
		apiBase: github.DefaultAPI,
		gitBase: "https://github.com/",
	}
}

// Main runs gh-agent with the given arguments and returns the exit code.
func Main(args []string) int {
	// These would let the caller swap in their own certificate authority and
	// intercept the token; gh-agent always uses the system's trusted roots.
	os.Unsetenv("SSL_CERT_FILE")
	os.Unsetenv("SSL_CERT_DIR")
	return newApp().run(args)
}

func (a *app) run(args []string) int {
	root := newRoot(a)
	root.SetArgs(args)
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	root.SetIn(a.stdin)
	cmd, err := root.ExecuteC()
	name := "gh-agent"
	if cmd != nil {
		name = cmd.CommandPath()
	}
	code, outcome, detail := exitOK, "ok", ""
	if err != nil {
		code, outcome = a.report(err)
		detail = err.Error()
	}
	if name != "gh-agent" && !strings.HasPrefix(name, "gh-agent help") && !a.skipAudit {
		audit.Log(a.loc.System, audit.Entry{Command: name, Args: append([]string(nil), args...), Repo: a.auditRepo, Outcome: outcome, Detail: detail})
	}
	return code
}

// usageError marks mistakes in how gh-agent was invoked.
type usageError struct{ error }

func (u *usageError) Unwrap() error { return u.error }

// hintError is an ordinary failure with a suggestion attached.
type hintError struct{ msg, hint string }

func (h *hintError) Error() string { return h.msg }

func deny(reason, hint string) error { return guard.Deny(reason, hint) }

func (a *app) report(err error) (int, string) {
	var d *guard.DeniedError
	var u *usageError
	var h *hintError
	switch {
	case errors.As(err, &d):
		a.printErr("denied", d.Reason, d.Hint)
		return exitDenied, "denied"
	case errors.As(err, &u) || isCobraUsage(err):
		a.printErr("usage", err.Error(), "see `gh-agent --help` or `gh-agent <command> --help`")
		return exitUsage, "error"
	case errors.As(err, &h):
		a.printErr("error", h.msg, h.hint)
	default:
		a.printErr("error", err.Error(), hintFor(err))
	}
	return exitError, "error"
}

func isCobraUsage(err error) bool {
	m := err.Error()
	for _, p := range []string{"unknown command", "unknown flag", "unknown shorthand", "accepts ", "requires at least", "invalid argument", "flag needs an argument", "if any flags in the group"} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

func hintFor(err error) string {
	var ae *github.APIError
	if !errors.As(err, &ae) {
		return ""
	}
	msg := strings.ToLower(ae.Message)
	switch {
	case ae.Status == 401:
		return "the token is invalid or expired; a human needs to replace the " + tokenSecret + " secret in BWS with a new one"
	case ae.Status == 403 && strings.Contains(msg, "not accessible"):
		return "the token is missing a permission for this action; run `gh-agent doctor`"
	case ae.Status == 403 && strings.Contains(msg, "rate limit"):
		return "GitHub's rate limit was hit; wait a few minutes"
	case ae.Status == 404:
		return "it doesn't exist, or the token can't see it"
	case ae.Status == 422:
		return "GitHub rejected the request as invalid; check the details above"
	}
	return ""
}

func (a *app) printErr(kind, msg, hint string) {
	if a.jsonOut {
		out := map[string]string{"kind": kind, "error": msg}
		if hint != "" {
			out["hint"] = hint
		}
		b, _ := json.Marshal(out)
		fmt.Fprintln(a.stderr, string(b))
		return
	}
	if kind == "error" {
		fmt.Fprintf(a.stderr, "gh-agent: %s\n", msg)
	} else {
		fmt.Fprintf(a.stderr, "gh-agent: %s: %s\n", kind, msg)
	}
	if hint != "" {
		fmt.Fprintf(a.stderr, "hint: %s\n", hint)
	}
}

func (a *app) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if a.jsonOut {
		b, _ := json.Marshal(map[string]string{"warning": msg})
		fmt.Fprintln(a.stderr, string(b))
		return
	}
	fmt.Fprintf(a.stderr, "gh-agent: warning: %s\n", msg)
}

// checkText refuses text (PR titles, bodies, comments) that contains what
// looks like a credential. Pasted logs and env dumps are the usual culprit.
func checkText(texts ...string) error {
	for _, t := range texts {
		if fs := secrets.ScanText(t); len(fs) > 0 {
			return deny(fmt.Sprintf("the text contains what looks like a %s (%s)", fs[0].Rule, fs[0].Match),
				"remove it before posting; if it was a real credential, tell a human so it can be rotated")
		}
	}
	return nil
}

// emit prints data as JSON with --json, or calls human otherwise.
func (a *app) emit(data any, human func(w io.Writer)) error {
	if a.jsonOut {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(data)
	}
	human(a.stdout)
	return nil
}

func (a *app) policy() (*policy.Policy, error) {
	if a.pol != nil {
		return a.pol, nil
	}
	loc, err := policy.Locate()
	if err != nil {
		return nil, err
	}
	p, err := policy.Load(loc)
	if err != nil {
		return nil, err
	}
	a.loc, a.pol = loc, p
	return p, nil
}

func (a *app) require(c policy.Capability) error {
	p, err := a.policy()
	if err != nil {
		return err
	}
	if p.Allows(c) {
		return nil
	}
	summary := string(c)
	for _, ci := range policy.Catalog {
		if ci.Name == c {
			summary = ci.Summary
		}
	}
	return deny(fmt.Sprintf("capability %q is turned off (%s)", c, summary), "run `gh-agent policy` to see what is allowed; a human can change it in the policy file")
}

// tokenSecret is the name of the BWS secret, and of the environment variable,
// that holds gh-agent's GitHub token.
const tokenSecret = "GH_AGENT_TOKEN"

// bwsSourcePrefix starts tokenSource when the token came from BWS.
const bwsSourcePrefix = "Bitwarden Secrets Manager"

// loadToken finds gh-agent's GitHub token. A user-level setup looks in the
// GH_AGENT_TOKEN variable, then in Bitwarden Secrets Manager using this
// machine's BWS env file. There is no user-level token file: BWS is the one
// supported place to keep the token. A system-managed setup reads only its
// own root-written token file, because the variable and the env file are both
// under the control of the user gh-agent is meant to constrain.
func (a *app) loadToken() (string, error) {
	if a.token != "" {
		a.tokenSource = "injected"
		return a.token, nil
	}
	if _, err := a.policy(); err != nil {
		return "", err
	}
	if !a.loc.System {
		if t := strings.TrimSpace(os.Getenv(tokenSecret)); t != "" {
			a.tokenSource = tokenSecret + " environment variable"
			return t, nil
		}
		envFile, err := bws.EnvFile()
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(envFile); errors.Is(err, os.ErrNotExist) {
			return "", &hintError{"no GitHub token is configured", "a human puts this machine's BWS access token in " + envFile + " and stores gh-agent's GitHub token in BWS as " + tokenSecret + " (see README)"}
		}
		t, err := bws.Fetch(context.Background(), envFile, tokenSecret)
		var be *bws.Error
		if errors.As(err, &be) {
			return "", &hintError{be.Msg, be.Hint}
		}
		if err != nil {
			return "", err
		}
		a.tokenSource = bwsSourcePrefix + " (machine account in " + envFile + ")"
		return t, nil
	}
	path := a.loc.TokenPath()
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", &hintError{"no GitHub token is configured", "a human with root access must write " + path}
	}
	if err != nil {
		return "", fmt.Errorf("reading token: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", &hintError{fmt.Sprintf("%s can be read by other users (mode %04o)", path, fi.Mode().Perm()), "run: chmod 600 " + path}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token: %w", err)
	}
	a.tokenSource = path
	return strings.TrimSpace(string(data)), nil
}

// client returns a GitHub client and the policy with "@me" resolved.
func (a *app) client(ctx context.Context) (*github.Client, *policy.Policy, error) {
	if a.gh != nil {
		return a.gh, a.pol, nil
	}
	p, err := a.policy()
	if err != nil {
		return nil, nil, err
	}
	tok, err := a.loadToken()
	if err != nil {
		return nil, nil, err
	}
	c, err := github.New(a.apiBase, tok, p, Version)
	if err != nil {
		return nil, nil, err
	}
	u, err := c.GetUser(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("checking the token with GitHub: %w", err)
	}
	p.Me = u.Login
	a.gh = c
	return c, p, nil
}

func (a *app) git() gitx.Repo { return gitx.Repo{Dir: a.dir} }

// slug returns the target repository from --repo or the "origin" remote.
func (a *app) slug(ctx context.Context) (string, string, error) {
	if a.repoFlag != "" {
		o, n, err := policy.ParseSlug(a.repoFlag)
		if err != nil {
			return "", "", &usageError{err}
		}
		a.auditRepo = o + "/" + n
		return o, n, nil
	}
	url := a.git().ConfigGet(ctx, "remote.origin.url")
	if url == "" {
		return "", "", &hintError{"no --repo given, and this directory has no \"origin\" remote", "pass --repo OWNER/NAME"}
	}
	o, n, ok := gitx.ParseRemote(url, a.gitBase)
	if !ok {
		return "", "", &hintError{fmt.Sprintf("the origin remote (%s) is not a GitHub repository", url), "pass --repo OWNER/NAME"}
	}
	a.auditRepo = o + "/" + n
	return o, n, nil
}

// readText returns inline text, or the contents of file ("-" means stdin).
func (a *app) readText(inline, file string) (string, error) {
	if file == "" {
		return inline, nil
	}
	if inline != "" {
		return "", &usageError{errors.New("use either --body or --body-file, not both")}
	}
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(io.LimitReader(a.stdin, 1<<20))
	} else {
		if err := refuseConfigFile(file, a.dir); err != nil {
			return "", err
		}
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// refuseConfigFile stops --body-file from reading gh-agent's own token or policy.
func refuseConfigFile(file, dir string) error {
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	roots := []string{policy.SystemDir}
	if d, err := policy.UserDir(); err == nil {
		roots = append(roots, d)
	}
	// The BWS env files hold access tokens that can fetch gh-agent's token.
	if d, err := bws.ConfigDir(); err == nil {
		roots = append(roots, d)
	}
	for _, root := range roots {
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if abs == root || strings.HasPrefix(abs, root+string(filepath.Separator)) {
			return deny("gh-agent will not read files from its own or BWS's configuration directory", "")
		}
	}
	return nil
}

func parseNumber(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil || n <= 0 {
		return 0, &usageError{fmt.Errorf("%q is not a pull request or issue number", s)}
	}
	return n, nil
}

func wrapArgs(v cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := v(cmd, args); err != nil {
			return &usageError{err}
		}
		return nil
	}
}

func check(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}

func firstLine(s string, max int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > max {
		return s[:max-1] + "…"
	}
	return s
}
