# Agent guidance for gh-agent

The README describes gh-agent for people. These rules are for agents changing its code.

## Constitution

- **Watch the CLI as an agent:** apply the Constitution in `~/.agents/AGENTS.md` to gh-agent. Run the changed command through a success and a relevant failure. Check the output, exit code and any state the command could change. Use the fake GitHub for writes outside the approved task and say which results came from it (D0002). (Principle: watch)
- **Principle tags:** end each project rule with the shared principle it applies. The records check validates the tags and references to guidance (D0002). (Principle: one-truth)

## Records

- **Run `agent-records` before the first edit:** run `agent-records <files or folders>` for what the change touches and read the decisions it lists; write decision and bug records as the `records` skill's "When to write a record" says, in `docs/decisions/` and `docs/bugs/`. (Principle: know)
- **Run the project check before saying a change is done:** `make check` runs `go vet`, the tests, and `agent-records check`; run it through `suite-slot` where installed, and quote its result. (Principle: watch)

## The guard and the allowlist

- **Allow only the endpoint variant that cannot bypass rulesets:** when adding a GitHub write endpoint, allowlist the variant without bypass options and add the variants that have them to `TestDangerousEndpointsAreNotOnTheAllowlist`, as with `PUT /pulls/{n}/merge` versus `merge-async` and its `bypass_rules` (D0001). (Principle: cause)
- **The guard checks only what protects:** a guard check refuses what would do harm, such as a merge into a protected base; leave a precondition GitHub already enforces, such as a merge's head SHA (409), to GitHub, since a routine race would otherwise surface as exit 3, which tells agents to stop and ask a human (D0001). (Principle: less)
- **Read state the guard decides on fresh from GitHub:** a guard `Lookup` method that returns state an agent can change, such as a pull request's base, sends a new request every call and never caches (D0001). (Principle: know)
- **Pass GitHub's refusal through with a hint:** when GitHub refuses a write with a clear message, show that message for every status the command maps (409 as well as 405), and add what to do next, instead of predicting the refusal with extra reads (D0001). (Principle: true)
- **A hint never suggests what just failed:** build a hint that names an alternative from the attempt that failed, such as suggesting `--method squash` only after a rebase was refused, so the agent is not sent back to the same refusal. (Principle: cause)
- **A guard denial names the allowed way:** give every new `Deny` in the guard a hint naming the command that does the job within the rules, or, where none exists (a protected merge base, a failed lookup), what to do instead, as the README promises, since an agent that reached the guard directly needs to know what to use instead. (Principle: cause)

## Commands and policy

- **Stack and issue summaries:** use the optional fields on existing reads so summaries need no extra requests (D0003). (Principle: less)
- **Stack target:** show the final stack target separately from the PR's own base because they can differ (D0003). (Principle: true)
- **Native stack merges:** leave them to a human because GitHub can merge several PRs together (D0003). (Principle: cause)
- **A command checks every capability it needs up front:** a command whose requests need several capabilities, such as `pr merge` reading the pull request (`read`) before merging (`pr_merge`), calls `require` for each before sending anything, so a missing one is refused with its name and nothing half-done. (Principle: cause)
- **Keep the protected merge bases in `policy.AlwaysProtectedBases`:** help text, `gh-agent policy` and never-allowed text build the list from it; `example.toml` and the README name it in prose and change with it (D0001). (Principle: one-truth)
- **Write a new policy key into `example.toml`:** `Parse` reads a file on top of `Default()`, so `TestExampleMatchesDefaults` passes even when the example leaves a key out; add the key to the `strings.Contains` checks in `TestGlob`. (Principle: watch)

## Tests

- **A refusal test checks nothing changed:** a test that a write is refused checks that no request reached the fake GitHub and the state it guards (a branch ref, a pull request) is unchanged, not only the exit code. (Principle: watch)
- **A refusal test asserts its message:** check the denial's text names the rule that refused, since several rules exit 3. (Principle: true)
- **Give each test case its own fixtures:** write cases that share a setup as `t.Run` subtests that declare their fake GitHub, pull request and saved refs inside the subtest, so a case cannot check another case's state; a check against stale state can pass by accident or fail only when two setups straddle a second. (Principle: cause)
- **Write documented values in tests as literals:** write `"main"`, `"prod"` and other documented values in tests, never the constant under test. (Principle: know)
