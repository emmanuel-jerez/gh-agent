package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"gh-agent/internal/github"
	"gh-agent/internal/policy"
)

func newPRCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pr",
		Short: "Open, edit, merge, and inspect pull requests (no deleting)",
		Long: `Work with pull requests. Commands that take a NUMBER default to the open pull
request for the current branch when NUMBER is left out.

"pr merge" merges only into bases that aren't protected; a human merges into
the default branch and the other protected bases ("gh-agent policy" lists them).`,
	}
	cmd.AddCommand(
		newPRCreateCmd(a), newPREditCmd(a), newPRDraftCmd(a, false), newPRDraftCmd(a, true),
		newPRCommentCmd(a), newPRStateCmd(a, "closed"), newPRStateCmd(a, "open"), newPRMergeCmd(a),
		newPRViewCmd(a), newPRListCmd(a), newPRDiffCmd(a), newPRChecksCmd(a),
	)
	return cmd
}

// resolvePR returns the PR number from args, or the open PR for the current branch.
func (a *app) resolvePR(ctx context.Context, gh *github.Client, owner, repo string, args []string) (int, error) {
	if len(args) == 1 {
		return parseNumber(args[0])
	}
	branch, err := a.git().CurrentBranch(ctx)
	if err != nil {
		return 0, &hintError{"no pull request number given and no current branch", "pass the PR number"}
	}
	pr := a.findPR(ctx, gh, owner, repo, branch)
	if pr == nil {
		return 0, &hintError{fmt.Sprintf("no open pull request for branch %q", branch), "pass the PR number, or create one with gh-agent pr create"}
	}
	return pr.Number, nil
}

func newPRCreateCmd(a *app) *cobra.Command {
	var title, body, bodyFile, base, head string
	var draft bool
	var labels, reviewers []string
	cmd := &cobra.Command{
		Use:   "create --title TITLE [--body TEXT | --body-file FILE]",
		Short: "Open a pull request from a pushed branch",
		Long: `Open a pull request from --head (default: the current branch) into --base
(default: the repository's default branch). The head branch must already be
pushed with git ("git push -u origin <branch>"). If an open PR for the branch already exists, it is
shown instead of creating a duplicate.`,
		Args: wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapPRCreate); err != nil {
				return err
			}
			if strings.TrimSpace(title) == "" {
				return &usageError{errors.New("--title is required")}
			}
			text, err := a.readText(body, bodyFile)
			if err != nil {
				return err
			}
			if err := checkText(title, text); err != nil {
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
			g := a.git()
			if head == "" {
				if head, err = g.CurrentBranch(ctx); err != nil {
					return err
				}
			}
			if err := policy.ValidBranchName(head); err != nil {
				return deny(err.Error(), "")
			}
			def, err := gh.DefaultBranch(ctx, owner, repo)
			if err != nil {
				return err
			}
			if prot, why := p.BranchProtected(head, def); prot {
				return deny(fmt.Sprintf("a pull request can't come from %q: it is %s", head, why), "create a branch for your work: git switch -c <name>, then git push -u origin <name>")
			}
			if base == "" {
				base = def
			}
			if strings.EqualFold(base, head) {
				return &usageError{errors.New("--base and --head are the same branch")}
			}
			remoteSHA, exists, err := gh.BranchSHA(ctx, owner, repo, head)
			if err != nil {
				return err
			}
			if !exists {
				return &hintError{fmt.Sprintf("branch %q is not on GitHub yet", head), "push it first: git push -u origin " + head}
			}
			if local, err := g.BranchCommit(ctx, head); err == nil && local != remoteSHA {
				a.warn("your local %q differs from GitHub's copy; git push to include your latest commits", head)
			}
			if existing := a.findPR(ctx, gh, owner, repo, head); existing != nil {
				out := map[string]any{"created": false, "pull_request": summarize(existing)}
				return a.emit(out, func(w io.Writer) {
					fmt.Fprintf(w, "An open pull request already exists for %s: #%d %s\n", head, existing.Number, existing.HTMLURL)
					fmt.Fprintf(w, "Change it with: gh-agent pr edit %d --title ... --body ...\n", existing.Number)
				})
			}
			if f := p.PR.BodyFooter; f != "" {
				text = strings.TrimRight(text, "\n") + "\n\n" + f
			}
			pr, err := gh.CreatePull(ctx, owner, repo, github.NewPull{Title: title, Body: text, Head: head, Base: base, Draft: draft})
			if err != nil {
				return err
			}
			warnings := a.addPRExtras(ctx, gh, owner, repo, pr.Number, labels, reviewers, nil)
			out := map[string]any{"created": true, "pull_request": summarize(pr), "warnings": warnings}
			return a.emit(out, func(w io.Writer) {
				kind := "pull request"
				if pr.Draft {
					kind = "draft pull request"
				}
				fmt.Fprintf(w, "Opened %s #%d: %s\n  %s\n  %s -> %s\n", kind, pr.Number, pr.Title, pr.HTMLURL, head, base)
				for _, s := range warnings {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
			})
		},
	}
	f := cmd.Flags()
	f.StringVarP(&title, "title", "t", "", "pull request title (required)")
	f.StringVarP(&body, "body", "b", "", "pull request description (Markdown)")
	f.StringVarP(&bodyFile, "body-file", "F", "", "read the description from a file (\"-\" for stdin)")
	f.StringVarP(&base, "base", "B", "", "branch to merge into (default: the default branch)")
	f.StringVarP(&head, "head", "H", "", "branch with your changes (default: the current branch)")
	f.BoolVarP(&draft, "draft", "d", false, "open as a draft")
	f.StringSliceVarP(&labels, "label", "l", nil, "add labels (needs pr_edit)")
	f.StringSliceVarP(&reviewers, "reviewer", "r", nil, "request reviews from these users (needs pr_edit)")
	return cmd
}

// addPRExtras adds labels, reviewers, and assignees, turning failures into warnings.
func (a *app) addPRExtras(ctx context.Context, gh *github.Client, owner, repo string, n int, labels, reviewers, assignees []string) []string {
	if len(labels)+len(reviewers)+len(assignees) == 0 {
		return nil
	}
	if !a.pol.Allows(policy.CapPREdit) {
		return []string{"labels, reviewers, and assignees were skipped because pr_edit is turned off"}
	}
	var warns []string
	if len(labels) > 0 {
		if err := gh.AddLabels(ctx, owner, repo, n, labels); err != nil {
			warns = append(warns, "could not add labels: "+err.Error())
		}
	}
	if len(reviewers) > 0 {
		if err := gh.RequestReviewers(ctx, owner, repo, n, reviewers); err != nil {
			warns = append(warns, "could not request reviewers: "+err.Error())
		}
	}
	if len(assignees) > 0 {
		if err := gh.AddAssignees(ctx, owner, repo, n, assignees); err != nil {
			warns = append(warns, "could not add assignees: "+err.Error())
		}
	}
	return warns
}

func newPREditCmd(a *app) *cobra.Command {
	var title, body, bodyFile, appendBody, base string
	var labels, reviewers, assignees []string
	cmd := &cobra.Command{
		Use:   "edit [NUMBER]",
		Short: "Change a pull request's title, description, or base; add labels and reviewers",
		Long: `Edit a pull request. Labels, reviewers, and assignees can only be added, not
removed. Use --append-body to add to the description without replacing it.
GitHub keeps the history of description edits.`,
		Args: wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapPREdit); err != nil {
				return err
			}
			fl := cmd.Flags()
			replacing := fl.Changed("body") || fl.Changed("body-file")
			if replacing && fl.Changed("append-body") {
				return &usageError{errors.New("use either --body/--body-file or --append-body")}
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, _, err := a.client(ctx)
			if err != nil {
				return err
			}
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			fields := map[string]any{}
			if fl.Changed("title") {
				if strings.TrimSpace(title) == "" {
					return &usageError{errors.New("--title can't be empty")}
				}
				fields["title"] = title
			}
			if replacing {
				text, err := a.readText(body, bodyFile)
				if err != nil {
					return err
				}
				fields["body"] = text
			}
			if fl.Changed("append-body") {
				cur, err := gh.GetPull(ctx, owner, repo, n)
				if err != nil {
					return err
				}
				fields["body"] = strings.TrimRight(cur.Body, "\n") + "\n\n" + appendBody
			}
			if fl.Changed("base") {
				fields["base"] = base
			}
			// Check only text the agent is adding, not what was already there.
			newText := []string{title, appendBody}
			if replacing {
				newText = append(newText, fields["body"].(string))
			}
			if err := checkText(newText...); err != nil {
				return err
			}
			if len(fields) == 0 && len(labels)+len(reviewers)+len(assignees) == 0 {
				return &usageError{errors.New("nothing to change; pass --title, --body, --append-body, --base, --add-label, --add-reviewer, or --add-assignee")}
			}
			var pr *github.PullRequest
			if len(fields) > 0 {
				if pr, err = gh.UpdatePull(ctx, owner, repo, n, fields); err != nil {
					return err
				}
			}
			warnings := a.addPRExtras(ctx, gh, owner, repo, n, labels, reviewers, assignees)
			if pr == nil {
				if pr, err = gh.GetPull(ctx, owner, repo, n); err != nil {
					return err
				}
			}
			out := map[string]any{"pull_request": summarize(pr), "warnings": warnings}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "Updated pull request #%d: %s\n  %s\n", pr.Number, pr.Title, pr.HTMLURL)
				for _, s := range warnings {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
			})
		},
	}
	f := cmd.Flags()
	f.StringVarP(&title, "title", "t", "", "new title")
	f.StringVarP(&body, "body", "b", "", "replace the description")
	f.StringVarP(&bodyFile, "body-file", "F", "", "replace the description with a file's contents (\"-\" for stdin)")
	f.StringVar(&appendBody, "append-body", "", "append text to the description")
	f.StringVarP(&base, "base", "B", "", "change the branch to merge into")
	f.StringSliceVar(&labels, "add-label", nil, "add labels")
	f.StringSliceVar(&reviewers, "add-reviewer", nil, "request reviews from users")
	f.StringSliceVar(&assignees, "add-assignee", nil, "add assignees")
	return cmd
}

func newPRDraftCmd(a *app, toDraft bool) *cobra.Command {
	use, short := "ready [NUMBER]", "Mark a draft pull request as ready for review"
	if toDraft {
		use, short = "draft [NUMBER]", "Convert a pull request back to a draft"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapPREdit); err != nil {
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
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			pr, err := gh.GetPull(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			if pr.State != "open" {
				return &hintError{fmt.Sprintf("pull request #%d is %s", n, pr.State), ""}
			}
			changed := pr.Draft != toDraft
			if changed {
				if err := gh.SetDraft(ctx, owner, repo, n, pr.NodeID, toDraft); err != nil {
					return err
				}
				pr.Draft = toDraft
			}
			out := map[string]any{"pull_request": summarize(pr), "changed": changed}
			return a.emit(out, func(w io.Writer) {
				state := "ready for review"
				if pr.Draft {
					state = "a draft"
				}
				if changed {
					fmt.Fprintf(w, "Pull request #%d is now %s.\n", n, state)
				} else {
					fmt.Fprintf(w, "Pull request #%d was already %s.\n", n, state)
				}
			})
		},
	}
}

func newPRCommentCmd(a *app) *cobra.Command {
	var body, bodyFile string
	cmd := &cobra.Command{
		Use:   "comment [NUMBER] --body TEXT",
		Short: "Add a comment to a pull request",
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapPRComment); err != nil {
				return err
			}
			text, err := a.readText(body, bodyFile)
			if err != nil {
				return err
			}
			if strings.TrimSpace(text) == "" {
				return &usageError{errors.New("--body or --body-file is required")}
			}
			if err := checkText(text); err != nil {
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
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			c, err := gh.AddComment(ctx, owner, repo, n, text)
			if err != nil {
				return err
			}
			return a.emit(c, func(w io.Writer) { fmt.Fprintf(w, "Commented on #%d: %s\n", n, c.HTMLURL) })
		},
	}
	cmd.Flags().StringVarP(&body, "body", "b", "", "comment text (Markdown)")
	cmd.Flags().StringVarP(&bodyFile, "body-file", "F", "", "read the comment from a file (\"-\" for stdin)")
	return cmd
}

func newPRStateCmd(a *app, state string) *cobra.Command {
	use, short, capability := "close [NUMBER]", "Close a pull request without merging (reversible)", policy.CapPRClose
	if state == "open" {
		use, short, capability = "reopen NUMBER", "Reopen a closed pull request", policy.CapPRReopen
	}
	var comment string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(capability); err != nil {
				return err
			}
			if state == "open" && len(args) == 0 {
				return &usageError{errors.New("give the number of the pull request to reopen")}
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, _, err := a.client(ctx)
			if err != nil {
				return err
			}
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			if comment != "" {
				if err := a.require(policy.CapPRComment); err != nil {
					return err
				}
				if err := checkText(comment); err != nil {
					return err
				}
				if _, err := gh.AddComment(ctx, owner, repo, n, comment); err != nil {
					return err
				}
			}
			pr, err := gh.UpdatePull(ctx, owner, repo, n, map[string]any{"state": state})
			if err != nil {
				return err
			}
			return a.emit(summarize(pr), func(w io.Writer) {
				verb := "Closed"
				if state == "open" {
					verb = "Reopened"
				}
				fmt.Fprintf(w, "%s pull request #%d: %s\n", verb, pr.Number, pr.HTMLURL)
			})
		},
	}
	cmd.Flags().StringVarP(&comment, "comment", "c", "", "leave a comment explaining why (needs pr_comment)")
	return cmd
}

type mergeResult struct {
	Number int    `json:"number"`
	Base   string `json:"base"`
	Method string `json:"method"`
	SHA    string `json:"sha"`
	Merged bool   `json:"merged"`
	URL    string `json:"url"`
}

func newPRMergeCmd(a *app) *cobra.Command {
	var method string
	cmd := &cobra.Command{
		Use:   "merge [NUMBER]",
		Short: "Merge a pull request into a base branch that isn't protected",
		Long: `Merge a pull request into its base branch. Merging into the repository's
default branch, ` + strings.Join(policy.AlwaysProtectedBases, ", ") + `, or a merge_protected_bases pattern
is refused: a human merges those.

Without --method, gh-agent uses the first of ` + strings.Join(policy.MergeMethods, ", ") + ` that the
repository allows. It never falls back to another method after GitHub refuses
one. The merge names the head commit gh-agent checked, so commits pushed after
that are not merged (GitHub answers 409 and nothing is merged).

gh-agent does not wait for CI or approvals; GitHub enforces whatever the
base branch's rulesets require.`,
		Args: wrapArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if method != "" && !slices.Contains(policy.MergeMethods, method) {
				return &usageError{fmt.Errorf("--method must be one of %s, got %q", strings.Join(policy.MergeMethods, ", "), method)}
			}
			for _, c := range []policy.Capability{policy.CapPRMerge, policy.CapRead} {
				if err := a.require(c); err != nil {
					return err
				}
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, p, err := a.client(ctx)
			if err != nil {
				return err
			}
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			pr, err := gh.GetPull(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			switch {
			case pr.Merged:
				return &hintError{fmt.Sprintf("pull request #%d is already merged", n), ""}
			case pr.State != "open":
				return &hintError{fmt.Sprintf("pull request #%d is %s", n, pr.State), "reopen it first with gh-agent pr reopen"}
			case pr.Draft:
				return &hintError{fmt.Sprintf("pull request #%d is a draft", n), "mark it ready with gh-agent pr ready, then merge"}
			}
			def, err := gh.DefaultBranch(ctx, owner, repo)
			if err != nil {
				return err
			}
			if prot, why := p.MergeBaseProtected(pr.Base.Ref, def); prot {
				return deny(fmt.Sprintf("pull request #%d cannot be merged into %q: it is %s", n, pr.Base.Ref, why), "a human merges into protected branches; leave the pull request open for them")
			}
			info, err := gh.GetRepo(ctx, owner, repo)
			if err != nil {
				return err
			}
			chosen, err := chooseMergeMethod(info, method)
			if err != nil {
				return err
			}
			res, err := gh.MergePull(ctx, owner, repo, n, chosen, pr.Head.SHA)
			if err != nil {
				return explainMergeError(err, n, chosen, pr.Stack)
			}
			if !res.Merged {
				return &hintError{fmt.Sprintf("GitHub did not merge pull request #%d: %s", n, res.Message), ""}
			}
			out := mergeResult{Number: n, Base: pr.Base.Ref, Method: chosen, SHA: res.SHA, Merged: true, URL: pr.HTMLURL}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "Merged #%d into %s (%s): %s\n", n, pr.Base.Ref, chosen, res.SHA)
			})
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "merge method: "+strings.Join(policy.MergeMethods, ", ")+" (default: the first the repository allows)")
	return cmd
}

// chooseMergeMethod returns want if the repository allows it, or else the
// first method in policy.MergeMethods it allows.
func chooseMergeMethod(r *github.Repo, want string) (string, error) {
	allowed := map[string]*bool{"rebase": r.AllowRebaseMerge, "squash": r.AllowSquashMerge, "merge": r.AllowMergeCommit}
	if allowed["rebase"] == nil && allowed["squash"] == nil && allowed["merge"] == nil {
		return "", &hintError{"GitHub did not say which merge methods this repository allows",
			"merging needs a token with Contents: read and write on this repository; see `gh-agent auth status`"}
	}
	var ok []string
	for _, m := range policy.MergeMethods {
		if v := allowed[m]; v != nil && *v {
			ok = append(ok, m)
		}
	}
	switch {
	case len(ok) == 0:
		return "", &hintError{"this repository allows no merge method", ""}
	case want == "":
		return ok[0], nil
	case slices.Contains(ok, want):
		return want, nil
	}
	return "", &hintError{fmt.Sprintf("this repository does not allow %s merges", want), "it allows: " + strings.Join(ok, ", ")}
}

// explainMergeError adds what to do next to GitHub's refusals of a merge.
func explainMergeError(err error, n int, method string, stack *github.PullRequestStack) error {
	var ae *github.APIError
	if !errors.As(err, &ae) {
		return err
	}
	switch ae.Status {
	case http.StatusConflict:
		return &hintError{fmt.Sprintf("GitHub refused to merge pull request #%d: %s (its head changed after gh-agent checked it, so nothing was merged)", n, ae.Message), "look at the new commits, then run gh-agent pr merge again"}
	case http.StatusMethodNotAllowed:
		msg := fmt.Sprintf("GitHub refused to %s pull request #%d: %s", method, n, ae.Message)
		if stack != nil {
			return &hintError{msg, "gh-agent cannot merge a GitHub stack. Ask a human to review the stack and merge it on GitHub"}
		}
		hint := "if it has conflicts, update the branch and push; "
		if method == "rebase" {
			hint += "if a rebase can't apply, try --method squash; "
		}
		hint += "a ruleset on the base may also require checks, approvals, linear history, a merge queue, or another --method"
		return &hintError{msg, hint}
	}
	return err
}

func newPRViewCmd(a *app) *cobra.Command {
	var comments bool
	cmd := &cobra.Command{
		Use:   "view [NUMBER]",
		Short: "Show a pull request (add --comments for the discussion and reviews)",
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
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
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			pr, err := gh.GetPull(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			out := map[string]any{"pull_request": pr}
			var cs, rcs []github.Comment
			var rvs []github.Review
			if comments {
				if cs, err = gh.ListComments(ctx, owner, repo, n); err != nil {
					return err
				}
				if rvs, err = gh.ListReviews(ctx, owner, repo, n); err != nil {
					return err
				}
				if rcs, err = gh.ListReviewComments(ctx, owner, repo, n); err != nil {
					return err
				}
				out["comments"], out["reviews"], out["review_comments"] = cs, rvs, rcs
			}
			return a.emit(out, func(w io.Writer) {
				state := pr.State
				if pr.Merged {
					state = "merged"
				} else if pr.Draft {
					state += ", draft"
				}
				fmt.Fprintf(w, "#%d %s [%s]\n", pr.Number, pr.Title, state)
				fmt.Fprintf(w, "%s -> %s   by %s   %s\n", pr.Head.Ref, pr.Base.Ref, pr.User.Login, pr.HTMLURL)
				if pr.Stack != nil {
					fmt.Fprintln(w, stackText(pr.Stack))
				}
				if pr.Mergeable != nil {
					fmt.Fprintf(w, "Mergeable: %s (%s)   +%d -%d in %d files, %d commits\n", check(*pr.Mergeable), pr.MergeableState, pr.Additions, pr.Deletions, pr.ChangedFiles, pr.Commits)
				}
				if len(pr.Labels) > 0 {
					var ls []string
					for _, l := range pr.Labels {
						ls = append(ls, l.Name)
					}
					fmt.Fprintf(w, "Labels: %s\n", strings.Join(ls, ", "))
				}
				fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(pr.Body))
				if !comments {
					return
				}
				for _, r := range rvs {
					if r.State == "COMMENTED" && r.Body == "" {
						continue
					}
					fmt.Fprintf(w, "\n--- review by %s: %s (%s)\n%s\n", r.User.Login, r.State, r.SubmittedAt, strings.TrimSpace(r.Body))
				}
				for _, c := range rcs {
					line := ""
					if c.Line != nil {
						line = fmt.Sprintf(":%d", *c.Line)
					}
					fmt.Fprintf(w, "\n--- %s on %s%s (%s)\n%s\n", c.User.Login, c.Path, line, c.CreatedAt, strings.TrimSpace(c.Body))
				}
				for _, c := range cs {
					fmt.Fprintf(w, "\n--- %s (%s)\n%s\n", c.User.Login, c.CreatedAt, strings.TrimSpace(c.Body))
				}
			})
		},
	}
	cmd.Flags().BoolVarP(&comments, "comments", "c", false, "include comments, reviews, and inline review comments")
	return cmd
}

func newPRListCmd(a *app) *cobra.Command {
	var state string
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List pull requests",
		Args:  wrapArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := a.require(policy.CapRead); err != nil {
				return err
			}
			switch state {
			case "open", "closed", "all":
			default:
				return &usageError{fmt.Errorf("--state must be open, closed, or all")}
			}
			owner, repo, err := a.slug(ctx)
			if err != nil {
				return err
			}
			gh, _, err := a.client(ctx)
			if err != nil {
				return err
			}
			prs, err := gh.ListPulls(ctx, owner, repo, state, "", limit)
			if err != nil {
				return err
			}
			list := make([]*prSummary, len(prs))
			for i := range prs {
				list[i] = summarize(&prs[i])
			}
			return a.emit(list, func(w io.Writer) {
				for _, pr := range prs {
					tag := pr.State
					if pr.Draft {
						tag = "draft"
					}
					fmt.Fprintf(w, "#%-5d %-7s %-50s %s", pr.Number, tag, firstLine(pr.Title, 50), pr.Head.Ref)
					if pr.Stack != nil {
						fmt.Fprint(w, "   ", stackText(pr.Stack))
					}
					fmt.Fprintln(w)
				}
				if len(prs) == 0 {
					fmt.Fprintf(w, "No %s pull requests.\n", state)
				}
			})
		},
	}
	cmd.Flags().StringVarP(&state, "state", "s", "open", "open, closed, or all")
	cmd.Flags().IntVarP(&limit, "limit", "L", 30, "maximum number to show")
	return cmd
}

func newPRDiffCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "diff [NUMBER]",
		Short: "Print a pull request's diff",
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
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
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			diff, err := gh.GetPullDiff(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			return a.emit(map[string]any{"number": n, "diff": diff}, func(w io.Writer) { fmt.Fprint(w, diff) })
		},
	}
}

type checkResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // queued, in_progress, completed
	Result string `json:"result"` // success, failure, neutral, skipped, pending...
	URL    string `json:"url,omitempty"`
}

func newPRChecksCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "checks [NUMBER]",
		Short: "Show CI check results for a pull request",
		Args:  wrapArgs(cobra.MaximumNArgs(1)),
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
			n, err := a.resolvePR(ctx, gh, owner, repo, args)
			if err != nil {
				return err
			}
			pr, err := gh.GetPull(ctx, owner, repo, n)
			if err != nil {
				return err
			}
			var checks []checkResult
			var notes []string
			counts := map[string]int{}
			addRun := func(name, status, conclusion, url string) {
				res := conclusion
				if status != "completed" {
					res = "pending"
				}
				counts[res]++
				checks = append(checks, checkResult{Name: name, Status: status, Result: res, URL: url})
			}
			// Check runs are the complete picture, but fine-grained tokens can't
			// read them; Actions workflow runs (Actions: read) are the fallback.
			if runs, err := gh.CheckRuns(ctx, owner, repo, pr.Head.SHA); err == nil {
				for _, r := range runs {
					addRun(r.Name, r.Status, r.Conclusion, r.HTMLURL)
				}
			} else if wruns, werr := gh.WorkflowRuns(ctx, owner, repo, pr.Head.SHA); werr == nil {
				for _, r := range wruns {
					addRun(r.Name, r.Status, r.Conclusion, r.HTMLURL)
				}
			} else {
				notes = append(notes, "could not read check runs or Actions runs; give the token the \"Actions: read\" permission to see GitHub Actions results")
			}
			if st, err := gh.CombinedStatus(ctx, owner, repo, pr.Head.SHA); err == nil {
				for _, s := range st.Statuses {
					counts[s.State]++
					checks = append(checks, checkResult{Name: s.Context, Status: "status", Result: s.State, URL: s.TargetURL})
				}
			} else {
				notes = append(notes, "could not read commit statuses: "+err.Error())
			}
			overall := "success"
			switch {
			case len(checks) == 0:
				overall = "none"
			case counts["failure"]+counts["error"]+counts["timed_out"]+counts["cancelled"]+counts["action_required"] > 0:
				overall = "failure"
			case counts["pending"] > 0:
				overall = "pending"
			}
			if overall == "none" && len(notes) > 0 {
				overall = "unknown"
			}
			out := map[string]any{"number": n, "sha": pr.Head.SHA, "overall": overall, "checks": checks, "notes": notes}
			return a.emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "PR #%d at %.10s: %s\n", n, pr.Head.SHA, overall)
				for _, c := range checks {
					fmt.Fprintf(w, "  %-10s %s  %s\n", c.Result, c.Name, c.URL)
				}
				for _, s := range notes {
					fmt.Fprintf(w, "  ! %s\n", s)
				}
			})
		},
	}
}
