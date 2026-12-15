# 0003. Show GitHub stacks and issue summaries from existing reads

- **Status:** Active
- **Date:** 2026-12-14
- **Decided by:** the owner
- **Where:** GitHub API recommendations, [Commands and policy](../../AGENTS.md#commands-and-policy)
- **Area:** `internal/github/client.go`, `internal/cli/pr.go`, `internal/cli/prhelpers.go`, `internal/cli/look.go`

## Context

An agent could see the immediate base of a pull request but miss the branch its stack ultimately targets. Issue reads dropped dependency counts and sub-issue progress. GitHub supplies these fields on the reads gh-agent already makes.

## Decision

Show the optional summaries in text and JSON. Treat stack membership as information from GitHub. An ordinary branch based on another feature branch can still merge under [D0001](0001-agents-merge-pull-requests-into-bases-that-are-not-protected.md). On a 405 refusal for a native stack, keep GitHub's reason and direct the agent to a human.

Move the REST client to `2026-03-10` as a separate migration. The removed response fields were unused. The existing error path preserves a 451 repository creation refusal.

## Rejected alternatives

- **Fetch individual blocking issues.** A summary needs no new requests or read permissions.
- **Switch to asynchronous merges.** GitHub can include every open PR below the selected one and accepts a ruleset bypass. That exceeds the single PR merge checked by the guard.

## Revisit when

Agents need the individual dependencies or GitHub offers a stack merge that preserves the single PR and ruleset guarantees.
