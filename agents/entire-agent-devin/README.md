# entire-agent-devin

Entire external agent for the [Devin CLI](https://docs.devin.ai/cli). Captures
checkpoints, transcripts, prompts, modified files and token usage from Devin
sessions, including commits made while a session is still open.

It installs hooks in `.devin/hooks.v1.json` and builds the transcript from
Devin's local session store, because Devin writes its own transcript only when a
session exits. See [AGENT.md](AGENT.md) for how that works.

## Setup

Needs Entire 0.11.6 or later: older versions store an empty transcript.

```bash
cd agents/entire-agent-devin
mise run build
cp entire-agent-devin /usr/local/bin/
```

Enable Devin in your repo:

```bash
cd /path/to/your/repo
entire enable --agent devin
```

This also sets `external_agents` in `.entire/settings.local.json`, which git does
not track. Entire ignores the setting in the committed `.entire/settings.json`, so
each clone needs `entire enable` once.

If you enabled Devin with an earlier version of this agent, commit your work and run
`entire enable --agent devin` again. It adds a hook for tool calls.

Resume a captured session with `devin -r <session_id>` (IDs are word pairs like
`snowy-efraasia`).

## What is stored

- Prompts, replies, tool calls with their output, and Devin's thinking text, but only
  from work in this repository. Messages that may belong elsewhere are left out and
  counted. If something could not be captured, a line starting with `[Entire]` says so,
  and `.git/entire-devin/last-problem.json` has the reason.
- Entire redacts secrets it recognizes before it stores a checkpoint. It can miss some,
  so keep secrets out of prompts.
- Until a checkpoint has the session, an unredacted copy that only you can read is in
  `.git/entire-devin/`. It is normally removed when the session ends. What was never
  committed is removed by a later Devin session, after a day, or seven if a checkpoint
  is unfinished. Entire's CLI also keeps its own copy in `.entire/metadata/<session>/`.

**Removing Entire's hooks** deletes `.git/entire-devin/`. It is refused, naming the
session, while work may not be in a checkpoint yet. To keep that work, exit Devin, commit,
run `entire agent remove devin`, and only then `entire disable --uninstall`. If you
uninstalled first, then within a day run `entire enable --agent devin`, commit, and run
`entire session attach <session-id> -a devin`. To give the work up, delete the folder.

## Known limitations

- `entire` must be on the `PATH` Devin runs with, or hooks do nothing.
- A restored checkpoint brings back the transcript, not Devin's memory of the
  conversation.
- In Devin's cloud there is no local session store, so the transcript is made from hooks:
  prompts, tool calls with their output, and each turn's last reply. Thinking, the model
  and token counts are missing. Devin may not report the first prompt of a session started
  on its website. To link a commit made by the very first shell command when that
  prompt is missing, the plugin must send `PreToolUse` for `exec` with a prompt ID.
  This fallback has been tested with simulated cloud events. Cloud capture needs
  a version of Entire after 0.14.1.
- A subagent's task and report are saved, but not its steps or tokens. Without a local
  store, its tool calls look like the agent's own.
- Over about 9 MB, the longest outputs and then the oldest messages are shortened, and
  marked. Images are left out of transcripts made from hooks.
- A session that no hook recorded cannot be attached or imported yet, and one outside a
  Git repository is not recorded.
- If Entire's Claude Code hooks are also installed, Devin runs them too, and Entire 0.14.1
  stores each prompt twice in `prompt.txt`.
- `DEVIN_SESSION_STORE=files` is not supported, and Windows is not tested.

## Tests

`mise run test` runs the unit tests. `scripts/verify-devin.sh` captures fresh hook
payloads and session rows from a logged-in `devin`; use it after a Devin upgrade.
