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

## What a pass does not prove

Nothing here is real Devin. Passing means that a session shaped like the notes
below reaches the checkpoint intact. Where the simulated data comes from:

| Simulated | Source |
|---|---|
| Session store tables and message fields | [`AGENT.md`](../../agents/entire-agent-devin/AGENT.md) and its captured test data, Devin CLI 3000.18.13 on macOS, 2026-12-26 |
| `SessionStart`, `UserPromptSubmit`, `Stop`, `SessionEnd` payloads | The same `AGENT.md` |
| `PreToolUse`, `PostToolUse`, `PostCompaction` payloads | Docs only: [lifecycle hooks](https://docs.devin.ai/cli/extensibility/hooks/lifecycle-hooks) |
| Claude Code hooks also run | The same `AGENT.md` |
| Cloud: no `SessionEnd` | Docs only: [hooks overview](https://docs.devin.ai/cli/extensibility/hooks/overview) |
| Cloud: no local store, `SessionStart` with `resume` on wake | Assumed. Not checked in a cloud session |
| Desktop uses the `cli-next` store | Reported in [#78](https://github.com/entireio/external-agents/pull/78), not checked here |

## Proving that the tests can fail

```bash
cd e2e
go run ./pipeline/prove                             # break entire-agent-devin
go run ./pipeline/prove -cli /path/to/entireio/cli  # also break the CLI
```

`prove` breaks one thing at a time in a throwaway copy and expects the named
test to fail on an assertion. Add a line to it with every new test of something
this repository controls. Behaviour that belongs to the CLI (push, amend,
rebase, squash, worktrees, `disable`) is tested here but not broken here.
