# Devin — External Agent Research

Integration notes for the Devin CLI (Cognition). Everything here was observed
on **Devin CLI 3000.18.13, macOS, 2026-12-26** unless marked *(unverified)*.
Re-capture with `scripts/verify-devin.sh`.

## Verdict: COMPATIBLE

Devin's hooks map directly onto Entire's lifecycle. Its own transcript file does
not help: Devin writes it when a session exits, not per turn. This agent
instead builds a transcript from Devin's live SQLite session store.

## Hooks

Installed in `.devin/hooks.v1.json`: Claude Code's hook format, except the hooks
object is the whole file (no `"hooks"` wrapper). Commands name plain `entire`, so
the file can be committed; `entire` must be on the `PATH` Devin runs with.

| Devin hook | `entire hooks devin <verb>` | Event |
|---|---|---|
| `SessionStart` | `session-start` | SessionStart (1) |
| `UserPromptSubmit` | `user-prompt-submit` | TurnStart (2), with prompt, and model if known |
| `PostToolUse` | `post-tool-use` | ModelUpdate (8), once per turn. Noted for sessions without a store |
| `Stop` | `stop` | TurnEnd (3), with model |
| `SessionEnd` | `session-end` | SessionEnd (5) |

```json
{"hook_event_name":"SessionStart","source":"startup","session_id":"snapdragon-layer"}
{"hook_event_name":"UserPromptSubmit","prompt":"...","source":"user","session_id":"...","prompt_id":"<uuid>"}
{"hook_event_name":"PostToolUse","tool_name":"exec","tool_input":{"command":"..."},"tool_use_id":"call-<uuid>","tool_response":{"success":true,"output":"...","error":null},"session_id":"...","prompt_id":"<uuid>"}
{"hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"...","session_id":"...","prompt_id":"<uuid>"}
{"hook_event_name":"SessionEnd","reason":"other","session_id":"...","prompt_id":"<uuid>"}
```

- There is no `transcript_path`, `cwd` or model in any payload. The transcript
  path is derived from `session_id`; the model is read from the store. Devin commits
  while a turn runs, before `Stop`, so the first tool call of a turn reports it too.
- `tool_use_id` is the ID in the store's `tool_calls` *(seen live, not documented)*.
- `session_id` is a word pair and survives `devin -r <id>`.
- Hook processes get both `DEVIN_PROJECT_DIR` and `CLAUDE_PROJECT_DIR`.
- `SessionEnd` and `SessionTitle` do not fire in cloud sessions (per docs).
- In a cloud session (seen live 2026-12-30) hooks run in `~/repos`, above the
  repositories, and `prompt` is wrapped in a `<received_chat_message …>` tag with the
  sender's name, GitHub username and email address. Only the text in it is kept
  (`chat_message.go`).
- An interrupted turn fires no `Stop`. If the session is then closed, `SessionEnd` is
  reported as the end of the turn (TurnEnd): Entire looks for changed files only then,
  and links a later commit by them. The session stays idle in Entire.

## Session store

`~/.local/share/devin/cli/sessions.db` (`$XDG_DATA_HOME` honoured;
`%APPDATA%\devin\cli` on Windows). Devin Desktop uses `cli-next/` with the same
schema *(reported in #78)*, and the air-gapped build `cli-federal/` *(unverified)*.
`$DEVIN_SESSIONS_DIR/cli/sessions.db` is used when that variable is set (observed on
Linux). SQLite in WAL mode; the agent opens it read-only. If two stores hold the same
session ID, the one with the newest message is used.

`message_nodes` is a forest. `sessions.main_chain_id` points at the newest
message, and `parent_node_id` leads back to the root. Things that will bite:

- **Node IDs are not stable.** Devin re-inserts the whole conversation under new
  IDs on resume and when system messages change. Only `chat_message.message_id`
  survives.
- Rows off the main chain are copies or abandoned branches, except after compaction
  (recorded). Devin has a model write a summary in a chain of its own, whose prompt
  repeats the whole conversation, Devin's own prompt included. It then starts a new
  main chain with the summary in a system message. The row `metadata` of both has
  `summarized_from`, the node the summary was made from. The agent follows it, leaves
  the model's chain out, and saves a marker instead of the summary, which may tell of
  another repository.
- `created_at` is in **seconds**; `metadata.created_at` in the message has the
  precise time.
- System messages hold Devin's prompt plus the user's rules and skills.

| Need | `chat_message` field |
|---|---|
| Typed prompt | `role: "user"` with `metadata.is_user_input: true` |
| Tool call | `tool_calls[].{id,name,arguments}` (arguments is an object) |
| Tool result | `role: "tool"`, `tool_call_id`, `content` |
| Tool success | `metadata.extensions["chisel/tool_result_meta"].success` |
| Files changed | `metadata.extensions["chisel/file_operations"][].file_path`, on the result |
| Tokens | `metadata.metrics.{input,output,cache_read,cache_creation}_tokens`; `input_tokens` excludes cache reads |
| Model | `metadata.generation_model` |
| Reasoning | `thinking.thinking` |

By the time `Stop` fires, the store already holds the turn's final reply.

## Entire's transcript

`<git common dir>/entire-devin/<session_id>.jsonl`, one user, assistant or tool
message per line, brought up to date by every hook and by `prepare-transcript`.
The usual guidance is to keep an agent's native transcript. Devin has none while a
session runs, so this one is built from its database.

It is unredacted, so it is kept in the git directory, where nothing a repository
commits (a link, a `.gitignore`, a planted transcript) can reach it. Outside a git
repository it falls back to `.entire/tmp/entire-devin`. Next to it:

| File | Purpose |
|---|---|
| `<id>.lines` | The lines of a removed transcript without their content, so that a resumed session keeps its line offsets |
| `<id>.turn` | The latest turn: when it started, a hash of its prompt, and whether it is still open |
| `<id>.<hash>.claim` | A prompt that was already reported, for when two copies of a hook run at once |
| `<id>.events` | Hook events of a session that Devin's store does not have. Unredacted, removed once they are in the transcript |
| `<id>.lock` | Held while a hook changes these files: tools run side by side, and hooks can be installed twice |
| `last-problem.json` | Why the last capture failed |

**Which messages are saved.** A Devin session can move between repositories, and the
store does not record where a message was written. So a message is saved only if this
repository's hooks show that it was written here (the rules are in `sync.go`). Any
other keeps a line with no content, and a notice gives their number.

What counts as showing it:

- `Stop` came with the `prompt_id` the turn started with here. All of the turn is
  saved, including messages typed to steer it. Devin does not run one session in two
  places at once: a second window could not open it before 3000.13.4 and joins the
  first since ([changelog](https://docs.devin.ai/cli/changelog/stable)). *(Not tried.)*
- For a turn without a `Stop` (a commit during it, or an interrupted one), the
  prompt's message has the hook's text and was stored within a minute of it. It is
  saved with what follows, up to the next message in the user's name. That includes
  messages the user did not type, such as reminders. The rest follows when the turn
  ends, and stays out if it never does.
- If the start of a turn was missed, only what follows the last message in the
  user's name is saved.

Two cases cannot be told apart: the same prompt sent in another repository within a
minute while the first was never stored, and work that goes on in another repository
with no new message in the user's name.

**Sessions without a store** (`hook_capture.go`). Hook events are noted in
`<id>.events` until the store turns out to have the session. If it never does, the
transcript is made from them. Two equal events with the
same `tool_use_id` are one tool call. Without that ID, two equal events within two
seconds count as one. Once the transcript contains the events, the agent removes
their notes and claims. The transcript and its index keep a hash of the prompt ID
in `devin.hook_turn` so that late events expire with their original turn.

If the cloud skips `UserPromptSubmit`, the first `PostToolUse` starts the turn.
A commit made by that call can precede the hook and miss its checkpoint. A late
prompt fills in the text without starting a second turn. A lone `Stop` records
the reply and never starts a turn.

**Removal.** At `SessionEnd`, and at `SessionStart` for other sessions, a transcript is
removed once Entire's own copy or a checkpoint has all of it (`cleanup.go`), or after
a day. Resuming fills the lines again from Devin's store.

A session made from hook events cannot be filled again, and Entire's own copy is
replaced at the end of every turn. So its transcript is removed only when it has all
of the events, no turn is open, and Entire's session state says that checkpoints have
every line (`checkpoint_transcript_start`, with no `turn_checkpoint_ids` left to
finish). A turn that ended more than a day ago is cleared at the next hook of any
session, also while its own session goes on. A session with checkpoints that Entire
has yet to finish is left alone for seven days, because they get the whole transcript
once more. A notice says whether earlier checkpoints have what was cleared.

`uninstall-hooks` removes the whole directory. If a session of the last day has work
that no checkpoint has, it removes only what is in a checkpoint or too old, leaves the
hooks, and fails with the session's ID. That includes a session that ended with files
still to be committed: only Entire's own copy in `.entire/metadata` has it then, and
uninstalling Entire deletes that. Devin's store does not count, because the user has to
know that the session must be attached. If a version of Entire cannot fetch it from
there, the transcript is brought back from Entire's copy.

Lines are [Entire Transcript Format](https://github.com/entireio/cli/blob/main/transcript/README.md)
with Devin-only data (role, usage, model, changed files) under a `devin` key.
Entire's web app renders that format for any agent; on its checkpoint page, any
other layout from an agent it has no parser for shows up empty. Tool output is
nested in its call, and lines with nothing to show have type `devin`, which
readers skip. `compact-transcript` returns the same lines without those extras.

Entire scopes a checkpoint by line offset, so **a line never moves**: messages
are matched by `message_id`, updated in place, and otherwise appended. Messages
Devin drops from its chain (compaction, revert) therefore stay. System messages
are left out: they are not conversation, and they change between runs.

**Missing data.** `prepare-transcript` fails if the session cannot be read, and the
transcript gets a line for that turn starting with `[Entire]`. The same goes for a
message that is not valid JSON and for a chain that does not lead back to its root.
A session no hook has fired for is left alone: it was restored from a checkpoint.

**Size.** Entire refuses more than 10 MB from an agent and then saves nothing, so the
transcript is kept under 9 MB (`size.go`). Later versions state their limit in
`ENTIRE_MAX_TRANSCRIPT_BYTES`.

**Attach.** `fetch-transcript` writes a session that no hook reported (`fetch.go`).
`sessions.working_directory` and the paths of edited files must be in this repository
or a worktree of it. For a folder that is gone, `git log` must show files in it. Shell
commands and files that were only read are not looked at, which the notice in the
transcript says. Entire asks the user only after the file is written, so until it has
saved the session, the notice marks the file as not agreed to. Reading it again
repeats the check and adds newer messages, and the first hook removes its content.

**Import.** `import-sessions` writes past sessions to a folder Entire gives it
(`import.go`). Without names it takes turns that edited files here only; the other
turns keep their lines without content. By name the rules of attach apply. Sessions
that hooks recorded or the user attached are left out.

**Cloud import.** With `cloud` in the request, `import-sessions` reads sessions from
Devin's API v3 (`cloud.go`). Unproven: it follows https://docs.devin.ai/v3-openapi.json
and has only run against a stand-in server. Not documented there: the unit of times,
rate limits, and whether session IDs equal those that hooks report. Organizations with a
domain of their own have [their own API
address](https://docs.devin.ai/api-reference/v3/overview), which is not supported. An
error at any point imports nothing. A turn's ID has the ID of its last message in it, so
a turn that has grown is imported again. The host is a variable only so that tests can
replace it, also when linking:
`-ldflags "-X …/internal/devin.cloudAPI=http://127.0.0.1:1234"`.

## Capabilities

| Capability | Declared | Why |
|---|---|---|
| hooks | yes | See above |
| transcript_analyzer | yes | Position, files, prompts |
| transcript_preparer | yes | Builds the transcript from the store |
| transcript_fetcher | yes | For `entire session attach`. Entire 0.14.1 ignores it |
| session_importer | yes | For `entire import devin`. Entire 0.14.1 ignores it |
| cloud_session_importer | yes | For `entire import devin --cloud`. Entire 0.14.1 ignores it |
| token_calculator | yes | Per-call metrics |
| compact_transcript | yes | Entire Transcript Format |
| uses_terminal | yes | |
| text_generator | no | Not wired |
| hook_response_writer | no | Not wired |
| subagent_aware_extractor | no | See below |

## Gaps

- **Double firing with Claude Code.** Devin also runs hooks from
  `.claude/settings.json` and `~/.claude/settings.json`. With this agent enabled
  Entire still attributes the session to Devin. Both hooks report each prompt, and
  Entire 0.14.1 then has it twice in the checkpoint's `prompt.txt`; the transcript
  and the web app show it once. Where only the Claude Code hooks are present, Entire
  tracks Devin sessions as Claude Code, without a transcript.
- **Resuming on another machine.** Devin resumes from its own store, so restoring
  a checkpoint restores the transcript but not Devin's memory.
- **`DEVIN_SESSION_STORE=files`** (experimental) bypasses SQLite and is not
  supported.
- **Subagents** run on separate chains (`subagent_heads(session_id, agent_id,
  chain_node_id, updated_at)`) that are not read. The session shows what a subagent
  was asked and what it reported. Its inner steps and its tokens are missing, and a
  notice says so behind the result, whose `metadata.extensions` has
  `subagent/agent_id`. One without a result is found in `subagent_heads`. Entire still sees its file changes
  through git. Its tool calls run the PostToolUse hook with the main turn's `prompt_id`
  and nothing that tells them apart (recorded), so a transcript made from hooks has
  them as the agent's own.
- **Several repositories in one session.** Hooks of each workspace directory run
  ([changelog](https://docs.devin.ai/cli/changelog/stable)), and each repository then gets the whole session.
- *(unverified)* `apply_patch` edits, which GPT models use and which need a paid
  plan, are expected in `file_operations` like other edits.
- *(unverified)* Compaction in the middle of a turn, resuming in another repository, Devin Desktop and
  Windows. The first two are covered by unit tests on constructed data. Hooks get a
  `cmd.exe` form on Windows when `sh` is not available.

## E2E prerequisites

- `devin` 3000.18.13 or later, logged in (`devin auth login`)
- `DEVIN_E2E=1 E2E_AGENT=devin mise run test:e2e:lifecycle`
- Run it from a plain terminal. Inside another agent's session, Entire credits
  the test commits to that session and the checkpoint assertions fail.
