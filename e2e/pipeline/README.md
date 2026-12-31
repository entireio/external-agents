# Pipeline tests

These tests run a **simulated** Devin session through the **real** Entire CLI,
commit, and read the checkpoint back from git. They look for known sentences in
`full.jsonl`, `transcript.jsonl` and `prompt.txt`, because a transcript can have
the right number of lines and still be empty
([issue 67](https://github.com/entireio/external-agents/issues/67)).

They need no Devin login, no Entire login, no network and no model.

```bash
mise run test:e2e:pipeline                                  # entire from PATH
E2E_ENTIRE_BIN=/path/to/entire mise run test:e2e:pipeline   # a given build
```

The plugin's hooks come from `testdata/plugin-hooks.json`, a copy of
`devin/hooks/hooks.json` in entireio/skills (a5ca29f). Set
`E2E_DEVIN_PLUGIN_HOOKS` to test another version, and update the copy when that
file changes. No test here is skipped: a missing CLI or hooks file is a failure.

## What a pass does not prove

Nothing here is real Devin. Passing means that a session shaped like the notes
below reaches the checkpoint intact. On 2026-12-29 the simulated hooks and store
were compared with recordings of real sessions (B1, B2-B7 and R2-compact-subagent,
which the Entire team keeps internally). Where the simulated data comes from:

| Simulated | Source |
|---|---|
| Session store tables and message fields | [`AGENT.md`](../../agents/entire-agent-devin/AGENT.md) and its captured test data, Devin CLI 3000.18.13 on macOS, 2026-12-26 |
| `SessionStart`, `UserPromptSubmit`, `Stop`, `SessionEnd` payloads | The same `AGENT.md` |
| `PostToolUse` payload, with `tool_use_id`; a shell command's output with its exit code; a failed command as a tool call that succeeded | Real sessions, Devin CLI 3000.18.13 on Linux, 2026-12-29 |
| `PreToolUse`, `PostCompaction` payloads | Docs only: [lifecycle hooks](https://docs.devin.ai/cli/extensibility/hooks/lifecycle-hooks) |
| Compaction: a model writes the summary in a chain of its own, then a new main chain has it in a system message. Both rows have `summarized_from` | Two real compactions, same version. A store without that link is made up |
| A subagent's steps are in a chain of their own, with its ID in `subagent_heads`, and its tool calls fire the session's hooks | Two real subagents, same version |
| The stored prompt equals the prompt hooks receive | Not known, so both cases are tested |
| Claude Code hooks also run | The same `AGENT.md` |
| Cloud: no `SessionEnd` | Docs only: [hooks overview](https://docs.devin.ai/cli/extensibility/hooks/overview) |
| Cloud: `SessionStart` with `resume` on every wake | Docs only: [lifecycle hooks](https://docs.devin.ai/cli/extensibility/hooks/lifecycle-hooks) |
| Cloud: no local store, and hooks without `tool_use_id` | Assumed. Not checked in a cloud session |
| Desktop uses the `cli-next` store | Reported in [#78](https://github.com/entireio/external-agents/pull/78), not checked here |

## Entire CLI versions

0.11.6 is the oldest CLI that stores Devin sessions. With 0.11.5, every
`transcript.jsonl` holds empty entries and the checkpoint still looks complete.
[cli#2804](https://github.com/entireio/cli/pull/2804) fixed that. On 2026-12-27 the
tests gave the same results on 0.11.6, 0.12.0, 0.12.2, 0.13.1, 0.13.4, 0.13.7,
0.14.0 and 0.14.1.

The `Attach` and `Import` tests need a CLI that calls `fetch-transcript` and
`import-sessions`, which 0.14.1 does not. `ImportFromTheCloud` uses a stand-in for
Devin's API, written from its documentation. It never reaches the real one.
`ClaudeHooksAlsoInstalled` and `AdoptedSessionIsInTheNextCommit` need fixes that are
not in 0.14.1 either.

## Proving that the tests can fail

```bash
cd e2e
go run ./pipeline/prove                             # break entire-agent-devin
go run ./pipeline/prove -cli /path/to/entireio/cli  # also break the CLI
go run ./pipeline/prove -old-cli /path/to/entire    # also what only CLI 0.14.1 needs
```

`prove` breaks one thing at a time in a throwaway copy and expects the named
test to fail on an assertion. Add a line to it with every new test of something
this repository controls. Behaviour that belongs to the CLI (push, amend,
rebase, squash, worktrees, `disable`) is tested here but not broken here.

## Faults

`faults_test.go` breaks one thing at one moment, such as Devin's store or a hook, and
then goes on with what people do next: commit, exit, press Esc, resume or uninstall. By
default it kills hooks only around the call that reads the event. `E2E_FAULTS=all` kills
them around each of their first six calls to the agent, which takes about 15 minutes on 4 cores.

`TestPipeline_SlowSignInKeepsThePrompt` needs `setup.sh` from entireio/skills:
`E2E_DEVIN_SETUP=<skills>/devin/setup/setup.sh`.
