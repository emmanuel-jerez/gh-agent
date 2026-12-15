# gh-agent: a narrow GitHub CLI for AI agents

`gh-agent` is a GitHub CLI with a deliberately small set of actions. You give it to
coding agents instead of `gh`, then turn on more abilities one at a time as you
come to trust them.

gh-agent only does things that **need the GitHub API**. Anything git can do by
itself (clone, fetch, push, create or delete branches and tags) is left to
git. Those git operations are kept safe by the GitHub rulesets gh-agent adds to the
repositories it creates, which GitHub enforces no matter which tool pushes.

| gh-agent can | gh-agent can't (by design: there is no code for it) |
|---|---|
| Create repos (off by default; needs Administration: write), with guardrail rulesets | Anything git does: clone, fetch, push, branches, tags |
| Open PRs; edit title/body/base, draft/ready; add labels, reviewers, assignees; comment | Merge into the default branch or another protected base (see "Merging pull requests") |
| Merge PRs into bases that aren't protected, such as an integration branch | |
| Read repos, PRs, diffs, reviews, CI checks, issues | Delete anything: repos, comments, labels |
| Close/reopen PRs (close is off by default) | Change visibility, settings, collaborators, secrets, webhooks |
| | Make arbitrary API calls (there is no `gh-agent api`) |

Every request is checked twice: once by the command, then again by an HTTP
transport (`internal/guard`) that only sends requests on a fixed allowlist.
DELETE requests are refused outright. `gh-agent policy endpoints` prints the whole
allowlist. PR titles, bodies, and comments are checked for credentials before
they're sent. Every invocation is appended to `~/.local/state/gh-agent/audit.log`.

## Setup

```sh
./install.sh                 # builds ./bin/gh-agent and copies it to ~/.local/bin/gh-agent (or: make install)
editor ~/.config/bws/gh-agent.env # this machine's BWS access token (see below)
gh-agent doctor                   # checks the setup and looks for ways around gh-agent
gh-agent policy                   # shows what's allowed
gh-agent policy init              # optional: writes ~/.config/gh-agent/policy.toml to edit
```

### The token comes from Bitwarden Secrets Manager

gh-agent expects the BWS workflow. Its GitHub token is stored once, in
Bitwarden Secrets Manager, and gh-agent fetches it on every run. The token is
never written to the machine, and rotating it in Bitwarden updates every
machine at once. gh-agent runs on Linux and macOS.

In Bitwarden, once:

1. Create a project for gh-agent and a secret in it named exactly
   `GH_AGENT_TOKEN`, holding gh-agent's fine-grained token (next section).
2. Create a machine account that can read only that project.

On each machine:

1. Install the `bws` CLI and put it on `PATH`. bws-agent's installer does this.
2. Create an access token for the machine account and store it, mode 600, in
   `~/.config/bws/gh-agent.env`:

   ```sh
   mkdir -p ~/.config/bws
   install -m 600 /dev/null ~/.config/bws/gh-agent.env
   editor ~/.config/bws/gh-agent.env   # export BWS_ACCESS_TOKEN=...
   ```

   Use one access token per machine, so one machine can be revoked alone.
3. Run `gh-agent auth status`. It should name your GitHub account and say the
   token is from Bitwarden Secrets Manager.

Only `BWS_*` lines in that file are read, as literal values. gh-agent hands
them to `bws` through its environment and ignores any `BWS_*` variable already
set in the shell, so the lookup always uses this file's account.

Where gh-agent looks for its token, in order:

1. the `GH_AGENT_TOKEN` environment variable, for a one-off run with a
   different token;
2. Bitwarden Secrets Manager, through `~/.config/bws/gh-agent.env`.

There is no token file and no `gh-agent auth login`. A machine without the BWS
env file has no token, and a BWS failure is an error.

Each run makes one request to Bitwarden before it talks to GitHub.

### One token for the API and for git

gh-agent works like the GitHub CLI here: the one token it is set up with serves
both its own API calls and git. After `gh-agent auth setup-git`, git asks
gh-agent for that token whenever it talks to `https://github.com`, so clone,
fetch, pull, and push work in every repository on the machine.

```sh
gh-agent auth setup-git                # once per machine
gh-agent auth setup-git --rewrite-ssh  # also send git@github.com: remotes over HTTPS
```

`setup-git` edits the global git configuration (`~/.gitconfig`). It replaces
any credential helper configured for `https://github.com` and leaves other
hosts alone. To undo it:
`git config --global --unset-all credential.https://github.com.helper`.
Git gets the token over HTTPS for `github.com` only. Remotes written as
`git@github.com:OWNER/NAME` keep using SSH keys unless you pass
`--rewrite-ssh`. Nothing is written to disk: git asks again on every network
operation, which adds one request to Bitwarden each time.

Create a fine-grained personal access token at
<https://github.com/settings/personal-access-tokens/new>:

- **Expiration:** 30–90 days.
- **Repository access:** pick specific repositories, or "All repositories" so
  repos you create later are covered without editing the token.
- **Repository permissions:**
  - Metadata: read (always required)
  - Contents: **read and write**, so git can push and `gh-agent pr merge` can
    merge. With read only, clone, fetch, and pull still work, and every push
    and merge is refused.
  - **Workflows: no access.** GitHub then rejects any push that changes
    `.github/workflows/`, so a pushed workflow can't run with the repo's secrets.
  - Pull requests: **read and write**
  - Issues: read (`gh-agent issue …`)
  - Commit statuses: read, and Actions: read (`gh-agent pr checks`; fine-grained
    tokens can't read check runs, so gh-agent reads Actions runs instead)
  - Administration: **read only** (recommended). You create repositories
    yourself; see "Creating repositories" below. Read access is harmless and
    lets gh-agent look at repository settings.
    Choosing **read and write** instead enables `gh-agent repo create` and
    `gh-agent repo protect` (also turn on `repo_create_private` / `repo_protect`
    in the policy). ⚠ It would also let the raw token delete repositories.
    gh-agent never does that, but a leaked token could.
  - Everything else: no access.

Know what one token means. gh-agent's commands still cannot commit or delete,
because there is no code for it, and they merge only into bases that aren't
protected. The token itself can do whatever its
permissions allow: with Contents and Pull requests both writable, someone who
holds the raw token can merge a pull request or commit through the API. What
limits that is on GitHub's side: the rulesets, and a separate agent account
(see "Keeping agents off `main`").

gh-agent never reads `gh`'s token, `GH_TOKEN`, or git's other credentials. If
GitHub says a permission is missing, gh-agent shows the exact permission GitHub
asked for.

## How agents use it

```sh
gh-agent status                                  # repo, current branch, its PR, rulesets
git switch -c fix/login-timeout             # branch, commit, and push with git
git commit -am "Fix login timeout"
git push -u origin fix/login-timeout
gh-agent pr create --title "Fix login timeout" --body "What and why"
gh-agent pr checks                               # CI results
gh-agent pr edit --append-body "Also fixed X"    # more commits: just git push again
```

Exit codes: `0` ok, `1` error, `2` usage error, `3` **denied by policy**.
Denials always say what was refused and suggest an allowed alternative. Every
command takes `--json`.

### Reading stacks and issue dependencies

`gh-agent pr view` and `gh-agent pr list` show a pull request's position and
final target when GitHub identifies it as part of a stack. For example,
`Stack #8 (2 of 3) targets main` means the current PR is second from the
bottom. Its own base can be a different branch. Both commands include
`stack` in their JSON when GitHub supplies it.

`gh-agent issue view` shows how many issues block this one, how many it blocks,
and how many sub-issues are complete. Empty counts stay out of the way.
Both `issue view --json` and `issue list --json` include GitHub's
`issue_dependencies_summary` and `sub_issues_summary` when available.
These details come from the existing requests and need no extra permissions.

### Creating repositories

With the recommended read-only Administration permission, agents can't create
repos. You create them (on github.com, or with your own tools), then add the
repo to gh-agent's token if it doesn't cover "All repositories".

Then add the guardrail rulesets, since a repo you create has none. Either add
them in the repo's Settings → Rules → Rulesets, or run `gh-agent repo protect`
once with a short-lived token that has Administration: read and write:

```sh
# with repo_protect = true in the policy file
GH_AGENT_TOKEN=<temporary admin token> gh-agent repo protect -R OWNER/NAME
```

Delete that temporary token afterwards. gh-agent's everyday token can't change
rulesets, so turning on `repo_protect` doesn't give agents that ability.

If you do give the token Administration: read and write and turn on
`repo_create_private`, `gh-agent repo create` makes the repo and adds the
rulesets in one step. New repositories start with a README; to bring existing
code in, do it on a branch and open a PR (`gh-agent repo create --help` shows
the exact git steps).

Paste this into your agent instructions (`CLAUDE.md`, `AGENTS.md`, …):

```markdown
## GitHub
- Use `git` for clone, fetch, commit, branch, and push. Use `gh-agent` for anything
  else on GitHub (repos, pull requests, reviews, CI checks, issues). Don't use
  `gh`, `curl api.github.com`, or GitHub tokens directly.
- Start with `gh-agent status`. Run `gh-agent policy` to see what you're allowed to do.
- Never work on main. `git switch -c <type>/<name>`, commit, then
  `git push -u origin <branch>` and `gh-agent pr create`.
- Never force-push, delete branches, or push to main; GitHub will refuse, and
  you shouldn't try to work around it.
- If `gh-agent` exits with code 3 ("denied"), don't look for a workaround. Say what
  you needed and ask the human.
- `gh-agent pr merge` merges a PR into a base that isn't protected (for example,
  an integration branch). Merging into main or another protected base is a
  human's job: leave that PR open. gh-agent doesn't wait for CI; check
  `gh-agent pr checks` first when it matters.
- If a push is rejected because GitHub has newer commits: `git pull --no-rebase`,
  then push again. Don't rebase commits you've already pushed.
```

### Merging pull requests

`gh-agent pr merge [NUMBER]` merges a pull request into its base branch, unless
that base is protected. Protected merge bases are:

- each repository's default branch;
- `main`, `master`, `production`, and `prod`, always (exact names, any case;
  `prod/eu` or `production-eu` are not protected);
- any `merge_protected_bases` pattern in the policy. That list can only add
  bases, never remove the ones above. `protected_branches` doesn't affect
  merging: it only limits PR heads, so add e.g. `staging` or `gh-pages` to
  `merge_protected_bases` if merging there would deploy something.

`pr_merge` is on by default. A policy file is read on top of the built-in
defaults, so existing policy files (including `/etc/gh-agent/policy.toml`)
get it on upgrade unless they set `pr_merge = false`.

Without `--method`, gh-agent uses the first of rebase, squash, and merge that
the repository allows. It never retries with another method after GitHub
refuses one; GitHub's reason is shown with a hint (for example, "This branch
can't be rebased": try `--method squash`). The merge names the head commit
gh-agent checked, so a commit pushed after that check makes GitHub refuse the
merge (409) instead of merging unchecked commits. gh-agent doesn't check CI or
approvals; GitHub enforces whatever the base branch's rulesets require.

gh-agent only calls GitHub's synchronous merge endpoint. It can merge an
ordinary PR based on another feature branch. For a native GitHub stack, leave
the merge to a human. GitHub requires `merge-async`, which can merge other
open PRs lower in the stack and accepts `bypass_rules`. That endpoint, merge
queues and auto-merge stay off the allowlist.

## Keeping agents off `main`

1. **gh-agent checks every path to main.** `gh-agent pr merge` refuses
   protected merge bases (see "Merging pull requests"); the command checks the
   PR's base, then the guard reads it again from GitHub before sending the
   merge. gh-agent has no Contents API (which can commit straight to a
   branch), no ref-update API, and no GraphQL beyond two exact-match
   documents for draft/ready. It also refuses to open a PR *from* the default
   branch or a `protected_branches` pattern.
2. **GitHub enforces it for git.** `gh-agent repo create` and `gh-agent repo protect` add two rulesets:
   - `gh-agent: protect default branch`: changes must come through a PR, and the
     branch can't be deleted or force-pushed.
   - `gh-agent: no branch deletion or force-push`: covers every branch, so commits
     can't be destroyed.

   Rulesets apply to every way of writing to the repo: `git push`, the API,
   the web UI. That's what makes leaving pushes to plain git safe. It also
   makes the Actions `GITHUB_TOKEN` read-only. `gh-agent repo protect` adds the same
   rulesets to an existing repo; that needs the `repo_protect` capability,
   which is off by default because it changes how *you* use the repo too.
3. **A separate identity makes it airtight** (recommended next step). If the
   agent uses *your* account, GitHub can't tell you apart: a PR rule with 0
   required approvals stops direct pushes, but not a merge through the raw
   API. Create a machine account for the agent (GitHub allows one) and add it
   to your repos as a collaborator with the **Write** role. Then set
   `required_approvals = 1`. The agent can't approve its own PRs, can't
   change rulesets, and can't delete repos. Nothing reaches `main` without
   your approval.

Limits to know:

- **The merge check is a check, not a lock.** GitHub's merge API can pin the
  head commit but not the base. If a PR's base is changed to `main` between
  the guard reading it and GitHub merging, the merge lands on `main`. On your
  own account with 0 required approvals nothing on GitHub's side stops that;
  a separate agent account with `required_approvals = 1` (point 3) does.

- **Without rulesets, git is unrestricted.** Private repos on a free plan can't
  have rulesets (GitHub requires e.g. Pro), and repos gh-agent didn't create don't
  have them unless someone adds them. There, git can push to main, force-push,
  and delete branches with whatever credential it has. `gh-agent repo create`,
  `gh-agent repo view`, `gh-agent status`, and `gh-agent doctor` all warn about this.
- **Tags aren't covered.** The rulesets protect branches only, so git can push
  or delete tags.
- **Rulesets with no bypass apply to you too.** With "no deletion on any
  branch", merged branches aren't auto-deleted. Clean up by temporarily
  disabling that ruleset, or set `protect_all_branches = false`.
- **Local work isn't covered.** `git reset --hard`, `git clean`, and
  `git branch -D` can destroy work on the machine. Claude Code deny rules
  (below) catch the obvious cases.

## Trust model: what actually stops what

| Layer | Stops | Doesn't stop |
|---|---|---|
| gh-agent's commands, policy, and guard | Accidental or over-eager API actions (merging into protected bases, deleting, settings) through gh-agent | An agent that uses some other credential |
| GitHub rulesets | Force-push, branch deletion, direct pushes to `main`, from any tool | Someone with admin on the repo editing the rulesets (your own account is admin) |
| Narrow token | Workflow pushes (the token lacks Workflows); anything outside its repositories and permissions | Merging or committing through the raw API when Contents and Pull requests are both writable |
| Separate agent account (Write role) | Merging without you, changing rulesets or settings | — enforced by GitHub |
| Token isolation | The agent using gh-agent's token directly | — |

**Token isolation caveat.** gh-agent's token is not stored on the machine, but
the BWS access token that fetches it lives in `~/.config/bws/gh-agent.env`,
readable by your user. An agent running as your user could read it, fetch the
GitHub token, and call the API with `curl`, skipping gh-agent's checks. Agents sometimes do exactly that
when a tool refuses them, just to finish the task. GitHub-side protections
(narrow tokens, rulesets, separate account) still hold in that case. `gh-agent
doctor` says this plainly, and also looks for other routes to the API: `gh`,
`GH_TOKEN`, and OrbStack's `mac` bridge to the macOS host.

Hardening steps, roughly in order of effort:

1. Get `gh-agent doctor` clean: no `gh` login, no `GH_TOKEN`, and let git use
   gh-agent's token (`gh-agent auth setup-git`) rather than SSH keys tied to
   your account.
2. Make the policy root-owned: `sudo mkdir -p /etc/gh-agent && sudo cp
   ~/.config/gh-agent/policy.toml /etc/gh-agent/`. When `/etc/gh-agent/policy.toml` exists,
   gh-agent uses only it and `/etc/gh-agent/token`, ignoring per-user files, env vars,
   BWS, and flags, so agents can't grant themselves capabilities. The token file
   must still be owned by your user (mode 600), so this protects the policy,
   not the token.
3. Use a separate GitHub account for the agent (see above).
4. Run agents as a separate Linux user that can't read gh-agent's token, with a
   small broker running as another user ("broker mode", not built yet).

In Claude Code you can also add speed bumps in `.claude/settings.json`. These
are prefix rules, not a security boundary:

```json
{ "permissions": {
    "allow": ["Bash(gh-agent:*)", "Bash(git push -u origin:*)"],
    "deny":  ["Bash(gh:*)", "Bash(git push --force:*)", "Bash(git push -f:*)",
              "Bash(git push origin --delete:*)", "Bash(git reset --hard:*)",
              "Bash(git clean:*)", "Bash(git branch -D:*)",
              "Read(~/.config/gh-agent/**)", "Read(~/.config/bws/**)"] } }
```

## Policy and growing trust

Each capability is one narrow action that is either on or off (`gh-agent policy`
lists them with a risk level). Turn one on by editing the policy file. Unknown
keys are errors, so a typo can't silently change access.

| Capability | Default | Risk |
|---|---|---|
| `read` | on | read-only |
| `pr_create`, `pr_comment` | on | create |
| `pr_edit`, `pr_reopen`, `pr_merge` | on | modify |
| `repo_create_private` | off | create (token needs Administration: write) |
| `repo_create_public` | off | create (anything pushed becomes world-readable) |
| `repo_protect` | off | modify |
| `pr_close` | off | reversible |

Other settings: `repos` / `read_only_repos` (globs, `@me` = token owner),
`protected_branches` (never a PR head), `merge_protected_bases` (never a merge
base, on top of the built-in ones), `repo_create.*`, and `pr.body_footer`
(marks agent PRs when it uses your account). See `gh-agent policy example`.

### Suggested next capabilities, from safest up

All of these need the API, so they fit gh-agent's scope:

**Read-only (low risk, high value):** CI logs for failed runs (Actions: read),
PR review threads, compare commits, releases, code search.

**Create-only:** create issues and issue comments; inline PR review comments
(it can't approve its own PRs anyway); replies to review threads.

**Reversible modifications:** `pr update-branch` (GitHub merges the base into
the PR branch; never touches main), re-run failed CI jobs, close/reopen and
edit issues.

**Higher trust, gated:**
- **Auto-merge** (`enablePullRequestAutoMerge`): with a separate agent account
  and `required_approvals = 1`, this only *queues* a merge that GitHub runs
  after *you* approve and CI passes. It's the safe way to let agents "merge"
  into protected bases.
- A tag ruleset on new repos, so tags get the same protection as branches.
- Draft releases, or dispatching specific allowlisted workflows.

**Keep out entirely:** deletes, visibility changes, collaborator, secret, and
webhook management, gists (an easy exfiltration path), transfers.

## Development

```sh
make check      # go vet, tests, and agent-records check when installed
./install.sh    # build and install (PREFIX=... to change where)
```

Code map: `internal/guard` (the allowlist; start here when reviewing),
`internal/policy`, `internal/bws` (fetches the token from Bitwarden Secrets
Manager), `internal/github` (REST client), `internal/gitx` (local,
read-only git lookups), `internal/secrets` (credential detection for PR text
and the audit log), `internal/cli` (commands).
