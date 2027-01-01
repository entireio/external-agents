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

If you enabled Devin with an earlier version of this agent, run `entire enable --agent
devin` again. It adds the `PostToolUse` hook, without which sessions that Devin's local
database does not have (see below) are saved without their tool calls. Commit your work
before you switch: a turn that an earlier version recorded and no commit has yet is left
out when its session goes on with this one, and the transcript says so.

Resume a captured session with `devin -r <session_id>` (IDs are word pairs like
`snowy-efraasia`).

## What is stored

- Prompts, replies, tool calls with their output, and Devin's thinking text.
  Entire redacts secrets it recognizes before it stores a checkpoint; that is
  best effort.
- An unredacted working copy, readable only by you, in `.git/entire-devin/`. It is
  removed when the session ends and Entire has its content. After a killed
  session, or one that you close after interrupting its last turn, that happens at the
  next session start, or a day later if Entire had not copied the last turn. If no
  Devin session starts in the repository again, it stays.
  Where hooks are the only source (see below), nothing could bring this copy back.
  So a turn stays until a commit's checkpoint has it and the session is over. If that
  takes more than a day, the turn is removed by the next hook that runs in this
  repository, and the transcript says that it is missing. After a commit in the middle
  of a turn it can take seven days, because the turn's end is added to that
  checkpoint. If no Devin hook runs here again, it stays.
- Removing Entire's Devin hooks deletes `.git/entire-devin/`, with the sessions of all
  worktrees of the repository. That is `entire disable --uninstall`, `entire agent
  remove devin`, or leaving Devin out when you choose agents again. If a session of the
  last day changed files that are not committed yet, or the folder has the only record
  of work that may not be in a checkpoint yet, the folder and the hooks stay, and an
  error names the session, also after it ended. Delete the folder to give the work up.
  A session that changed no files stops it too while it is open, or if its last turn
  was interrupted.
  Transcripts that an earlier version of this agent left in `.entire/tmp/devin/` are
  removed too, in the worktree you run it in, unless they may hold unsaved work of the
  last day.
  `entire disable --uninstall` removes the rest of Entire all the same, and then a
  commit alone saves nothing. So to keep the work, exit Devin, commit it, run `entire
  agent remove devin`, and only then `entire disable --uninstall`. If you ran that
  first, do this within a day: `entire enable --agent devin`, commit, and `entire
  session attach <session-id> -a devin`. The error names the session. After an `entire
  review` by Devin, or if Devin was killed in the middle of a turn, removal can be
  refused for up to a day even after the commit, or seven days if the killed turn made
  a commit itself. Delete the folder then.
- As with every agent, Entire's CLI keeps an unredacted copy of its own in
  `.entire/metadata/<session>/`. It can stay there after the commit.
- Only what Devin did in this repository. A session that began elsewhere, or before
  Entire was enabled, shows how many earlier messages were left out.
  When it is not certain that a message belongs to this repository, it is left out
  and counted too. That mostly concerns turns you interrupt, which may lack what
  came after a reminder or a second message.

If something could not be captured, the checkpoint's transcript says so in a line
starting with `[Entire]`, and `.git/entire-devin/last-problem.json` holds the reason
until that session is captured again.

## Known limitations

- `entire` must be on the `PATH` Devin runs with, or hooks do nothing. Check this
  first if a session started from a desktop app is not captured.
- Devin resumes from its own store, so a restored checkpoint brings back the
  transcript but not Devin's memory of the conversation.
- Without a local session store, which cloud sessions are not documented to have,
  the transcript is made from what hooks report: prompts, tool calls with their
  output, and the last reply of each turn. What Devin wrote in between, its thinking,
  the model and token counts are missing, and each turn says so. Use plugin hooks
  for cloud capture. If the first prompt is missing, a first shell command that
  commits needs the plugin's `PreToolUse` hook and a prompt ID for Entire to
  link the commit. That fallback has been tested with simulated cloud events.
- If Devin commits in the very first tool call of a session, that checkpoint does not name
  the model. Devin's hooks never do, and its store has the session only after the first
  prompt's hook. The messages in the transcript do name it.
- What a subagent was asked and what it reported are saved, but not its own steps, model
  or token counts. The transcript says so where one worked. Entire still sees its file
  changes through Git. Without a local session store it is the other way round: a
  subagent's tool calls are saved as if the agent had made them, because Devin's hooks
  do not say who made a call, and nothing shows that a subagent worked.
- From hooks, images and other long base64 data are left out, sometimes with a word
  directly next to them.
- In a session over about 9 MB, long tool output loses its middle, and if that is not
  enough the oldest messages lose their text. Each cut is marked. Entire 0.14.1 accepts
  at most 10 MB from an agent. With a version that states a higher limit, more is kept.
- One session working in two repositories at the same moment could save the other
  repository's messages in this one. Devin's changelog says that a session runs in one
  place at a time, so this should not happen. It has not been tried.
- A session that has several repositories open at once is saved in each of them that
  has Entire's hooks.
- A session that no hook recorded cannot be attached or imported yet.
- `entire session adopt <session-id> --from <path>` moves a session to another worktree
  of the same repository, with a version of Entire that looks up external agents there;
  no released version does yet. It refuses a session from another repository. Start a new
  Devin session in this one instead.
- Sessions that Devin runs outside a Git repository are not recorded, and
  `entire personal-repo` does not get them: Entire enables external agents per
  repository.
- Redaction can miss a secret that is split or encoded, so keep secrets out of prompts.
- Devin's experimental `DEVIN_SESSION_STORE=files` mode is not supported.
- Devin also runs Claude Code hooks from `.claude/` and `~/.claude/`. Sessions
  are still credited to Devin when this agent is enabled, but if Entire's Claude
  Code hooks are also installed, Entire 0.14.1 stores each prompt twice in the
  checkpoint's `prompt.txt`.
- Not tested on Windows. Which shell Devin runs hooks in there is not documented.

## Tests

`mise run test` runs unit tests against a scrubbed real session and simulated ones.
`scripts/verify-devin.sh` captures fresh hook payloads and session rows from a
logged-in `devin`; use it after a Devin upgrade. `scripts/gen-notices.sh` writes
`NOTICES`, the licenses of what is compiled in, which a release has to include.
