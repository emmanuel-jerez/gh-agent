package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"gh-agent/internal/github"
	"gh-agent/internal/policy"
)

func newRepoCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{Use: "repo", Short: "Create and view repositories"}
	cmd.AddCommand(newRepoCreateCmd(a), newRepoProtectCmd(a), newRepoViewCmd(a), newRepoListCmd(a))
	return cmd
}

type repoCreateResult struct {
	Repo          string   `json:"repo"`
	URL           string   `json:"url"`
	CloneURL      string   `json:"clone_url"`
	Private       bool     `json:"private"`
	DefaultBranch string   `json:"default_branch"`
	Protections   []string `json:"protections"`
	Warnings      []string `json:"warnings,omitempty"`
}

func newRepoCreateCmd(a *app) *cobra.Command {
	var public, private bool
	var description, owner string
	cmd := &cobra.Command{
		Use:   "create NAME",
		Short: "Create a repository (private by default) with guardrails",
		Long: `Create a new repository. It is private unless --public is given (and allowed).
It starts with a README on its default branch, and then gh-agent adds GitHub
rulesets (when the policy says so): the default branch requires pull requests
and can't be deleted or force-pushed, and optionally no branch can be deleted
or force-pushed. Those rulesets are what keep plain git pushes safe.

To put existing local code into the new repository, bring it in on a branch
and open a pull request (a direct push to the default branch is blocked):
  git remote add origin <clone_url>
  git fetch origin
  git switch -c import origin/main
  git merge --allow-unrelated-histories <your-local-branch>
  git push -u origin import
  gh-agent pr create --title "Import existing code"`,
		Args: wrapArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if err := policy.ValidRepoName(name); err != nil {
				return &usageError{err}
			}
			if err := checkText(description); err != nil {
				return err
			}
			if public && private {
				return &usageError{errors.New("choose either --public or --private")}
			}
			isPrivate := !public
			if isPrivate {
				if err := a.require(policy.CapRepoCreatePrivate); err != nil {
					return err
				}
			} else if err := a.require(policy.CapRepoCreatePublic); err != nil {
				return err
			}
			gh, p, err := a.client(ctx)
			if err != nil {
				return err
			}
			ownerName, org := p.Me, ""
			if owner != "" && !strings.EqualFold(owner, p.Me) {
				ownerName, org = owner, owner
			}
			full := ownerName + "/" + name
			a.auditRepo = full
			if !p.CanCreateIn(ownerName) {
				return deny(fmt.Sprintf("repositories may not be created under %q (allowed: %v)", ownerName, p.RepoCreateOwners), "")
			}
			if !p.RepoWritable(full) {
				return deny(fmt.Sprintf("%s does not match the policy's writable repos %v", full, p.Repos), "")
			}

			info, err := gh.CreateRepo(ctx, org, name, description, isPrivate, true)
			if err != nil {
				return err
			}
			res := &repoCreateResult{Repo: info.FullName, URL: info.HTMLURL, CloneURL: info.CloneURL, Private: info.Private, DefaultBranch: info.DefaultBranch}
			if p.RepoCreate.Protect {
				applied, warns := a.applyProtections(ctx, gh, ownerName, name, !isPrivate)
				res.Protections = applied
				res.Warnings = append(res.Warnings, warns...)
			} else {
				res.Warnings = append(res.Warnings, "repo_create.protect is off, so no rulesets were added; plain git pushes to this repository are unrestricted")
			}

			return a.emit(res, func(w io.Writer) {
				vis := "private"
				if !res.Private {
					vis = "public"
				}
				fmt.Fprintf(w, "Created %s repository %s\n  %s\n", vis, res.Repo, res.URL)
				fmt.Fprintf(w, "Default branch: %s\n", res.DefaultBranch)
				for _, s := range res.Protections {
					fmt.Fprintf(w, "  + %s\n", s)
				}
				for _, s := range res.Warnings {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
				if res.CloneURL != "" {
					fmt.Fprintf(w, "Next: git clone %s\n", res.CloneURL)
				}
			})
		},
	}
	cmd.Flags().BoolVar(&public, "public", false, "make the repository public (needs repo_create_public)")
	cmd.Flags().BoolVar(&private, "private", false, "make the repository private (the default)")
	cmd.Flags().StringVarP(&description, "description", "d", "", "short description")
	cmd.Flags().StringVar(&owner, "owner", "", "create under this organization instead of your account")
	return cmd
}

const rulesetsUnavailable = "GitHub rulesets on private repositories need a paid plan (e.g. GitHub Pro), so nothing stops plain git from pushing to, force-pushing, or deleting branches here"

func planLimited(err error) bool {
	var ae *github.APIError
	return errors.As(err, &ae) && ae.Status == 403 && strings.Contains(strings.ToLower(ae.Message), "upgrade")
}

// applyProtections adds gh-agent's rulesets and safer Actions defaults. It only
// ever adds restrictions, and skips rulesets that already exist.
func (a *app) applyProtections(ctx context.Context, gh *github.Client, owner, repo string, public bool) (applied, warnings []string) {
	p := a.pol
	existing := map[string]bool{}
	rulesetsOK := true
	if list, err := gh.ListRulesets(ctx, owner, repo); err != nil {
		if planLimited(err) {
			warnings = append(warnings, rulesetsUnavailable)
			rulesetsOK = false
		} else {
			warnings = append(warnings, "could not list existing rulesets: "+err.Error())
		}
	} else {
		for _, r := range list {
			existing[r.Name] = true
		}
	}
	if rulesetsOK {
		want := []map[string]any{github.DefaultBranchRuleset(p.RepoCreate.RequiredApprovals)}
		if p.RepoCreate.ProtectAllBranches {
			want = append(want, github.AllBranchesRuleset())
		}
		for _, rs := range want {
			name := rs["name"].(string)
			if existing[name] {
				applied = append(applied, "ruleset \""+name+"\" (already present)")
				continue
			}
			if err := gh.CreateRuleset(ctx, owner, repo, rs); err != nil {
				if planLimited(err) {
					warnings = append(warnings, rulesetsUnavailable)
					break
				}
				warnings = append(warnings, fmt.Sprintf("could not add ruleset %q: %v", name, err))
				continue
			}
			applied = append(applied, "ruleset \""+name+"\"")
		}
	}
	if p.RepoCreate.ReadOnlyWorkflowToken {
		if err := gh.SetWorkflowTokenReadOnly(ctx, owner, repo); err != nil {
			warnings = append(warnings, "could not make the Actions token read-only: "+err.Error())
		} else {
			applied = append(applied, "Actions GITHUB_TOKEN is read-only by default")
		}
	}
	if public && p.RepoCreate.SecretScanning {
		if err := gh.EnableSecretScanning(ctx, owner, repo); err != nil {
			warnings = append(warnings, "could not enable secret scanning push protection: "+err.Error())
		} else {
			applied = append(applied, "secret scanning with push protection")
		}
	}
	return applied, warnings
}

func newRepoProtectCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "protect",
		Short: "Add gh-agent's guardrail rulesets to an existing repository",
		Long: `Add the same rulesets "gh-agent repo create" adds: pull requests required for the
default branch, and no deletion or force-push. Existing gh-agent rulesets are left
alone. This only ever adds restrictions. It needs the repo_protect capability,
which is off by default because it changes how humans can use the repository too.`,
		Args: wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRepoProtect); err != nil {
				return err
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, _, err := a.client(ctx)
			if err != nil {
				return err
			}
			info, err := gh.GetRepo(ctx, owner, repo)
			if err != nil {
				return err
			}
			applied, warns := a.applyProtections(ctx, gh, owner, repo, !info.Private)
			out := map[string]any{"repo": info.FullName, "protections": applied, "warnings": warns}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "%s\n", info.FullName)
				for _, s := range applied {
					fmt.Fprintf(w, "  + %s\n", s)
				}
				for _, s := range warns {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
			})
		},
	}
}

func newRepoViewCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "view [OWNER/NAME]",
		Short: "Show a repository and its protections",
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
				return err
			}
			if len(args) == 1 {
				a.repoFlag = args[0]
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, p, err := a.client(ctx)
			if err != nil {
				return err
			}
			info, err := gh.GetRepo(ctx, owner, repo)
			if err != nil {
				return err
			}
			var names []string
			rulesets, rerr := gh.ListRulesets(ctx, owner, repo)
			for _, r := range rulesets {
				names = append(names, fmt.Sprintf("%s (%s)", r.Name, r.Enforcement))
			}
			out := map[string]any{"repo": info, "rulesets": names, "writable_by_agent": p.RepoWritable(info.FullName)}
			return a.emit(out, func(w io.Writer) {
				vis := "public"
				if info.Private {
					vis = "private"
				}
				fmt.Fprintf(w, "%s (%s)\n", info.FullName, vis)
				if info.Description != "" {
					fmt.Fprintf(w, "  %s\n", info.Description)
				}
				fmt.Fprintf(w, "URL:            %s\n", info.HTMLURL)
				fmt.Fprintf(w, "Default branch: %s\n", info.DefaultBranch)
				fmt.Fprintf(w, "Agent can write: %s\n", check(p.RepoWritable(info.FullName)))
				switch {
				case rerr != nil:
					fmt.Fprintf(w, "Rulesets:       unknown (%v)\n", rerr)
				case len(names) == 0:
					fmt.Fprintf(w, "Rulesets:       none (plain git can push to, force-push, or delete any branch)\n")
				default:
					fmt.Fprintf(w, "Rulesets:       %s\n", strings.Join(names, ", "))
				}
			})
		},
	}
}

func newRepoListCmd(a *app) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List repositories the agent may access",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
				return err
			}
			gh, p, err := a.client(ctx)
			if err != nil {
				return err
			}
			repos, err := gh.ListMyRepos(ctx, limit, func(r github.Repo) bool { return p.RepoReadable(r.FullName) })
			if err != nil {
				return err
			}
			return a.emit(repos, func(w io.Writer) {
				for _, r := range repos {
					vis := "public "
					if r.Private {
						vis = "private"
					}
					mode := "read-only"
					if p.RepoWritable(r.FullName) {
						mode = "writable"
					}
					fmt.Fprintf(w, "%-40s %s  %-9s %s\n", r.FullName, vis, mode, firstLine(r.Description, 50))
				}
				if len(repos) == 0 {
					fmt.Fprintln(w, "No repositories match the policy.")
				}
			})
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "L", 30, "maximum number to show")
	return cmd
}
