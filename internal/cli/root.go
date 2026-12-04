package cli

import (
	"github.com/spf13/cobra"
)

const rootLong = `gh-agent is a GitHub CLI with a deliberately small set of actions, built for AI agents.

It only does what needs the GitHub API: create repositories, and open, edit,
merge (into non-protected branches), and inspect pull requests. It cannot delete
anything or merge into the default branch, main, master, production, or prod.
Anything git can do itself (clone, fetch, push, branches) is left to git; the
rulesets gh-agent adds to new repositories stop git from pushing to the default
branch, force-pushing, or deleting branches. Every request gh-agent sends is
checked against a built-in allowlist and the local policy, and every invocation
is written to an audit log.

Typical workflow:
  git switch -c fix/login-timeout       # branch, commit, and push with git
  git commit -am "Fix login timeout"
  git push -u origin fix/login-timeout
  gh-agent pr create --title "Fix login timeout" --body "Why and what changed"
  gh-agent pr checks                         # see CI results for the branch's PR
  gh-agent pr merge                          # merge into non-protected branches (never main/master/production/prod)

Run "gh-agent policy" to see exactly what is allowed on this machine.

Exit codes: 0 ok, 1 error, 2 usage error, 3 denied by policy.`

func newRoot(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:           "gh-agent",
		Short:         "A deliberately narrow GitHub CLI for AI agents",
		Long:          rootLong,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.PersistentFlags().StringVarP(&a.repoFlag, "repo", "R", "", "target repository as OWNER/NAME (default: from the \"origin\" remote)")
	root.PersistentFlags().BoolVar(&a.jsonOut, "json", false, "print machine-readable JSON")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &usageError{err} })
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddGroup(
		&cobra.Group{ID: "work", Title: "Work on code:"},
		&cobra.Group{ID: "look", Title: "Look around:"},
		&cobra.Group{ID: "setup", Title: "Setup and safety:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = group
			root.AddCommand(c)
		}
	}
	add("work", newPRCmd(a), newRepoCmd(a))
	add("look", newStatusCmd(a), newIssueCmd(a))
	add("setup", newPolicyCmd(a), newAuthCmd(a), newDoctorCmd(a))
	return root
}
