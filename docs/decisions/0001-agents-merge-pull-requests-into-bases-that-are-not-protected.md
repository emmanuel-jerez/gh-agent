# 0001. Agents merge pull requests into bases that are not protected

- **Status:** Active
- **Date:** 2026-12-03
- **Decided by:** the owner
- **Where:** PR #7; AGENTS.md "The guard and the allowlist" and "Commands and policy"; README "Merging pull requests"
- **Area:** `internal/policy/policy.go`, `internal/guard/guard.go`, `internal/cli/pr.go`

## Context

gh-agent had no merge command: a human merged every pull request. Agents working on stacked or integration branches had to stop and wait for a human even when the merge never touched a branch anything deploys from. The owner wants agents to merge anywhere except the branches that matter.

## Decision

- `gh-agent pr merge` merges a pull request unless its base is protected: the repository's default branch, `main`, `master`, `production`, or `prod` (exact names, any case), or a `merge_protected_bases` pattern. The built-in names live in `policy.AlwaysProtectedBases`; the policy can add bases but never remove those.
- `pr_merge` is on by default. Policy files are read on top of the defaults, so existing files, root-managed ones included, gain it on upgrade. The owner chose this knowing it.
- `protected_branches` stays the PR-head list and does not limit merging.
- No CI, approval, or mergeability checks in gh-agent: whether to merge is the agent's call, and GitHub enforces the base's rulesets and refuses conflicts itself (405, with a clear message, verified on github.com).
- Method: the agent may pass `--method`; otherwise the first of `policy.MergeMethods` (rebase, squash, merge) the repository allows. gh-agent falls back down that list only on the repository's settings, never after GitHub refuses a merge, so the agent never gets a different history than it asked for without knowing.
- Only the synchronous `PUT /pulls/{n}/merge` endpoint is allowlisted. The body may hold only `merge_method` and `sha`, and `sha` is required, so GitHub refuses (409) a merge whose head moved after gh-agent read it.
- The guard reads the pull request's base fresh from GitHub before every merge and refuses protected bases, independently of the command's own check.

## Rejected alternatives

- **`pr_merge` off by default:** the owner wants agents to merge without a policy edit on each machine; the floor of protected bases is what keeps merges off the important branches.
- **Pre-merge checks for `mergeable` and `rebaseable`, with retries while GitHub computes them:** tried against github.com, GitHub merged a pull request whose `mergeable` was still `null`, and refused conflicts ("Pull Request has merge conflicts") and impossible rebases ("This branch can't be rebased") with clear 405 messages. The checks would add a retry loop and test-only timing for no gain.
- **The guard also comparing `sha` with the current head:** GitHub already enforces it (409). In the guard, a routine push between gh-agent's two reads would become exit 3, which tells agents to stop and ask a human.
- **`merge-async`:** it accepts `bypass_rules`, which lets anyone allowed to bypass rulesets (the owner, as admin) skip them.
- **Variants such as `prod/*` or `production-*` in the built-in list:** the owner wants exact names only; a machine can add patterns to `merge_protected_bases`.
- **Commit titles and messages on merges:** they would need the credential scan PR text gets; nothing needs them yet.

## Revisit when

A merge lands on a protected branch through gh-agent, or the agent gets its own GitHub account (then a ruleset requiring an approval on the default branch can back the check, and auto-merge becomes the way to merge there).
