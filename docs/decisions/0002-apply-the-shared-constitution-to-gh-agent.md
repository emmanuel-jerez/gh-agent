# 0002. Apply the shared constitution to gh-agent

- **Status:** Active
- **Date:** 2026-12-14
- **Decided by:** the owner
- **Where:** Request for agent infrastructure with the constitution, [Constitution](../../AGENTS.md#constitution)
- **Area:** `AGENTS.md`, `CLAUDE.md`, `.agents/records.json`, `Makefile`

## Context

The project already had one guidance file for both clients and a records check. The rules lacked principle tags and the check used retired configuration keys.

## Decision

Use the shared constitution in `~/.agents/AGENTS.md`. Describe what an agent using this CLI should verify locally. Keep Claude's import of the project guidance and use the existing records check for principle tags, bug rule links and references in Go files.

## Rejected alternatives

- **Copy the constitution here.** A second copy could drift as the shared rules change.
- **Require a new hook.** The project check already runs the records tool wherever it is installed.

## Revisit when

Agents stop receiving the shared constitution or the records tool changes its checks.
