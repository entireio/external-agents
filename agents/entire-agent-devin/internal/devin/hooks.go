package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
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
	HookNamePreToolUse       = "pre-tool-use"
	HookNamePostToolUse      = "post-tool-use"
)

// Event type values from the external agent protocol.
const (
	eventSessionStart = 1
	eventTurnStart    = 2
	eventTurnEnd      = 3
	eventSessionEnd   = 5
	eventModelUpdate  = 8
)

var hookEvents = map[string]int{
	HookNameSessionStart:     eventSessionStart,
	HookNameUserPromptSubmit: eventTurnStart,
	// Tool hooks only emit an event when handleTurnHook selects one.
	HookNamePreToolUse:  0,
	HookNamePostToolUse: 0,
	HookNameStop:        eventTurnEnd,
	HookNameSessionEnd:  eventSessionEnd,
}

// Match the cloud session IDs accepted by Entire's parent-directory hook router.
var cloudIDPattern = regexp.MustCompile(`^devin-[0-9a-f]{32}$`)

// ParseHook translates a Devin hook payload into a normalized lifecycle
// event. Devin payloads carry no transcript_path, so SessionRef is derived
// from the session ID.
//
// It also brings the transcript up to date at each boundary, which is how
// messages are tied to this repository and to a turn (see sync.go). That is
// best-effort here: PrepareTranscript repeats it and reports what went wrong.
func (a *Agent) ParseHook(hookName string, input []byte) (*protocol.EventJSON, error) {
	eventType, ok := hookEvents[hookName]
	if !ok || len(input) == 0 {
		return nil, nil // no lifecycle action (protocol contract)
	}
	var raw hookPayload
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse hook input: %w", err)
	}
	raw.Prompt = promptText(raw.Prompt)
	if raw.SessionID == "" {
		return nil, nil // No session — nothing to track
	}
	if err := validateSessionID(raw.SessionID); err != nil {
		return nil, err
	}
	// The plugin can signal an exec before it commits. Only hook-backed
	// cloud turns with a correlation ID can use this early signal.
	if hookName == HookNamePreToolUse && (raw.ToolName != "exec" || raw.PromptID == "" || !cloudIDPattern.MatchString(raw.SessionID)) {
		return nil, nil
	}
	ref, err := sessionRefForID(raw.SessionID)
	if err != nil {
		return nil, err
	}
	if err := prepareSessionDir(ref); err != nil {
		return nil, err
	}
	unlock, locked := lockSession(ref, lockWait)
	defer unlock()
	t := readTurn(ref)
	event := &protocol.EventJSON{
		Type:       eventType,
		SessionID:  raw.SessionID,
		SessionRef: ref,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	switch hookName {
	case HookNameSessionStart:
		_ = os.Remove(sibling(ref, closedExt))
		sweepSessions(ref, true)
		_ = syncBeforeTurn(ref, "")
		_ = expireTurns(ref, false)
	case HookNamePreToolUse, HookNamePostToolUse, HookNameUserPromptSubmit, HookNameStop:
		return handleTurnHook(event, hookName, raw, input, t, locked)
	case HookNameSessionEnd:
		// A turn still open was interrupted: it fires no Stop. Entire looks for
		// changed files only at the end of a turn, and a commit after the session
		// is linked by those files. So report that instead: the session then stays
		// idle in Entire, like one whose agent was closed. Another copy of this hook
		// must not end the session while Entire still looks.
		closed := sibling(ref, closedExt)
		if info, err := os.Lstat(closed); err == nil && !olderThan(info.ModTime(), time.Minute) {
			return nil, nil
		}
		if t != nil && (t.Open && t.Ended == "" || undeliveredStop(ref, t)) && atomicWriteFile(closed, nil, 0o600) == nil {
			event.Type, event.Model = eventTurnEnd, latestModel(raw.SessionID)
		}
		_ = syncBeforeTurn(ref, "")
		_ = expireTurns(ref, false)
		endSession(ref, locked)
	}
	return event, nil
}

// Stop never starts a turn. Only a new prompt or the first tool of a
// hook-backed turn can reach startTurn.
func handleTurnHook(event *protocol.EventJSON, name string, raw hookPayload, input []byte, current *turn, locked bool) (*protocol.EventJSON, error) {
	ref, id := event.SessionRef, raw.PromptID
	// Serialize contenders before reading their state. A previous
	// contender may have finished since the session lock timed out.
	tool := name == HookNamePreToolUse || name == HookNamePostToolUse
	if name == HookNameUserPromptSubmit || (tool && locked && (current == nil || current.PromptID != id)) {
		release, starting := lockStart(ref, id)
		if !starting {
			if name == HookNamePreToolUse {
				return nil, nil
			}
			if name == HookNameUserPromptSubmit {
				return nil, noteEvent(ref, eventPrompt, raw, input)
			}
			return nil, noteEvent(ref, eventTool, raw, input)
		}
		defer release()
		if !locked {
			current = readTurn(ref)
		}
	}
	// The common path needs only the active turn. A new start, even
	// without an ID, needs the existing records to settle the old turn.
	var records []record
	var err error
	active := current != nil && current.Open && id != "" && current.PromptID == id
	if !active && (id != "" || name == HookNameUserPromptSubmit) {
		records, _, err = knownRecords(ref)
	}
	history := groupTurns(records)
	known, hasPrompt := history.lookup(current, id)
	if current == nil && known && name != HookNameUserPromptSubmit {
		// SessionEnd removed the live turn. A different payload may still
		// carry new content even if its turn is already on file.
		if (name == HookNameStop && raw.LastAssistantMessage == "") || duplicateEvent(records, name, raw, input) {
			return nil, nil
		}
	}
	switch name {
	case HookNameStop:
		_ = noteEvent(ref, eventReply, raw, input)
		if known && current != nil && id != current.PromptID && id != current.EndID {
			return nil, nil // a late reply cannot close a newer turn
		}
		if !endTurn(ref, id) {
			return nil, nil
		}
		event.Model = latestModel(raw.SessionID)
		_ = expireTurns(ref, false)
		sweepSessions(ref, false)
		return event, nil
	case HookNameUserPromptSubmit:
		if err != nil || hasPrompt {
			return nil, err
		}
		if known {
			if !locked {
				return nil, noteEvent(ref, eventPrompt, raw, input)
			}
			return nil, fillPrompt(ref, current, raw, input)
		}
	case HookNamePreToolUse, HookNamePostToolUse:
		if name == HookNamePostToolUse && locked && err == nil && retryToolPrompt(event, raw, current, known, history) {
			return event, nil
		}
		canStart := locked && err == nil && !known && id != ""
		if !canStart || !useHooks(records, raw.SessionID) {
			if name == HookNamePreToolUse {
				return nil, nil
			}
			update := modelUpdate(ref, raw.SessionID, locked, current)
			// An interrupted session may lose its store before SessionEnd.
			// Save the first tool's store-backed prompt while it is available.
			if locked && active && current.Ended == "" && current.PromptMessage == "" && !onlyFromHooks(ref, records) {
				_ = syncOpenTurn(ref)
			}
			return update, noteEvent(ref, eventTool, raw, input)
		}
	}
	next := turn{PromptID: id, Recent: history.displaced(current)}
	return startTurn(event, raw, input, next, len(records) == 0, name), nil
}

// A delayed prompt supplies content without moving the checkpoint boundary.
func fillPrompt(ref string, current *turn, raw hookPayload, input []byte) error {
	if err := noteEvent(ref, eventPrompt, raw, input); err != nil {
		return err
	}
	if current != nil && current.Open && current.PromptID == raw.PromptID {
		current.Prompt = hashPrompt(raw.Prompt)
		return writeTurn(ref, *current)
	}
	return syncOpenTurn(ref)
}

// Settle the previous turn before recording new content.
func startTurn(event *protocol.EventJSON, raw hookPayload, input []byte, next turn, empty bool, hookName string) *protocol.EventJSON {
	ref := event.SessionRef
	_ = os.Remove(sibling(ref, closedExt))
	event.Type, event.Model = eventTurnStart, latestModel(raw.SessionID)
	if hookName == HookNameUserPromptSubmit {
		event.Prompt = raw.Prompt
		next.Prompt = hashPrompt(raw.Prompt)
	} else {
		next.ModelReported = event.Model != ""
		_ = noteEvent(ref, eventNoPrompt, raw, input)
	}
	left, err := settle(ref, event.Prompt, next.PromptID)
	next.LeftPrompt = left
	next.Started, next.Open = time.Now().UTC().Format(time.RFC3339Nano), true
	next.Settled = err == nil || empty && errors.Is(err, errSessionNotFound)
	_ = writeTurn(ref, next)
	_ = expireTurns(ref, true)
	switch hookName {
	case HookNameUserPromptSubmit:
		_ = noteEvent(ref, eventPrompt, raw, input)
	case HookNamePostToolUse:
		// A pre-hook does not establish that a command ran.
		if err := noteEvent(ref, eventTool, raw, input); err != nil {
			_ = reportProblem(ref, "a tool call could not be recorded: "+err.Error())
		}
	}
	sweepSessions(ref, false)
	return event
}

// A temporarily missing store must not switch an existing transcript to hooks.
func useHooks(records []record, sessionID string) bool {
	fromHooks, fromStore := recordSources(records)
	if fromHooks || fromStore {
		return fromHooks
	}
	stored, err := sessionIsStored(sessionID)
	return !stored && err == nil
}

// modelUpdate reports the model once per turn, at the first tool call. A commit
// that Devin makes during the turn would otherwise not have it: when the first
// prompt is sent, Devin's store may not have the session yet. locked is false if
// another hook may be changing the session's files.
func modelUpdate(sessionRef, sessionID string, locked bool, t *turn) *protocol.EventJSON {
	if t == nil || !t.Open || t.ModelReported || !locked {
		return nil
	}
	model := latestModel(sessionID)
	if model == "" {
		return nil
	}
	t.ModelReported = true
	if writeTurn(sessionRef, *t) != nil {
		return nil
	}
	return &protocol.EventJSON{
		Type: eventModelUpdate, SessionID: sessionID, SessionRef: sessionRef, Model: model,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
}

// endTurn records the turn that just ended and closes it. A turn that could not
// be recorded stays open for PrepareTranscript to try again, and to report.
//
// A second Stop can still matter if the CLI died after parse-hook recorded
// the end but before it handled the event. An idle CLI has already handled it.
func endTurn(sessionRef, promptID string) (ended bool) {
	t := readTurn(sessionRef)
	endedBefore := t != nil && (t.PromptID == promptID || t.EndID == promptID) && (!t.Open || t.Ended != "" && t.EndID == promptID)
	before, beforeErr := os.ReadFile(sessionRef)
	if t == nil {
		t = &turn{Started: time.Now().UTC().Format(time.RFC3339Nano)}
		_ = writeTurn(sessionRef, *t)
	}
	if t.EndID != promptID && t.EndID != t.PromptID && !hasEvents(sessionRef) {
		t.remember(t.EndID)
	}
	if syncEndedTurn(sessionRef, promptID) == nil {
		t.Open, t.EndID = false, promptID
	} else {
		t.Open, t.Ended, t.EndID = true, time.Now().UTC().Format(time.RFC3339Nano), promptID
	}
	after, err := os.ReadFile(sessionRef)
	unchanged := err == nil && beforeErr == nil && bytes.Equal(before, after)
	ended = !endedBefore || !unchanged || undeliveredStop(sessionRef, t)
	if ended {
		t.StopPID = os.Getppid()
	}
	_ = writeTurn(sessionRef, *t)
	return ended
}

// A concurrent Stop can see an active CLI while the first one is still
// delivering the event. Retry only if the earlier caller has exited.
func undeliveredStop(sessionRef string, t *turn) bool {
	if t.StopPID <= 1 {
		return false
	}
	p, err := os.FindProcess(t.StopPID)
	if err == nil {
		// On Unix, FindProcess alone succeeds even for an exited process.
		err = p.Signal(syscall.Signal(0))
		_ = p.Release()
		if !errors.Is(err, os.ErrProcessDone) {
			return false
		}
	} else if runtime.GOOS != "windows" || errors.Is(err, os.ErrPermission) {
		return false
	}
	// Check after observing the exit: an active CLI may finish just before it.
	return readEntireState(sessionRef).Phase == "active"
}

// --- Hook installation ---

// hooksFilePath returns the file behind .devin/hooks.v1.json, which need not
// exist yet. Teams may link it to another file in the repository, but a link
// that leaves the repository, or leads into its git directory or .entire, is
// refused: a repository could commit one to have some other file rewritten.
func hooksFilePath() (string, error) {
	root, err := filepath.EvalSymlinks(protocol.RepoRoot())
	if err != nil {
		return "", fmt.Errorf("resolve repository: %w", err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", fmt.Errorf("resolve repository: %w", err)
	}
	path := filepath.Join(root, ".devin", HooksFileName)
	target, err := resolveLinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve hooks file: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	isGit := func(name string) bool { return strings.EqualFold(name, ".git") }
	parts := strings.Split(filepath.ToSlash(rel), "/")
	refused := slices.ContainsFunc(parts, isGit) || strings.EqualFold(parts[0], ".entire")
	if dir, err := filepath.EvalSymlinks(gitCommonDir(root)); err == nil && !refused { // it can have another name
		inside, err := filepath.Rel(dir, target)
		refused = err == nil && filepath.IsLocal(inside)
	}
	if err != nil || !filepath.IsLocal(rel) || refused {
		return "", fmt.Errorf("refusing %s: it links outside the repository's files", filepath.Join(".devin", HooksFileName))
	}
	return target, nil
}

// resolveLinks is filepath.EvalSymlinks for a path whose end may not exist.
func resolveLinks(path string) (string, error) {
	for range 40 { // as many links as Linux follows
		resolved, err := filepath.EvalSymlinks(path)
		if !errors.Is(err, os.ErrNotExist) {
			return resolved, err
		}
		// Something is missing: this path, a folder above it, or the target of
		// a link. Resolve the folder, then follow the link if it is one.
		dir, err := resolveLinks(filepath.Dir(path))
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, filepath.Base(path))
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil // nothing there yet
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return path, err
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		path = target
	}
	return "", fmt.Errorf("too many links at %s", path)
}

// lifecycleHooks maps each Devin event to the verb it runs.
var lifecycleHooks = []struct{ event, verb string }{
	{"SessionStart", HookNameSessionStart},
	{"SessionEnd", HookNameSessionEnd},
	{"Stop", HookNameStop},
	{"UserPromptSubmit", HookNameUserPromptSubmit},
	{"PostToolUse", HookNamePostToolUse},
}

// hookCommand builds the command installed for a hook verb. The hooks file is
// often committed, so it names plain `entire`, resolved through PATH when the
// hook runs, rather than this machine's path. Failures are swallowed so a hook
// error never blocks Devin's turn.
func hookCommand(verb string, windows bool) string {
	if windows {
		// The form Entire's CLI uses for hosts that may run hooks through
		// PowerShell or cmd.exe, which cut the sh form apart. Which shell Devin
		// uses on Windows is not documented; this is untested there.
		return fmt.Sprintf(`cmd.exe /d /s /c "set NoDefaultCurrentDirectoryInExePath=1& pushd %%SystemRoot%%& where.exe entire >nul 2>nul & if errorlevel 1 (popd& ver>nul) else (popd& entire hooks devin %s >nul 2>nul & ver>nul)"`, verb)
	}
	// The braces are for bash 3.2, the sh of macOS: it reports a crashed entire on
	// its own stderr, which has to be redirected too.
	return fmt.Sprintf("sh -c 'if command -v entire >/dev/null 2>&1; then { entire hooks devin %s || true; } >/dev/null 2>&1; fi'", verb)
}

// workingHookCommands are the forms of a hook that need no reinstall: this
// machine's, that of a machine the file may be shared with, and the earlier one.
func workingHookCommands(verb string) []string {
	return []string{
		hookCommand(verb, false),
		hookCommand(verb, true),
		fmt.Sprintf("sh -c 'if command -v entire >/dev/null 2>&1; then entire hooks devin %s >/dev/null 2>&1 || true; fi'", verb),
	}
}

// useWindowsHooks reports whether hooks need the Windows form here: on Windows,
// unless sh works, as Entire's CLI decides for other agents.
func useWindowsHooks() bool {
	if runtime.GOOS != "windows" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, "sh", "-c", "exit 0")
	probe.Dir = os.TempDir() // never the repository, which could hold its own sh
	return probe.Run() != nil
}

// entireHookPattern matches a whole command this agent installed (see
// hookCommand), including earlier versions that named entire by its full,
// possibly quoted, path, or the bare command. A user's own command that merely
// contains one is theirs, and must survive install and uninstall.
var entireHookPattern = regexp.MustCompile(
	`^(sh -c 'if command -v ` + entirePath + ` >/dev/null 2>&1; then )?` + entirePath +
		` hooks devin (session-start|session-end|stop|user-prompt-submit|post-tool-use)( >/dev/null 2>&1 \|\| true; fi')?$`)

const entirePath = `['"]?([^;&|<>'"]*[/\\])?entire(\.exe)?['"]?`

func isEntireHook(command string) bool {
	return entireHookPattern.MatchString(command) || slices.ContainsFunc(lifecycleHooks, func(h struct{ event, verb string }) bool {
		return slices.Contains(workingHookCommands(h.verb), command)
	})
}

// minCLIVersion is the first Entire release that stores this agent's
// transcripts. Older ones save checkpoints whose transcript is empty.
var minCLIVersion = [3]int{0, 11, 6}

// checkCLIVersion refuses a release older than minCLIVersion. A version that is
// not a release number, such as "dev", is accepted.
func checkCLIVersion(version string) error {
	var v [3]int
	if n, _ := fmt.Sscanf(strings.TrimPrefix(version, "v"), "%d.%d.%d", &v[0], &v[1], &v[2]); n < 3 {
		return nil
	}
	if slices.Compare(v[:], minCLIVersion[:]) < 0 {
		return fmt.Errorf("entire %s is too old to capture Devin sessions: update to %d.%d.%d or later",
			version, minCLIVersion[0], minCLIVersion[1], minCLIVersion[2])
	}
	return nil
}

// InstallHooks installs Devin hooks in .devin/hooks.v1.json, replacing any
// outdated Entire hooks, and returns how many events it changed. With force,
// current hooks are rewritten too. Everything else in the file is preserved.
func (a *Agent) InstallHooks(_ bool, force bool) (int, error) {
	if err := checkCLIVersion(os.Getenv("ENTIRE_CLI_VERSION")); err != nil {
		return 0, err
	}
	path, err := hooksFilePath()
	if err != nil {
		return 0, err
	}
	hooks, err := readHooksFile(path)
	if err != nil {
		return 0, err
	}
	windows := useWindowsHooks()
	count := 0
	for _, h := range lifecycleHooks {
		command := hookCommand(h.verb, windows)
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

// UninstallHooks removes Entire hooks from .devin/hooks.v1.json, and the file
// if nothing else is in it. It also removes what was captured and not redacted:
// without hooks, nothing else would. If that is the only record of some work, it
// changes neither and says so.
func (a *Agent) UninstallHooks() error {
	dir, err := sessionsDir()
	if err != nil {
		return err
	}
	if err := removeSavedSessions(dir); err != nil {
		return err
	}
	if err := uninstallHooks(); err != nil {
		return err
	}
	removeEarlierTranscripts(dir)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove captured sessions: %w", err)
	}
	return nil
}

func uninstallHooks() error {
	path, err := hooksFilePath()
	if err != nil {
		return err
	}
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
	if len(hooks) == 0 {
		return os.Remove(path)
	}
	return writeHooksFile(path, hooks)
}

// AreHooksInstalled reports whether every lifecycle hook is installed. Entire
// skips Claude Code's hooks in a Devin session on this answer, so a partial
// install must not count: the missing events would then not be recorded at all.
// Not being able to read the hooks file is an error, which is not the same as no.
//
// PostToolUse may be missing, as in a repository enabled with an earlier version
// of this agent: only sessions that Devin's store does not have need it.
func (a *Agent) AreHooksInstalled() (bool, error) {
	path, err := hooksFilePath()
	if err != nil {
		return false, err
	}
	hooks, err := readHooksFile(path)
	if err != nil {
		return false, err
	}
	all := true
	for _, h := range lifecycleHooks {
		_, installed, err := splitEntireHooks(hooks[h.event])
		if err != nil {
			return false, fmt.Errorf("%s: %s: %w", path, h.event, err)
		}
		if !slices.ContainsFunc(workingHookCommands(h.verb), func(c string) bool { return slices.Contains(installed, c) }) {
			all = all && h.verb == HookNamePostToolUse
		}
	}
	return all, nil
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
	// The file also holds the user's hooks, so replace it whole, keeping its mode.
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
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
