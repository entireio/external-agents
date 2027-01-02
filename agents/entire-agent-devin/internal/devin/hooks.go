package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// HooksFileName is the standalone hooks file used by Devin CLI. Unlike
// .claude/settings.json, the hooks object is the entire file — event names
// are top-level keys with no "hooks" wrapper.
const HooksFileName = "hooks.v1.json"

// Devin hook names - these become subcommands under `entire hooks devin`.
const (
	HookNameSessionStart     = "session-start"
	HookNameSessionEnd       = "session-end"
	HookNameStop             = "stop"
	HookNameUserPromptSubmit = "user-prompt-submit"

	// Only Entire's Devin plugin runs these, and only cloud sessions need them.
	HookNamePreToolUse  = "pre-tool-use"
	HookNamePostToolUse = "post-tool-use"
)

// Event type values from the external agent protocol.
const (
	eventSessionStart = 1
	eventTurnStart    = 2
	eventTurnEnd      = 3
	eventSessionEnd   = 5
)

// ParseHook translates a Devin hook payload into a normalized lifecycle
// event. Devin payloads carry no transcript_path, so SessionRef is derived
// from the session ID.
func (a *Agent) ParseHook(hookName string, input []byte) (*protocol.EventJSON, error) {
	if len(input) == 0 {
		return nil, nil // No payload — nothing to parse (protocol contract)
	}
	var hook cloudHook
	if json.Unmarshal(input, &hook) == nil && cloudSession.MatchString(hook.SessionID) {
		return parseCloudHook(hookName, hook, input)
	}
	switch hookName {
	case HookNameSessionStart:
		event, err := parseSessionInfoEvent(input, eventSessionStart)
		if err == nil && event != nil {
			// A resumed session may have turns Entire never saw. Record them
			// now so they do not count as part of the next turn. Best-effort:
			// a new session has no messages yet, and turn end syncs again.
			_ = syncTranscript(event.SessionRef)
		}
		return event, err
	case HookNameUserPromptSubmit:
		event, err := parseTurnStart(input)
		if err == nil && event != nil {
			// An interrupted turn never reaches Stop. Record what it left
			// behind so it does not count as part of this one. Best-effort.
			_ = syncBeforeTurn(event.SessionRef)
		}
		return event, err
	case HookNameStop:
		event, err := parseSessionInfoEvent(input, eventTurnEnd)
		if err == nil && event != nil {
			// Devin's payloads do not name the model. Best-effort: a missing
			// model must not cost the turn its checkpoint.
			event.Model = latestModel(event.SessionID)
		}
		return event, err
	case HookNameSessionEnd:
		event, err := parseSessionInfoEvent(input, eventSessionEnd)
		if err == nil && event != nil {
			reported, _ := filepath.Glob(reportedPrompt(event.SessionID, "*"))
			for _, path := range reported {
				_ = os.Remove(path)
			}
		}
		return event, err
	default:
		return nil, nil // Unknown hooks have no lifecycle action
	}
}

func parseSessionInfoEvent(input []byte, eventType int) (*protocol.EventJSON, error) {
	var raw sessionInfoRaw
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse hook input: %w", err)
	}
	if raw.SessionID == "" {
		return nil, nil // No session — nothing to track
	}
	return &protocol.EventJSON{
		Type:       eventType,
		SessionID:  raw.SessionID,
		SessionRef: sessionRefForID(raw.SessionID),
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func parseTurnStart(input []byte) (*protocol.EventJSON, error) {
	var raw userPromptSubmitRaw
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse hook input: %w", err)
	}
	if raw.SessionID == "" || !firstReport(raw) {
		return nil, nil
	}
	return &protocol.EventJSON{
		Type:       eventTurnStart,
		SessionID:  raw.SessionID,
		SessionRef: sessionRefForID(raw.SessionID),
		Prompt:     raw.Prompt,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// firstReport reports whether no other hook has reported this prompt. Devin also runs
// Claude Code's hooks, so Entire can be told of a prompt twice, often at the same
// moment, and would store it twice. The first hook leaves an empty file named after the
// prompt. If that is not possible, the prompt counts as new: twice is better than never.
func firstReport(raw userPromptSubmitRaw) bool {
	if raw.PromptID == "" {
		return true
	}
	path := reportedPrompt(raw.SessionID, safePathSessionID(raw.PromptID))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return true
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return !errors.Is(err, os.ErrExist)
	}
	_ = f.Close()
	return true
}

// reportedPrompt returns the path of the file that marks a prompt as reported. The
// session's end removes these files.
func reportedPrompt(sessionID, prompt string) string {
	return strings.TrimSuffix(sessionRefForID(sessionID), ".jsonl") + ".prompt." + prompt
}

// --- Hook installation ---

// hooksFilePath returns the absolute path of .devin/hooks.v1.json for the repo.
func hooksFilePath() string {
	return filepath.Join(protocol.RepoRoot(), ".devin", HooksFileName)
}

// lifecycleHooks maps each Devin event to the verb it runs.
var lifecycleHooks = []struct{ event, verb string }{
	{"SessionStart", HookNameSessionStart},
	{"SessionEnd", HookNameSessionEnd},
	{"Stop", HookNameStop},
	{"UserPromptSubmit", HookNameUserPromptSubmit},
}

// hookCommand builds the command installed for a hook verb. The hooks file is
// often committed, so it names plain `entire`, resolved through PATH when the
// hook runs, rather than this machine's path. Failures are swallowed so a hook
// error never blocks Devin's turn.
func hookCommand(verb string) string {
	return fmt.Sprintf("sh -c 'if command -v entire >/dev/null 2>&1; then entire hooks devin %s >/dev/null 2>&1 || true; fi'", verb)
}

// entireHookPattern matches a whole command this agent installed (see
// hookCommand), including earlier versions that named entire by its full,
// possibly quoted, path, or the bare command. A user's own command that merely
// contains one is theirs, and must survive install and uninstall.
var entireHookPattern = regexp.MustCompile(
	`^(sh -c 'if command -v ` + entirePath + ` >/dev/null 2>&1; then )?` + entirePath +
		` hooks devin (session-start|session-end|stop|user-prompt-submit)( >/dev/null 2>&1 \|\| true; fi')?$`)

const entirePath = `'?([^;&|<>'"]*[/\\])?entire(\.exe)?'?`

func isEntireHook(command string) bool {
	return entireHookPattern.MatchString(command)
}

// InstallHooks installs Devin hooks in .devin/hooks.v1.json, replacing any
// outdated Entire hooks, and returns how many events it changed. With force,
// current hooks are rewritten too. Everything else in the file is preserved.
func (a *Agent) InstallHooks(_ bool, force bool) (int, error) {
	path := hooksFilePath()
	hooks, err := readHooksFile(path)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, h := range lifecycleHooks {
		command := hookCommand(h.verb)
		others, installed, err := splitEntireHooks(hooks[h.event])
		if err != nil {
			return 0, fmt.Errorf("%s: %s: %w", path, h.event, err)
		}
		if !force && len(installed) == 1 && installed[0] == command {
			continue
		}
		matcher, err := marshalJSON(map[string]any{
			"matcher": "",
			"hooks":   []map[string]string{{"type": "command", "command": command}},
		})
		if err != nil {
			return 0, err
		}
		if hooks[h.event], err = marshalJSON(append(others, matcher)); err != nil {
			return 0, err
		}
		count++
	}
	if count == 0 {
		return 0, nil
	}
	return count, writeHooksFile(path, hooks)
}

// UninstallHooks removes Entire hooks from .devin/hooks.v1.json.
func (a *Agent) UninstallHooks() error {
	path := hooksFilePath()
	hooks, err := readHooksFile(path)
	if err != nil {
		return err
	}
	changed := false
	for _, h := range lifecycleHooks {
		others, installed, err := splitEntireHooks(hooks[h.event])
		if err != nil {
			return fmt.Errorf("%s: %s: %w", path, h.event, err)
		}
		if len(installed) == 0 {
			continue
		}
		changed = true
		if len(others) == 0 {
			delete(hooks, h.event)
		} else if hooks[h.event], err = marshalJSON(others); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	return writeHooksFile(path, hooks)
}

// AreHooksInstalled reports whether every lifecycle hook is installed. Entire
// skips Claude Code's hooks in a Devin session on this answer, so a partial
// install must not count: the missing events would then not be recorded at all.
func (a *Agent) AreHooksInstalled() bool {
	hooks, err := readHooksFile(hooksFilePath())
	if err != nil {
		return false
	}
	for _, h := range lifecycleHooks {
		if _, installed, err := splitEntireHooks(hooks[h.event]); err != nil || len(installed) == 0 {
			return false
		}
	}
	return true
}

// readHooksFile returns the hooks file as raw JSON per event, or an empty map
// when there is no file.
func readHooksFile(path string) (map[string]json.RawMessage, error) {
	hooks := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return hooks, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read hooks: %w", err)
	}
	if err := json.Unmarshal(data, &hooks); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if hooks == nil { // the file holds null
		hooks = map[string]json.RawMessage{}
	}
	return hooks, nil
}

func writeHooksFile(path string, hooks map[string]json.RawMessage) error {
	compact, err := marshalJSON(hooks)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, compact, "", "  "); err != nil {
		return fmt.Errorf("format hooks: %w", err)
	}
	buf.WriteByte('\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create .devin directory: %w", err)
	}
	// The file also holds the user's hooks, so replace it whole, keeping its
	// mode and, if it is a symlink, the link.
	mode := os.FileMode(0o600)
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
		if info, err := os.Stat(path); err == nil {
			mode = info.Mode().Perm()
		}
	} else if _, err := os.Lstat(path); err == nil {
		// A link to a file that does not exist yet: write through it, since a
		// rename would replace the link. There is no content to lose.
		if err := os.WriteFile(path, buf.Bytes(), mode); err != nil {
			return fmt.Errorf("write hooks: %w", err)
		}
		return nil
	}
	if err := atomicWriteFile(path, buf.Bytes(), mode); err != nil {
		return fmt.Errorf("write hooks: %w", err)
	}
	return nil
}

// splitEntireHooks separates an event's matchers into those without Entire's
// hooks and the Entire commands found. Matchers stay raw JSON so fields this
// agent does not know, such as timeout, survive. A shape it cannot read is an
// error, never a reason to drop the user's configuration.
func splitEntireHooks(raw json.RawMessage) (others []json.RawMessage, installed []string, err error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	var matchers []json.RawMessage
	if err := json.Unmarshal(raw, &matchers); err != nil {
		return nil, nil, fmt.Errorf("unexpected hook format: %w", err)
	}
	for _, rawMatcher := range matchers {
		var matcher map[string]json.RawMessage
		if err := json.Unmarshal(rawMatcher, &matcher); err != nil {
			return nil, nil, fmt.Errorf("unexpected matcher format: %w", err)
		}
		var entries []json.RawMessage
		if len(matcher["hooks"]) > 0 {
			if err := json.Unmarshal(matcher["hooks"], &entries); err != nil {
				return nil, nil, fmt.Errorf("unexpected hooks list: %w", err)
			}
		}
		var kept []json.RawMessage
		for _, entry := range entries {
			var hook struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(entry, &hook); err != nil {
				return nil, nil, fmt.Errorf("unexpected hook entry: %w", err)
			}
			if isEntireHook(hook.Command) {
				installed = append(installed, hook.Command)
			} else {
				kept = append(kept, entry)
			}
		}
		if len(kept) == len(entries) {
			others = append(others, rawMatcher)
			continue
		}
		if len(kept) == 0 {
			continue
		}
		if matcher["hooks"], err = marshalJSON(kept); err != nil {
			return nil, nil, err
		}
		rest, err := marshalJSON(matcher)
		if err != nil {
			return nil, nil, err
		}
		others = append(others, rest)
	}
	return others, installed, nil
}

// marshalJSON encodes v without escaping the <, > and & common in commands.
func marshalJSON(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode hooks: %w", err)
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
