# entire-agent-amp

External agent binary that teaches the Entire CLI how to work with Amp.

## Capabilities

| Capability          | Status                                                            |
| ------------------- | ----------------------------------------------------------------- |
| hooks               | Yes, project plugin in `.amp/plugins/entire.ts`                   |
| transcript_analyzer | Yes, parses prepared `amp threads export` JSON                  |
| transcript_preparer | Yes, exports `amp threads export <thread-id>` JSON to session ref |
| compact_transcript  | Yes, emits Entire compact transcript JSONL for checkpoints v2     |
| token_calculator    | Yes, sums token usage from exported Amp thread JSON               |

## Installation

```bash
cd agents/entire-agent-amp
go build -o entire-agent-amp ./cmd/entire-agent-amp
cp entire-agent-amp /usr/local/bin/
```

Or use mise:

```bash
cd agents/entire-agent-amp
mise run build
```

## Prerequisites

- Amp CLI installed as `amp` on `PATH`.
- Amp must be launched with `PLUGINS=all` for project plugins to load except for users using the [Neo](https://ampcode.com/news/neo) version of Amp, which supports project plugins without the env var.

## How It Works

`install-hooks` creates `.amp/plugins/entire.ts`. The plugin forwards Amp lifecycle events to `entire hooks amp <event>`:

| Amp Event                                                         | Protocol Event        |
| ----------------------------------------------------------------- | --------------------- |
| synthetic `session.start` before first `agent.start` for a thread | SessionStart (type 1) |
| `agent.start`                                                     | TurnStart (type 2)    |
| `agent.end`                                                       | TurnEnd (type 3)      |

The plugin runs each hook through the thread's `shell_command` tool instead of spawning `entire` from the plugin runtime. Entire records the hook's first non-shell ancestor as the session owner, and it links a commit to a session only when that owner is in the commit's process ancestry. The agent's `git commit` runs in the shell tool, which is not a descendant of the plugin runtime, so hooks spawned from the plugin made every agent commit look foreign and left it without an `Entire-Checkpoint` trailer. Through the shell tool, the owner is the Amp process that also runs the agent's commands. Amp's normal tool permissions apply to these calls. The plugin spawns `entire` directly as before only when the shell could not run it: the call is rejected, or it exits 126 or 127. It also spawns directly on Windows. When `entire hooks` itself exits non-zero, or Amp stops the call at its 30-second timeout, the plugin logs the failure and does not run the hook again, because the hook may already have done part of its work.

Amp threads are server-side, so hook payloads are cached as JSONL only long enough to identify the thread. When Entire calls `prepare-transcript`, the binary replaces that cache with the JSON output from `amp threads export <thread-id>`. That exported JSON is the authoritative payload for session reads, transcript analysis, compaction, and token calculation.

## Development

```bash
go build -o entire-agent-amp ./cmd/entire-agent-amp
go test ./...
external-agents-tests verify ./entire-agent-amp

cd ../../
E2E_AGENT=amp mise run test:e2e
```
