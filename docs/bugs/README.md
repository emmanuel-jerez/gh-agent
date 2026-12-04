# Bug records

One file per bug whose cause was not obvious from its symptom: what went wrong, the mechanism, how it was fixed, and the rule it produced. The rules themselves live in the agent guidance; these records keep the incident, so an agent can recognise the same trap elsewhere and does not "simplify" a fix back into the bug.

Before changing code a record's Area names, read the record, unless its Guard line names a check that fails when its cause comes back; read a guarded record before changing or disabling that check, or when it fails. `agent-records <files>` lists them.

## Format

Create a record with `agent-records new bug <title>`, which numbers it and fills in this template:

```markdown
# NNNN. What went wrong, in a few words

- **Found:** YYYY-MM-DD, in PR #n (review, audit, deployment, or the owner)
- **Fixed in:** PR #n
- **Area:** the files or folders involved, each in backticks
- **Rule:** the guidance section that now prevents it
- **Class:** optional; the class it belongs to, as a link to its heading in the classes file
- **Guard:** optional; the checks that fail when the cause comes back, each in backticks and citing this record's ID

## Symptom

What a user or developer saw.

## Cause

The mechanism, precisely enough that someone could recognise it elsewhere.

## Fix

What changed, and why that fix won over the obvious alternative.

## How to avoid it

The general rule, in a sentence or two. `agent-records` prints it as the record's lesson.
```

Then run `agent-records index`.

## Index

Generated from the records by `agent-records index`; do not edit it by hand.

No records yet.
