package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"gh-agent/internal/github"
	"gh-agent/internal/policy"
)

func newIssueCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{Use: "issue", Short: "Read issues (read-only)"}
	var state string
	var limit int
	list := &cobra.Command{
		Use:   "list",
		Short: "List issues",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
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
			issues, err := gh.ListIssues(ctx, owner, repo, state, limit)
			if err != nil {
				return err
			}
			return a.emit(issues, func(w io.Writer) {
				for _, is := range issues {
					fmt.Fprintf(w, "#%-5d %-6s %s\n", is.Number, is.State, firstLine(is.Title, 70))
				}
				if len(issues) == 0 {
					fmt.Fprintf(w, "No %s issues.\n", state)
				}
			})
		},
	}
	list.Flags().StringVarP(&state, "state", "s", "open", "open, closed, or all")
	list.Flags().IntVarP(&limit, "limit", "L", 30, "maximum number to show")

	var comments bool
	view := &cobra.Command{
		Use:   "view NUMBER",
		Short: "Show an issue",
		Args:  wrapArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
				return err
			}
			n, err := parseNumber(args[0])
			if err != nil {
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
			is, err := gh.GetIssue(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			out := map[string]any{"issue": is}
			var cs []github.Comment
			if comments {
				if cs, err = gh.ListComments(ctx, owner, repo, n); err != nil {
					return err
				}
				out["comments"] = cs
			}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "#%d %s [%s]\nby %s   %s\n", is.Number, is.Title, is.State, is.User.Login, is.HTMLURL)
				if d := is.Dependencies; d != nil && (d.BlockedBy > 0 || d.Blocking > 0) {
					fmt.Fprintf(w, "Blocked by: %d   Blocking: %d\n", d.BlockedBy, d.Blocking)
				}
				if s := is.SubIssues; s != nil && s.Total > 0 {
					fmt.Fprintf(w, "Sub-issues: %d/%d completed\n", s.Completed, s.Total)
				}
				fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(is.Body))
				for _, c := range cs {
					fmt.Fprintf(w, "\n--- %s (%s)\n%s\n", c.User.Login, c.CreatedAt, strings.TrimSpace(c.Body))
				}
			})
		},
	}
	view.Flags().BoolVarP(&comments, "comments", "c", false, "include comments")
	cmd.AddCommand(list, view)
	return cmd
}

type statusResult struct {
	Repo           string     `json:"repo"`
	Private        bool       `json:"private"`
	DefaultBranch  string     `json:"default_branch"`
	Rulesets       []string   `json:"rulesets"`
	Branch         string     `json:"branch,omitempty"`
	LocalSHA       string     `json:"local_sha,omitempty"`
	RemoteSHA      string     `json:"remote_sha,omitempty"`
	Sync           string     `json:"sync,omitempty"` // up-to-date, ahead, behind, diverged, not-pushed
	Protected      bool       `json:"branch_protected"`
	ProtectedWhy   string     `json:"protected_reason,omitempty"`
	PR             *prSummary `json:"pull_request,omitempty"`
	AllowedActions []string   `json:"allowed_actions"`
}

func newStatusCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Summarize the repo, current branch, its PR, and what the agent may do",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
				return err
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
			res := &statusResult{Repo: info.FullName, Private: info.Private, DefaultBranch: info.DefaultBranch}
			if rs, err := gh.ListRulesets(ctx, owner, repo); err == nil {
				for _, r := range rs {
					res.Rulesets = append(res.Rulesets, r.Name)
				}
			}
			for _, c := range policy.Catalog {
				if p.Allows(c.Name) {
					res.AllowedActions = append(res.AllowedActions, string(c.Name))
				}
			}
			g := a.git()
			if branch, err := g.CurrentBranch(ctx); err == nil {
				res.Branch = branch
				res.LocalSHA, _ = g.BranchCommit(ctx, branch)
				res.Protected, res.ProtectedWhy = p.BranchProtected(branch, info.DefaultBranch)
				sha, exists, err := gh.BranchSHA(ctx, owner, repo, branch)
				if err != nil {
					return err
				}
				res.RemoteSHA = sha
				switch {
				case !exists:
					res.Sync = "not-pushed"
				case sha == res.LocalSHA:
					res.Sync = "up-to-date"
				case !g.HasCommit(ctx, sha):
					res.Sync = "behind-or-diverged (run git fetch)"
				default:
					if ok, _ := g.IsAncestor(ctx, sha, res.LocalSHA); ok {
						res.Sync = "ahead"
					} else if ok, _ := g.IsAncestor(ctx, res.LocalSHA, sha); ok {
						res.Sync = "behind"
					} else {
						res.Sync = "diverged"
					}
				}
				res.PR = summarize(a.findPR(ctx, gh, owner, repo, branch))
			}
			return a.emit(res, func(w io.Writer) {
				vis := "public"
				if res.Private {
					vis = "private"
				}
				fmt.Fprintf(w, "Repository:     %s (%s)\n", res.Repo, vis)
				fmt.Fprintf(w, "Default branch: %s\n", res.DefaultBranch)
				if len(res.Rulesets) > 0 {
					fmt.Fprintf(w, "Rulesets:       %s\n", strings.Join(res.Rulesets, ", "))
				} else {
					fmt.Fprintf(w, "Rulesets:       none (plain git can push to, force-push, or delete any branch)\n")
				}
				if res.Branch != "" {
					fmt.Fprintf(w, "Branch:         %s (%s)\n", res.Branch, res.Sync)
					if res.Protected {
						fmt.Fprintf(w, "Note:           this is %s; make a branch (git switch -c <name>) and open a PR\n", res.ProtectedWhy)
					}
					if res.PR != nil {
						fmt.Fprintf(w, "Pull request:   #%d %s (%s)\n", res.PR.Number, res.PR.URL, res.PR.State)
					} else {
						fmt.Fprintf(w, "Pull request:   none\n")
					}
				}
				fmt.Fprintf(w, "Allowed:        %s\n", strings.Join(res.AllowedActions, ", "))
			})
		},
	}
}
