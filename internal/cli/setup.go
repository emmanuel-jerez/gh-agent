package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"gh-agent/internal/audit"
	"gh-agent/internal/github"
	"gh-agent/internal/gitx"
	"gh-agent/internal/guard"
	"gh-agent/internal/policy"
)

// ---- policy ----

type capView struct {
	Name    string `json:"name"`
	Allowed bool   `json:"allowed"`
	Risk    string `json:"risk"`
	Summary string `json:"summary"`
}

type policyView struct {
	Source                       string    `json:"source"`
	SystemManaged                bool      `json:"system_managed"`
	Capabilities                 []capView `json:"capabilities"`
	Repos                        []string  `json:"repos"`
	ReadOnlyRepos                []string  `json:"read_only_repos"`
	ProtectedBranches            []string  `json:"protected_branches"`
	AlwaysProtectedMergeBranches []string  `json:"always_protected_merge_branches"`
	ProtectedMergeBranches       []string  `json:"protected_merge_branches"`
	RepoCreateOwners             []string  `json:"repo_create_owners"`
	RepoCreate                   any       `json:"repo_create"`
	NeverAllowed                 []string  `json:"never_allowed"`
}

func newPolicyCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Show what gh-agent is allowed to do on this machine",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := a.policy()
			if err != nil {
				return err
			}
			v := policyView{
				Source: p.Source, SystemManaged: p.SystemManaged, Repos: p.Repos, ReadOnlyRepos: p.ReadOnlyRepos,
				ProtectedBranches:            p.ProtectedBranches,
				AlwaysProtectedMergeBranches: policy.AlwaysProtectedMergeBranches,
				ProtectedMergeBranches:       p.ProtectedMergeBranches,
				RepoCreateOwners:             p.RepoCreateOwners,
				RepoCreate:                   p.RepoCreate, NeverAllowed: policy.NeverAllowed,
			}
			for _, c := range policy.Catalog {
				v.Capabilities = append(v.Capabilities, capView{string(c.Name), p.Allows(c.Name), string(c.Risk), c.Summary})
			}
			return a.emit(v, func(w io.Writer) {
				managed := "editable by this user"
				if p.SystemManaged {
					managed = "system-managed"
				}
				fmt.Fprintf(w, "Policy: %s (%s)\n\nCapabilities:\n", p.Source, managed)
				for _, c := range v.Capabilities {
					mark := "no "
					if c.Allowed {
						mark = "yes"
					}
					fmt.Fprintf(w, "  %s  %-20s %-10s %s\n", mark, c.Name, c.Risk, c.Summary)
				}
				ro := "none"
				if len(p.ReadOnlyRepos) > 0 {
					ro = strings.Join(p.ReadOnlyRepos, ", ")
				}
				fmt.Fprintf(w, "\nWritable repos:       %s\n", strings.Join(p.Repos, ", "))
				fmt.Fprintf(w, "Read-only repos:      %s\n", ro)
				fmt.Fprintf(w, "Never a PR head:      each repo's default branch, %s\n", strings.Join(p.ProtectedBranches, ", "))
				mergeTargets := append([]string{"each repo's default branch"}, policy.AlwaysProtectedMergeBranches...)
				for _, pat := range p.ProtectedMergeBranches {
					dup := false
					for _, existing := range policy.AlwaysProtectedMergeBranches {
						if strings.EqualFold(pat, existing) {
							dup = true
							break
						}
					}
					if !dup {
						mergeTargets = append(mergeTargets, pat)
					}
				}
				fmt.Fprintf(w, "Never a merge target: %s\n", strings.Join(mergeTargets, ", "))
				fmt.Fprintf(w, "New repos under:      %s\n", strings.Join(p.RepoCreateOwners, ", "))
				rc := p.RepoCreate
				if rc.Protect {
					scope := "default branch"
					if rc.ProtectAllBranches {
						scope += " + no deletion/force-push on all branches"
					}
					fmt.Fprintf(w, "New repo guardrails: rulesets (%s), %d approval(s) to merge, read-only Actions token: %s\n", scope, rc.RequiredApprovals, check(rc.ReadOnlyWorkflowToken))
				} else {
					fmt.Fprintf(w, "New repo guardrails: off\n")
				}
				fmt.Fprintf(w, "PR text checked for secrets: yes\n")
				fmt.Fprintf(w, "\nNever possible through gh-agent:\n")
				for _, s := range policy.NeverAllowed {
					fmt.Fprintf(w, "  - %s\n", s)
				}
			})
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "endpoints",
		Short: "List every GitHub API endpoint gh-agent can call",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			eps := guard.Endpoints()
			return a.emit(eps, func(w io.Writer) {
				fmt.Fprintln(w, "gh-agent refuses every request not listed here, and every DELETE request.")
				for _, e := range eps {
					fmt.Fprintf(w, "  %s\n", e)
				}
			})
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "init",
		Short: "Write a commented policy file with the defaults (never overwrites)",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := a.policy(); err != nil {
				return err
			}
			if a.loc.System {
				return &hintError{"the policy is system-managed at " + a.loc.PolicyPath(), "edit it as root"}
			}
			path := a.loc.PolicyPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if errors.Is(err, os.ErrExist) {
				return &hintError{path + " already exists", "edit it directly; gh-agent never overwrites a policy file"}
			}
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := f.WriteString(policy.Example); err != nil {
				return err
			}
			return a.emit(map[string]string{"path": path}, func(w io.Writer) { fmt.Fprintf(w, "Wrote %s\n", path) })
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "example",
		Short: "Print a commented policy file with the defaults",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(a.stdout, policy.Example)
			return nil
		},
	})
	return cmd
}

// ---- auth ----

func newAuthCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{Use: "auth", Short: "Inspect the GitHub token gh-agent uses, and let git use it"}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show which GitHub account the token belongs to",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			gh, _, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			ti, err := gh.TokenInfo(cmd.Context())
			if err != nil {
				return err
			}
			tok, _ := a.loadToken()
			warns := tokenWarnings(tok, ti)
			out := map[string]any{"login": ti.Login, "source": a.tokenSource, "type": tokenKind(tok), "expires": ti.Expires, "scopes": ti.Scopes, "warnings": warns}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "Account: %s\nToken:   %s, from %s\n", ti.Login, tokenKind(tok), a.tokenSource)
				if ti.Expires != "" {
					fmt.Fprintf(w, "Expires: %s\n", ti.Expires)
				}
				if ti.Classic {
					fmt.Fprintf(w, "Scopes:  %s\n", strings.Join(ti.Scopes, ", "))
				}
				for _, s := range warns {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
			})
		},
	})
	cmd.AddCommand(newGitCredentialCmd(a), newSetupGitCmd(a))
	return cmd
}

// Git is given gh-agent's token only for this host over HTTPS.
const (
	gitCredentialHost = "github.com"
	gitCredentialURL  = "https://" + gitCredentialHost
	gitCredentialUser = "x-access-token"
	gitCredentialArgs = "auth git-credential"
)

// newGitCredentialCmd implements git's credential helper protocol
// (gitcredentials(7)). Git runs it with one operation and a description of
// the remote on stdin. Only "get" for https://github.com is answered.
func newGitCredentialCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:    "git-credential {get|store|erase}",
		Short:  "Credential helper that gives git gh-agent's token for " + gitCredentialURL,
		Hidden: true,
		Args:   wrapArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The token lives in BWS, so there is nothing to store or erase.
			// The protocol asks helpers to ignore operations they don't know.
			// Git calls "store" after every successful request; recording
			// those would bury the "get" lines that show a token handed out.
			if args[0] != "get" {
				a.skipAudit = true
				return nil
			}
			req := map[string]string{}
			sc := bufio.NewScanner(io.LimitReader(a.stdin, 64<<10))
			for sc.Scan() {
				if sc.Text() == "" {
					break
				}
				if k, v, ok := strings.Cut(sc.Text(), "="); ok {
					req[k] = v
				}
			}
			if req["protocol"] != "https" || req["host"] != gitCredentialHost {
				return nil
			}
			tok, err := a.loadToken()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.stdout, "username=%s\npassword=%s\n", gitCredentialUser, tok)
			return nil
		},
	}
}

func newSetupGitCmd(a *app) *cobra.Command {
	var rewriteSSH bool
	cmd := &cobra.Command{
		Use:   "setup-git",
		Short: "Make git use gh-agent's token for " + gitCredentialURL,
		Long: `Configure git, for this user on this machine, to ask gh-agent for the token
whenever it talks to ` + gitCredentialURL + `. Clone, fetch, pull, and push then
work in every repository with the same token gh-agent uses, and the token's own
permissions decide what they may do.

This edits the global git configuration (~/.gitconfig). It replaces any
credential helper configured for ` + gitCredentialURL + ` and leaves other
hosts alone. Running it again changes nothing.

Remotes written as git@github.com:OWNER/NAME use SSH keys, not the token.
--rewrite-ssh also tells git to reach those over HTTPS.`,
		Args: wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := exec.LookPath("git"); err != nil {
				return &hintError{"git is not installed", "install git, then run this again"}
			}
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			helper := "!" + shellQuote(exe) + " " + gitCredentialArgs
			helperKey := "credential." + gitCredentialURL + ".helper"
			rewriteKey := "url." + gitCredentialURL + "/.insteadOf"
			// An empty first value makes git drop helpers configured for all
			// hosts, so only gh-agent answers for GitHub.
			steps := [][]string{
				{"config", "--global", "--replace-all", helperKey, ""},
				{"config", "--global", "--add", helperKey, helper},
			}
			if rewriteSSH {
				steps = append(steps,
					[]string{"config", "--global", "--replace-all", rewriteKey, "git@" + gitCredentialHost + ":"},
					[]string{"config", "--global", "--add", rewriteKey, "ssh://git@" + gitCredentialHost + "/"},
				)
			}
			g := gitx.Repo{Dir: home}
			for _, step := range steps {
				if _, err := g.Git(cmd.Context(), step...); err != nil {
					return err
				}
			}
			out := map[string]any{"helper": helper, "url": gitCredentialURL, "rewrite_ssh": rewriteSSH}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "git now asks gh-agent for the token when it talks to %s\n", gitCredentialURL)
				if rewriteSSH {
					fmt.Fprintf(w, "git@%s: remotes are now reached over HTTPS too\n", gitCredentialHost)
				} else {
					fmt.Fprintf(w, "git@%s: remotes still use SSH keys; --rewrite-ssh sends them over HTTPS too\n", gitCredentialHost)
				}
			})
		},
	}
	cmd.Flags().BoolVar(&rewriteSSH, "rewrite-ssh", false, "also reach git@"+gitCredentialHost+": remotes over HTTPS, so they use the token")
	return cmd
}

// shellQuote quotes s for the shell git uses to run a "!" credential helper.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func tokenKind(tok string) string {
	switch {
	case strings.HasPrefix(tok, "github_pat_"):
		return "fine-grained personal access token"
	case strings.HasPrefix(tok, "ghp_"):
		return "classic personal access token"
	case strings.HasPrefix(tok, "gho_"):
		return "OAuth token (e.g. from gh auth login)"
	case strings.HasPrefix(tok, "ghu_"), strings.HasPrefix(tok, "ghs_"):
		return "GitHub App token"
	}
	return "unknown token type"
}

func tokenWarnings(tok string, ti *github.TokenInfo) []string {
	var w []string
	switch {
	case strings.HasPrefix(tok, "ghp_"), strings.HasPrefix(tok, "gho_"):
		w = append(w, "this token type grants broad access to every repository you can reach; a fine-grained token limited to gh-agent's needs is much safer")
	}
	for _, s := range ti.Scopes {
		switch s {
		case "delete_repo", "admin:org", "admin:repo_hook", "admin:org_hook", "admin:public_key", "admin:gpg_key", "workflow", "write:packages", "delete:packages", "admin:enterprise", "site_admin":
			w = append(w, fmt.Sprintf("the token has the %q scope, which gh-agent never needs", s))
		}
	}
	if ti.Expires == "" && strings.HasPrefix(tok, "ghp_") {
		w = append(w, "the token never expires")
	}
	return w
}

// ---- doctor ----

type finding struct {
	Level   string `json:"level"` // ok, warn, fail
	Check   string `json:"check"`
	Message string `json:"message"`
}

func newDoctorCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the setup, and look for ways an agent could get around gh-agent",
		Long: `Check gh-agent's setup and look for other ways an agent on this machine could reach
GitHub without going through gh-agent (other tokens, gh, stored git credentials,
SSH keys). gh-agent only narrows what agents can do if it is their only route.`,
		Args: wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var fs []finding
			add := func(level, check, msg string) { fs = append(fs, finding{level, check, msg}) }

			p, err := a.policy()
			if err != nil {
				add("fail", "policy", err.Error())
			} else {
				path := a.loc.PolicyPath()
				// The nearest existing ancestor decides whether this user could create the file.
				target := path
				for {
					if _, err := os.Stat(target); err == nil || target == filepath.Dir(target) {
						break
					}
					target = filepath.Dir(target)
				}
				switch {
				case p.SystemManaged && unix.Access(path, unix.W_OK) != nil:
					add("ok", "policy", path+" is system-managed and not writable by this user")
				case p.SystemManaged:
					add("warn", "policy", path+" is writable by this user, so an agent running as this user could change it")
				case unix.Access(target, unix.W_OK) == nil && target != path:
					add("warn", "policy", fmt.Sprintf("no policy file, so built-in defaults apply; this user could create %s to change them (a root-owned %s/policy.toml prevents that)", path, policy.SystemDir))
				case unix.Access(target, unix.W_OK) == nil:
					add("warn", "policy", fmt.Sprintf("%s can be edited by this user, so an agent running as this user could grant itself more; a root-owned %s/policy.toml prevents that", path, policy.SystemDir))
				default:
					add("ok", "policy", p.Source)
				}
			}

			tok, terr := a.loadToken()
			if terr != nil {
				add("fail", "token", terr.Error())
			} else {
				add("ok", "token", tokenKind(tok)+" from "+a.tokenSource)
				if a.tokenSource == tokenSecret+" environment variable" {
					add("warn", "token isolation", "the token is in an environment variable, which every process started from this shell can read")
				} else if strings.HasPrefix(a.tokenSource, bwsSourcePrefix) {
					add("warn", "token isolation", "the GitHub token is not stored on this machine, but this user can read the BWS access token that fetches it, so an agent running as this user could fetch the token and skip gh-agent; GitHub-side rulesets and a narrow token still apply (see README: Hardening)")
				} else {
					add("warn", "token isolation", "this user can read the token file, so an agent running as this user could use the token directly and skip gh-agent; GitHub-side rulesets and a narrow token still apply (see README: Hardening)")
				}
				if gh, _, err := a.client(ctx); err != nil {
					add("fail", "github", err.Error())
				} else if ti, err := gh.TokenInfo(ctx); err != nil {
					add("fail", "github", err.Error())
				} else {
					add("ok", "github", "token works for "+ti.Login)
					for _, w := range tokenWarnings(tok, ti) {
						add("warn", "token scope", w)
					}
					if ti.Expires != "" {
						add("ok", "token expiry", ti.Expires)
					}
				}
			}

			if _, err := exec.LookPath("git"); err != nil {
				add("warn", "git", "git is not installed, so gh-agent can't default to the current branch or origin remote")
			}

			// Other routes to GitHub's API that would bypass gh-agent.
			if path, err := exec.LookPath("gh"); err == nil {
				add("warn", "bypass: gh", "the GitHub CLI is installed at "+path+"; if it is logged in, agents can use it with its full permissions")
			}
			for _, v := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_PAT"} {
				if os.Getenv(v) != "" {
					add("warn", "bypass: env", v+" is set; agents can read it and call GitHub directly")
				}
			}
			home, _ := os.UserHomeDir()
			for _, f := range []string{".config/gh/hosts.yml", ".git-credentials", ".netrc"} {
				if _, err := os.Stat(filepath.Join(home, f)); err == nil {
					add("warn", "bypass: credentials", "~/"+f+" exists and may hold GitHub credentials")
				}
			}
			// Git access is expected (agents push with git), but whatever
			// credential git uses also decides what a push can do; rulesets
			// on the repository are what limit it.
			gitCreds := 0
			if out, _ := (gitx.Repo{Dir: home}).Git(ctx, "config", "--global", "--get-all", "credential.helper"); strings.TrimSpace(out) != "" {
				gitCreds++
				add("note", "git access", "git credential helper configured ("+strings.Fields(out)[0]+"); if it holds a GitHub token, that token decides what `git push` can do")
			}
			if out, _ := (gitx.Repo{Dir: home}).Git(ctx, "config", "--global", "--get-all", "credential."+gitCredentialURL+".helper"); strings.Contains(out, gitCredentialArgs) {
				gitCreds++
				add("note", "git access", "git uses gh-agent's token for "+gitCredentialURL+" (gh-agent auth setup-git), so that token's Contents and Workflows permissions decide what `git push` can do")
			}
			if keys, _ := filepath.Glob(filepath.Join(home, ".ssh", "id_*")); len(keys) > 0 {
				gitCreds++
				add("note", "git access", fmt.Sprintf("%d SSH key file(s) in ~/.ssh; a key registered with GitHub has your account's full push rights", len(keys)))
			}
			if os.Getenv("SSH_AUTH_SOCK") != "" {
				gitCreds++
				add("note", "git access", "an SSH agent is available (SSH_AUTH_SOCK); keys it holds may be able to push to GitHub")
			}
			if gitCreds == 0 {
				add("note", "git access", "no git credentials for GitHub found; agents can't push until git has one (run `gh-agent auth setup-git` to let git use gh-agent's token)")
			}
			if _, err := exec.LookPath("mac"); err == nil {
				if _, err := os.Stat("/opt/orbstack-guest"); err == nil {
					add("warn", "bypass: host", "this is an OrbStack VM: the `mac` command runs programs on the macOS host, where other GitHub credentials may exist")
				}
			}

			// Server-side protection for the current repository, if any.
			if p != nil && terr == nil {
				if url := a.git().ConfigGet(ctx, "remote.origin.url"); url != "" || a.repoFlag != "" {
					if owner, repo, err := a.slug(ctx); err == nil {
						if gh, _, err := a.client(ctx); err == nil {
							rs, err := gh.ListRulesets(ctx, owner, repo)
							switch {
							case err != nil:
								add("warn", "rulesets", fmt.Sprintf("could not read rulesets for %s/%s: %v", owner, repo, err))
							case len(rs) == 0:
								add("warn", "rulesets", fmt.Sprintf("%s/%s has no rulesets, so plain git can push to its default branch, force-push, and delete branches (a human can run `gh-agent repo protect` with repo_protect on)", owner, repo))
							default:
								add("ok", "rulesets", fmt.Sprintf("%s/%s has %d ruleset(s)", owner, repo, len(rs)))
							}
						}
					}
				}
			}
			add("ok", "audit log", audit.Path(a.loc.System))

			failed := false
			for _, f := range fs {
				failed = failed || f.Level == "fail"
			}
			err = a.emit(fs, func(w io.Writer) {
				for _, f := range fs {
					fmt.Fprintf(w, "%-4s  %-20s %s\n", f.Level, f.Check, f.Message)
				}
			})
			if err == nil && failed {
				return &hintError{"some checks failed", "fix the lines marked fail above"}
			}
			return err
		},
	}
}
