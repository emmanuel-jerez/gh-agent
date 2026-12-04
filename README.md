# gh-agent: a narrow GitHub CLI for AI agents

`gh-agent` is a GitHub CLI with a deliberately small set of actions. You give it to
coding agents instead of `gh`, then turn on more abilities one at a time as you
come to trust them.

gh-agent only does things that **need the GitHub API**. Anything git can do by
itself (clone, fetch, push, create or delete branches and tags) is left to
git. Those git operations are kept safe by the GitHub rulesets gh-agent adds to the
repositories it creates, which GitHub enforces no matter which tool pushes.

| gh-agent can | gh-agent can't (by design) |
|---|---|
| Create repos (off by default; needs Administration: write), with guardrail rulesets | Anything git does: clone, fetch, push, branches, tags |
| Open PRs; edit title/body/base, draft/ready; add labels, reviewers, assignees; comment | Merge PRs into the default branch, `main`, `master`, `production`, or `prod` |
| Merge PRs into non-protected branches such as `develop`, `staging`, or feature branches (off by default) | Delete anything: repos, comments, labels, branches |
| Read repos, PRs, diffs, reviews, CI checks, issues | Change visibility, settings, collaborators, secrets, webhooks |
| Close/reopen PRs (close is off by default) | Make arbitrary API calls (there is no `gh-agent api`) |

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
  - Contents: **read and write**, so git can push. With read only, clone,
    fetch, and pull still work and every push is refused.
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
because there is no code for it, and they refuse to merge into the default
branch, `main`, `master`, `production`, or `prod`. The token itself can do whatever its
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
gh-agent pr merge                                # if pr_merge is on: merge into non-protected branches
```

Exit codes: `0` ok, `1` error, `2` usage error, `3` **denied by policy**.
Denials always say what was refused and suggest an allowed alternative. Every
command takes `--json`.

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
- If `gh-agent policy` shows `pr_merge` on, you can merge pull requests into
  non-protected branches with `gh-agent pr merge`; merging into the default
  branch, `main`, `master`, `production`, `prod`, or a branch listed in the
  policy's `protected_merge_branches` is always refused and stays with a human.
- Never force-push, delete branches, or push to main; GitHub will refuse, and
  you shouldn't try to work around it.
- If `gh-agent` exits with code 3 ("denied"), don't look for a workaround. Say what
  you needed and ask the human.
- If a push is rejected because GitHub has newer commits: `git pull --no-rebase`,
  then push again. Don't rebase commits you've already pushed.
```

## Keeping agents off `main`

1. **gh-agent has no path to main.** `gh-agent pr merge` (and `internal/guard`
   below it) refuses to merge any PR whose base is the repository's default
   branch, `main`, `master`, `production`, or `prod`, regardless of policy
   (but see the base-branch race under "Limits to know"). It
   also has no Contents API (which can commit straight to a branch), no
   ref-update API, and no GraphQL beyond two exact-match documents for
   draft/ready. It refuses to open a PR *from* the default branch or a
   `protected_branches` pattern.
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
- **The merge check can race a base change.** GitHub's merge API can pin the
  head commit but not the base branch, so gh-agent reads the PR's base, checks
  it, and then merges. If the base is changed to `main` between those two
  requests (by `gh-agent pr edit --base`, the web UI, or anything else), the
  merge lands in `main`. Only a ruleset that requires an approval on `main`,
  with a separate agent account, closes that window.
- **Local work isn't covered.** `git reset --hard`, `git clean`, and
  `git branch -D` can destroy work on the machine. Claude Code deny rules
  (below) catch the obvious cases.

## Trust model: what actually stops what

| Layer | Stops | Doesn't stop |
|---|---|---|
| gh-agent's commands, policy, and guard | Accidental or over-eager API actions (merging into `main`/protected branches, deleting, settings) through gh-agent | An agent that uses some other credential |
| GitHub rulesets | Force-push, branch deletion, direct pushes to `main`, from any tool | Someone with admin on the repo editing the rulesets (your own account is admin) |
| Narrow token | Workflow pushes (the token lacks Workflows); anything outside its repositories and permissions | Merging or committing through the raw API when Contents and Pull requests are both writable |
| Separate agent account (Write role) | Merging into ruleset-protected branches without you, changing rulesets or settings | — enforced by GitHub |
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
| `pr_edit`, `pr_reopen` | on | modify |
| `repo_create_private` | off | create (token needs Administration: write) |
| `repo_create_public` | off | create (anything pushed becomes world-readable) |
| `repo_protect` | off | modify |
| `pr_merge` | off | modify (never into the default branch, `main`, `master`, `production`, or `prod`; a merge can't be undone) |
| `pr_close` | off | reversible |

Other settings: `repos` / `read_only_repos` (globs, `@me` = token owner),
`protected_branches` (never a PR head), `protected_merge_branches` (extra merge
targets to block on top of the always-blocked floor), `repo_create.*`, and
`pr.body_footer` (marks agent PRs when it uses your account). See `gh-agent
policy example`.

Settings a policy file leaves out take the built-in default, so a new default
reaches existing files on upgrade. The default `protected_branches` is now
`main`, `master`, `production`, and `prod`; earlier versions also blocked
`develop`, `development`, `trunk`, `release/*`, `releases/*`, `staging`, and
`gh-pages` as PR heads. Set `protected_branches` explicitly to keep that list.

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
  after *you* approve and CI passes. It's the safe way to let agents queue
  merges into protected branches like `main`.
- A tag ruleset on new repos, so tags get the same protection as branches.
- Draft releases, or dispatching specific allowlisted workflows.

**Keep out entirely:** deletes, visibility changes, collaborator, secret, and
webhook management, gists (an easy exfiltration path), transfers.

## Development

```sh
go test ./...   # unit tests + an end-to-end suite against a fake GitHub API,
                # with plain git pushing to real local repositories
./install.sh    # build and install (PREFIX=... to change where)
```

Code map: `internal/guard` (the allowlist; start here when reviewing),
`internal/policy`, `internal/bws` (fetches the token from Bitwarden Secrets
Manager), `internal/github` (REST client), `internal/gitx` (local,
read-only git lookups), `internal/secrets` (credential detection for PR text
and the audit log), `internal/cli` (commands).
