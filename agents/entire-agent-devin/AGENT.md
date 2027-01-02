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
| `UserPromptSubmit` | `user-prompt-submit` | TurnStart (2), with prompt |
| `Stop` | `stop` | TurnEnd (3), with model |
| `SessionEnd` | `session-end` | SessionEnd (5) |

```json
{"hook_event_name":"SessionStart","source":"startup","session_id":"snapdragon-layer"}
{"hook_event_name":"UserPromptSubmit","prompt":"...","source":"user","session_id":"...","prompt_id":"<uuid>"}
{"hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"...","session_id":"...","prompt_id":"<uuid>"}
{"hook_event_name":"SessionEnd","reason":"other","session_id":"...","prompt_id":"<uuid>"}
```

- There is no `transcript_path`, `cwd` or model in any payload. The transcript
  path is derived from `session_id`; the model is read from the store at `Stop`.
- Locally, `session_id` is a word pair and survives `devin -r <id>`.
- Hook processes get both `DEVIN_PROJECT_DIR` and `CLAUDE_PROJECT_DIR`.
- `SessionEnd` and `SessionTitle` do not fire in cloud sessions (per docs).

## Cloud sessions

Seen in real cloud sessions on 2026-12-30, except where marked *(simulated)*:

- There is no session store. `session_id` is `devin-` and 32 hexadecimal digits.
- Hooks run in `~/repos`, above the repositories. Entire after 0.14.1 then runs this
  agent for each of them.
- `prompt` is wrapped in a `<received_chat_message …>` tag with the sender's name, GitHub
  username and email address.
- The first prompt of a session started on Devin's website fires no `UserPromptSubmit`
  (two of two sessions).

```json
{"hook_event_name":"PostToolUse","tool_name":"exec","tool_input":{"command":"..."},"tool_use_id":"call-<uuid>","tool_response":{"success":true,"output":"...","error":null},"session_id":"...","prompt_id":"<uuid>"}
```

So `cloud.go` makes the transcript from the hooks. Local sessions do not use it.

| Devin hook | `entire hooks devin <verb>` | Event |
|---|---|---|
| `PreToolUse` | `pre-tool-use` | TurnStart (2) if the prompt was not reported *(simulated)* |
| `PostToolUse` | `post-tool-use` | The same, or none |

- Entire's Devin plugin runs these two. `entire enable` does not install them, because
  local sessions do not need a hook for every tool call. Without the plugin, a cloud
  transcript has only prompts and last replies.
- `prompt_id` is the same in all hooks of a turn. Record IDs begin with its hash, which
  tells whether a turn has begun or ended, and a second copy of a hook from a new one.
- Entire takes a turn's position after the hook that starts it. So a turn's records wait
  in `<id>.waiting` until the turn ends or Entire reads the transcript.
- Only the text inside the tag is kept (`chat_message.go`). If the tag has another form
  than the one seen, a notice replaces the prompt.
- Thinking, the model and tokens are not reported. Long texts are cut.

## Session store

`~/.local/share/devin/cli/sessions.db` (`$XDG_DATA_HOME` honoured;
`%APPDATA%\devin\cli` on Windows). Devin Desktop uses `cli-next/` with the same
schema *(reported in #78)*. SQLite in WAL mode; the agent opens it read-only.

`message_nodes` is a forest. `sessions.main_chain_id` points at the newest
message, and `parent_node_id` leads back to the root. Things that will bite:

- **Node IDs are not stable.** Devin re-inserts the whole conversation under new
  IDs on resume and when system messages change. Only `chat_message.message_id`
  survives.
- Rows off the main chain are copies or abandoned branches.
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

`.entire/tmp/devin/<session_id>.jsonl`, one user, assistant or tool message per
line, refreshed by `prepare-transcript` and at `SessionStart` and `UserPromptSubmit`
(an interrupted turn fires no `Stop`).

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

`prepare-transcript` fails if a store exists but cannot be read, so an old
transcript is not passed off as current. If the session is in no local store, an
existing transcript is kept as is (it was restored from another machine).

## Capabilities

| Capability | Declared | Why |
|---|---|---|
| hooks | yes | See above |
| transcript_analyzer | yes | Position, files, prompts |
| transcript_preparer | yes | Builds the transcript from the store |
| token_calculator | yes | Per-call metrics |
| compact_transcript | yes | Entire Transcript Format |
| uses_terminal | yes | |
| text_generator | no | Not wired |
| hook_response_writer | no | Not wired |
| subagent_aware_extractor | no | See below |

## Gaps

- **Double firing with Claude Code.** Devin also runs hooks from
  `.claude/settings.json` and `~/.claude/settings.json`. With this agent enabled
  Entire still attributes the session to Devin. Entire after 0.14.1 then
  passes both copies of a prompt to this agent, which reports it once. Both have the same
  `prompt_id` (real session, 2027-01-01). Up to 0.14.1, each
  prompt is stored twice in `prompt.txt`. Where only the Claude Code hooks are present,
  Entire tracks Devin sessions as Claude Code, without a transcript.
- **Resuming on another machine.** Devin resumes from its own store, so restoring
  a checkpoint restores the transcript but not Devin's memory.
- **`DEVIN_SESSION_STORE=files`** (experimental) bypasses SQLite and is not
  supported.
- **Subagents** run on separate chains (`subagent_heads`) that are not read.
  Entire still sees their file changes through git.
- *(unverified)* `apply_patch` edits, which GPT models use and which need a paid
  plan, are expected in `file_operations` like other edits.
- *(unverified)* Live compaction, Devin Desktop and Windows. Compaction is
  covered by a unit test on constructed data.

## E2E prerequisites

- `devin` 3000.18.13 or later, logged in (`devin auth login`)
- `DEVIN_E2E=1 E2E_AGENT=devin mise run test:e2e:lifecycle`
- Run it from a plain terminal. Inside another agent's session, Entire credits
  the test commits to that session and the checkpoint assertions fail.
