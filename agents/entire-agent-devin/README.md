# entire-agent-devin

Entire external agent for the [Devin CLI](https://docs.devin.ai/cli). Captures
checkpoints, transcripts, prompts, modified files and token usage from Devin
sessions, including commits made while a session is still open.

It installs hooks in `.devin/hooks.v1.json` and builds the transcript from
Devin's local session store, because Devin writes its own transcript only when a
session exits. See [AGENT.md](AGENT.md) for how that works.

## Setup

With Entire's Devin plugin, `/entire:setup` installs this agent. To build it yourself:

```bash
cd agents/entire-agent-devin
mise run build
cp entire-agent-devin /usr/local/bin/
```

Enable external agent discovery and Devin in your repo:

```bash
cd /path/to/your/repo
# .entire/settings.json needs: {"external_agents": true}
entire enable --agent devin
```

Resume a captured session with `devin -r <session_id>` (IDs are word pairs like
`snowy-efraasia`).

## Known limitations

- `entire` must be on the `PATH` Devin runs with, or hooks do nothing. Check this
  first if a session started from a desktop app is not captured.
- Devin resumes from its own store, so a restored checkpoint brings back the
  transcript but not Devin's memory of the conversation.
- Cloud sessions need Entire's Devin plugin and a version of Entire after 0.14.1. They have
  no local session store, so only prompts, tool calls with their output, and each turn's
  last reply are saved. Thinking, the model and token counts are missing.
- A session started on Devin's website may not report its first prompt. The checkpoint
  says so.
- Devin's experimental `DEVIN_SESSION_STORE=files` mode is not supported.
- Devin also runs Claude Code hooks from `.claude/` and `~/.claude/`. Sessions
  are still credited to Devin when this agent is enabled, but if Entire's Claude
  Code hooks are also installed, Entire up to 0.14.1 stores each prompt twice in the
  checkpoint's `prompt.txt`.

## Tests

`mise run test` runs unit tests against a scrubbed real session.
`scripts/verify-devin.sh` captures fresh hook payloads and session rows from a
logged-in `devin`; use it after a Devin upgrade.

## Release

Push a tag such as `v0.1.0` on `main`. The Release workflow builds the archives for
Linux and macOS and prepares a draft. Publish the draft to make them available: Entire's
Devin plugin installs the latest published release.
