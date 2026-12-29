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
below reaches the checkpoint intact. Where the simulated data comes from:

| Simulated | Source |
|---|---|
| Session store tables and message fields | [`AGENT.md`](../../agents/entire-agent-devin/AGENT.md) and its captured test data, Devin CLI 3000.18.13 on macOS, 2026-12-26 |
| `SessionStart`, `UserPromptSubmit`, `Stop`, `SessionEnd` payloads | The same `AGENT.md` |
| `PreToolUse`, `PostToolUse`, `PostCompaction` payloads | Docs only: [lifecycle hooks](https://docs.devin.ai/cli/extensibility/hooks/lifecycle-hooks) |
| Compaction starts a new chain whose summary row has `summarized_from` | The field is in Devin CLI 3000.18.13's own SQL for copying a session. That it sits on the summary is inferred. No compacted session has been recorded, so both cases are tested |
| The stored prompt equals the prompt hooks receive | Not known, so both cases are tested |
| Claude Code hooks also run | The same `AGENT.md` |
| Cloud: no `SessionEnd` | Docs only: [hooks overview](https://docs.devin.ai/cli/extensibility/hooks/overview) |
| Cloud: `SessionStart` with `resume` on every wake | Docs only: [lifecycle hooks](https://docs.devin.ai/cli/extensibility/hooks/lifecycle-hooks) |
| Cloud: no local store | Assumed. Not checked in a cloud session |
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
