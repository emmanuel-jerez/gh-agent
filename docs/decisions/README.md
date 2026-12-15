# Decision records

One file per decision: what was decided, why, and which alternatives were rejected. The rules themselves live in the agent guidance; these records hold the history behind them, so an agent does not re-propose a rejected option or undo a choice without knowing why it was made.

Read a record before proposing an alternative to anything the guidance states as decided. Do not propose an alternative a record lists as rejected unless its "Revisit when" condition has come true or the owner asks.

Never rewrite an accepted record to say something new: set its Status to "Superseded by" with a link to the new record, and write the new one. Small corrections (a typo, a broken link, a PR number) can be edited in place.

## Format

Create a record with `agent-records new decision <title>`, which numbers it and fills in this template:

```markdown
# NNNN. Title in the imperative

- **Status:** Active | Proposed (not yet confirmed by the owner) | Superseded by [NNNN](NNNN-slug.md)
- **Date:** YYYY-MM-DD
- **Decided by:** the owner | agreed in review | the implementer, accepted by the owner | the implementer, not yet confirmed by the owner
- **Where:** PR #n; the guidance section that holds the rule
- **Area:** the files the decision governs, each in backticks, when it governs particular files

## Context

The problem or constraint that forced a choice.

## Decision

What was chosen, stated as a rule.

## Rejected alternatives

- **Alternative:** why it lost.

## Revisit when

The condition that would reopen the decision, or "No planned revisit."
```

Then run `agent-records index`.

## Index

Generated from the records by `agent-records index`; do not edit it by hand.

| # | Decision | Status |
|---|---|---|
| [0001](0001-agents-merge-pull-requests-into-bases-that-are-not-protected.md) | Agents merge pull requests into bases that are not protected | Active |
| [0002](0002-apply-the-shared-constitution-to-gh-agent.md) | Apply the shared constitution to gh-agent | Active |
| [0003](0003-show-github-stacks-and-issue-summaries-from-existing-reads.md) | Show GitHub stacks and issue summaries from existing reads | Active |
