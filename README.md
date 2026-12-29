# External Agents for Entire CLI

This repository contains standalone external agent binaries that extend the [Entire CLI](https://github.com/entireio/cli) with support for additional AI coding agents.

## What Are External Agents?

External agents are standalone binaries (named `entire-agent-<name>`) that teach Entire CLI how to work with AI coding agents it doesn't natively support. When an external agent is installed on your `PATH`, Entire discovers it automatically and gains the ability to:

- **Create checkpoints** during AI coding sessions so you can rewind mistakes
- **Capture transcripts** of what the AI agent did and why
- **Install hooks** so the AI agent's lifecycle events (start, stop, commit) flow through Entire

External agents communicate with Entire CLI via subcommands that accept and return JSON over stdin/stdout. See the [external agent protocol spec](https://github.com/entireio/cli/blob/main/docs/architecture/external-agent-protocol.md) for the full interface.

## Available Agents

| Agent | Directory | Status |
|-------|-----------|--------|
| [Kiro](agents/entire-agent-kiro/) | `agents/entire-agent-kiro/` | Implemented — hooks + transcript analysis |
| [Amp](agents/entire-agent-amp/) | `agents/entire-agent-amp/` | Implemented — hooks + transcript analysis + token calculation + compact transcripts |
| [LangGraph](agents/entire-agent-langgraph/) | `agents/entire-agent-langgraph/` | Implemented — Python callback bridge + transcript analysis |
| [CrewAI](agents/entire-agent-crewai/) | `agents/entire-agent-crewai/` | Implemented — Python event listener bridge + transcript analysis |
| [Qwen Code](agents/entire-agent-qwen/) | `agents/entire-agent-qwen/` | Implemented — hooks + transcript analysis + compact transcripts |
| [Grok Build](agents/entire-agent-grok/) | `agents/entire-agent-grok/` | Implemented — hooks + transcript analysis + compact transcripts |
| [Oh My Pi](agents/entire-agent-omp/) | `agents/entire-agent-omp/` | Implemented — hooks + transcript analysis + compact transcripts |
| [Kilo](agents/entire-agent-kilo/) | `agents/entire-agent-kilo/` | Implemented (preview) — hooks + transcript analysis + token calculation + compact transcripts |
| [Devin CLI](agents/entire-agent-devin/) | `agents/entire-agent-devin/` | Implemented (preview) — hooks + transcript analysis + token calculation + compact transcripts |
| [Goose](agents/entire-agent-goose/) | `agents/entire-agent-goose/` | Implemented (preview) — hooks + transcript analysis + token calculation + compact transcripts |
| [Hermes Agent](agents/entire-agent-hermes/) | `agents/entire-agent-hermes/` | Implemented (preview) — sanitized observer hooks + transcript analysis + compact transcripts |
| [Sarvam Code](agents/entire-agent-sarvam/) | `agents/entire-agent-sarvam/` | Implemented (preview) — hooks + transcript analysis + token calculation + compact transcripts |
| [Mistral Vibe](agents/entire-agent-vibe/) | `agents/entire-agent-vibe/` | Implemented — hooks + transcript analysis + transcript preparation + token calculation + compact transcripts |

See each agent's own README for setup and usage instructions.

## Enabling External Agents

External agent discovery is opt-in. Once an `entire-agent-<name>` binary is on your `PATH`, set `external_agents: true` in the repo's `.entire/settings.json` so Entire scans for it:

```json
{
  "external_agents": true
}
```

Without this flag, Entire ignores external agent binaries even when they're installed.

### LangGraph and CrewAI

LangGraph and CrewAI support is provided by the Python package
[`entire-adapter`](https://pypi.org/project/entire-adapter/). These entries
bridge framework lifecycle callbacks into Entire rather than wrapping a
standalone chat CLI.

For LangGraph or LangChain projects:

```bash
pip install "entire-adapter[langgraph]"
entire enable --agent langgraph --telemetry=false
```

For CrewAI projects:

```bash
pip install "entire-adapter[crewai]"
entire enable --agent crewai --telemetry=false
```

After enabling, add the adapter to your framework code. LangGraph uses
`EntireCallbackHandler`; CrewAI uses `EntireCrewAIListener`.

### Qwen Code

Qwen support targets the terminal `qwen` coding agent:

```bash
cd agents/entire-agent-qwen
mise run build
cp entire-agent-qwen /usr/local/bin/

cd /path/to/your/repo
entire enable --agent qwen --telemetry=false
qwen -p "Create hello.txt with hello world" --yolo
```

The adapter installs Qwen command hooks in `.qwen/settings.json`. The stable Entire sidecar transcript lives in a repo-scoped OS temp directory, with a small `.entire/tmp/<session>.json` marker for Entire session discovery. Qwen Code must execute actual tools for checkpoints; local model backends that only print XML-style tool tags as text will not fire Qwen `PostToolUse` hooks.

### Grok Build

Grok support targets the Grok Build CLI:

```bash
cd agents/entire-agent-grok
mise run build
cp entire-agent-grok ~/.local/bin/

cd /path/to/your/repo
entire enable --agent grok --telemetry=false
grok "Create hello.txt with hello world"
```

The adapter installs Grok command hooks in `.grok/hooks/entire.json` and reads native transcripts from `~/.grok/sessions/<encoded-cwd>/<session-id>/chat_history.jsonl`. Project hooks require folder trust (`/hooks-trust` or `--trust`) before they execute, and until the folder is trusted Grok skips them silently, so nothing is captured.

Restored sessions can be resumed with `grok --resume <session-id>`, but not at full fidelity: Grok's `encrypted_content` reasoning state is stripped before storage, so a resumed session replays the conversation without its prior reasoning context. Sessions captured before this behaviour shipped cannot be resumed at all. See the [agent README](agents/entire-agent-grok/README.md#session-restore-and-resume).

### Hermes Agent

Hermes support uses an embedded standalone observer plugin and requires an explicit `HERMES_HOME`; it never falls back to the default profile. The observer stores a repository-scoped sanitized JSONL transcript and intentionally excludes system/developer prompts, memory, full history, platform identifiers, environment data, secrets, tool arguments, and raw tool results.

```bash
cd agents/entire-agent-hermes
mise run build
export PATH="$PWD:$PATH"
export HERMES_HOME=/absolute/path/to/a/hermes/profile

cd /path/to/your/repo
entire enable --agent hermes --telemetry=false
hermes --yolo --ignore-rules -z "Create hello.txt with hello world"
```

One profile can register multiple repositories. Uninstalling the adapter from one repository leaves unrelated Hermes plugins and other repository registrations intact. See the [Hermes adapter README](agents/entire-agent-hermes/) for the disposable-profile verification flow.

### Mistral Vibe

Mistral Vibe support targets the [Mistral Vibe Code](https://github.com/ChrisFist/EntireMistralVibe) VS Code extension / CLI (by Mistral AI):

```bash
cd agents/entire-agent-vibe
mise run build
cp entire-agent-vibe ~/.local/bin/

cd /path/to/your/repo
entire enable --agent vibe --telemetry=false
```

The adapter installs a managed `post_agent` hook in `.vibe/hooks.toml` that maps to Entire's TurnEnd event so the CLI stores a checkpoint per turn. Vibe journals sessions under `~/.vibe/logs/session/unified/<session-uuid>/journal/` as a rolling window, so transcripts are captured at turn end: `prepare-transcript` waits for the journal to settle (the final assistant message is flushed after the hook fires) and renders readable Markdown, and `compact-transcript` merges that Markdown with the live journal so the compact transcript carries the full history plus the complete recent tail. On Windows, use the `.cmd` wrapper described in the [agent README](agents/entire-agent-vibe/).

## Building a New External Agent

This repo includes a skill that guides you through building a new external agent with two test layers:

1. **Protocol compliance** — generic subcommand coverage from [`entireio/external-agents-tests`](https://github.com/entireio/external-agents-tests)
2. **Lifecycle integration** — repo-local `e2e/` tests that exercise `entire enable`, prompt execution, checkpoints, and rewind
3. **Implementation** — build the binary until both layers pass, then add unit tests

### Getting Started — Zero Setup

Clone the repo and open it in your AI coding tool. Each tool auto-discovers the skill with no additional configuration:

| Tool | How it discovers | What to say |
|------|-----------------|-------------|
| **Claude Code** | `.claude/skills/` directory | `/entire-external-agent` |
| **Codex** | `AGENTS.md` at project root | "Build an external agent" |
| **Cursor** | `.cursor/rules/` directory | "Build an external agent" |
| **OpenCode** | `.opencode/plugins/` auto-loaded | "Build an external agent" |

The skill files live in `.claude/skills/entire-external-agent/` if you want to read the details.

## Testing

Testing is intentionally split:

- **Generic protocol checks** run in GitHub Actions via [`entireio/external-agents-tests`](https://github.com/entireio/external-agents-tests). The workflow builds each `entire-agent-*` binary in this repo and runs the shared compliance suite against it.
- **Agent unit/build checks** run in GitHub Actions for every `agents/entire-agent-*` directory discovered at runtime.
- **Lifecycle tests** stay in this repo's [`e2e/`](e2e/) harness. These verify the parts that depend on Entire itself and on the real agent CLI: prompt execution, hook installation after `entire enable`, checkpoint creation, rewind behavior, and interactive sessions.
- **Unit tests** live with each agent implementation under [`agents/`](agents/).

### Running Tests

```bash
# Run default test suite for all agents
mise run test

# Same as test, kept for explicit CI-style naming
mise run test:ci

# Run lifecycle integration tests from this repo
mise run test:e2e

# Same as test:e2e, kept as the explicit name
mise run test:e2e:lifecycle
```

Protocol compliance runs in CI through [`.github/workflows/protocol-compliance.yml`](.github/workflows/protocol-compliance.yml).

For a newly added agent to be picked up automatically by local root tasks and CI, add `agents/entire-agent-<name>/mise.toml` with `build` and `test` tasks. The shared runner falls back to Go defaults when `go.mod` exists, but the `mise` tasks are the contract for non-standard setups.

### Lifecycle Harness Architecture

The lifecycle harness auto-discovers and builds all agents in `agents/` via `TestMain`:

| File | Purpose |
|------|---------|
| `e2e/setup_test.go` | `TestMain` entry point — discovers agents, builds binaries, configures PATH |
| `e2e/lifecycle_test.go` | Shared lifecycle scenarios run against every registered agent |
| `e2e/agents/` | Agent adapters for the real CLIs used during lifecycle tests |
| `e2e/entire/` | Entire CLI wrappers used by lifecycle assertions |
| `e2e/testutil/` | Repo setup, artifact capture, git helpers, and checkpoint assertions |

### Environment Variables

| Variable | Description |
|----------|-------------|
| `E2E_ENTIRE_BIN` | Path to the `entire` binary (defaults to `entire` from PATH) |
| `E2E_AGENT` | Filter lifecycle runs to a single registered agent |
| `E2E_ARTIFACT_DIR` | Override lifecycle artifact output directory |
| `E2E_KEEP_REPOS` | Preserve temp repos for debugging |
| `E2E_CONCURRENT_TEST_LIMIT` | Override the per-agent lifecycle concurrency limit |
| `QWEN_E2E` | Set to `1` with `E2E_AGENT=qwen` to run live Qwen Code lifecycle tests |
| `HERMES_E2E` | Set to `1` with `E2E_AGENT=hermes` and an explicit disposable `HERMES_HOME` to run live Hermes lifecycle tests |

## Repository Layout

```
agents/                          # Standalone external agent projects
  entire-agent-kiro/             # Kiro agent (Go binary)
  entire-agent-amp/              # Amp agent (Go binary)
  entire-agent-langgraph/        # LangGraph callback bridge (Python wrapper)
  entire-agent-crewai/           # CrewAI listener bridge (Python wrapper)
  entire-agent-qwen/             # Qwen Code agent (Go binary)
  entire-agent-omp/              # Oh My Pi agent (Go binary)
  entire-agent-kilo/             # Kilo agent (Go binary)
  entire-agent-devin/            # Devin CLI agent (Go binary)
  entire-agent-hermes/           # Hermes Agent (Go binary + embedded observer plugin)
  entire-agent-sarvam/           # Sarvam Code agent (Go binary)
  entire-agent-vibe/             # Mistral Vibe agent (single-file Python script)
e2e/                             # Lifecycle integration harness
.github/workflows/               # CI, including protocol compliance via external-agents-tests
.claude/skills/entire-external-agent/  # Skill files (research, test-writer, implementer)
AGENTS.md                        # Codex auto-discovery
.cursor/rules/                   # Cursor auto-discovery
.opencode/plugins/               # OpenCode auto-discovery
```