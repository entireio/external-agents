// Package devin implements the Entire external agent protocol for Devin CLI
// ("Devin for Terminal", Cognition). Devin uses Claude Code-format lifecycle
// hooks installed in .devin/hooks.v1.json and keeps live sessions in SQLite,
// from which this agent builds its own JSONL transcript. See AGENT.md for the
// verified behavior this integration is built on.
package devin

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// AgentName is the Entire registry name (derived from entire-agent-devin).
const AgentName = "devin"

// AgentType is the display name stored in checkpoint metadata.
const AgentType = "Devin"

// Agent implements the external agent protocol for Devin CLI.
type Agent struct{}

// New creates a new Devin agent instance.
func New() *Agent {
	return &Agent{}
}

// Info returns agent metadata and declared capabilities.
func (a *Agent) Info() protocol.InfoResponse {
	return protocol.InfoResponse{
		ProtocolVersion: protocol.ProtocolVersion,
		Name:            AgentName,
		Type:            AgentType,
		Description:     "Devin CLI - Cognition's terminal coding agent",
		IsPreview:       true,
		ProtectedDirs:   []string{".devin"},
		HookNames: []string{
			HookNameSessionStart,
			HookNameSessionEnd,
			HookNameStop,
			HookNameUserPromptSubmit,
			HookNamePreToolUse,
			HookNamePostToolUse,
		},
		OversizedToolNoticeHooks: []string{HookNamePostToolUse},
		CaptureDataDir:           transcriptSubdir,
		Capabilities: protocol.DeclaredCapabilities{
			Hooks:              true,
			TranscriptAnalyzer: true,
			TranscriptPreparer: true,
			TokenCalculator:    true,
			CompactTranscript:  true,
			UsesTerminal:       true,
		},
	}
}

// Detect reports whether Devin CLI is usable in the current environment.
func (a *Agent) Detect() protocol.DetectResponse {
	if _, err := exec.LookPath("devin"); err == nil {
		return protocol.DetectResponse{Present: true}
	}
	if _, err := os.Stat(filepath.Join(protocol.RepoRoot(), ".devin")); err == nil {
		return protocol.DetectResponse{Present: true}
	}
	return protocol.DetectResponse{Present: false}
}

// GetSessionID extracts the session ID from hook input.
func (a *Agent) GetSessionID(input *protocol.HookInputJSON) string {
	if input == nil {
		return ""
	}
	return input.SessionID
}

// FormatResumeCommand returns the command to resume a Devin session.
func (a *Agent) FormatResumeCommand(sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return "devin -c"
	}
	if strings.HasPrefix(sessionID, "-") {
		return "devin --resume=" + shellQuote(sessionID) // -r would read it as a flag
	}
	return "devin -r " + shellQuote(sessionID)
}

// ReadSession reads a session from its Entire-owned transcript.
func (a *Agent) ReadSession(input *protocol.HookInputJSON) (protocol.AgentSessionJSON, error) {
	if input == nil || input.SessionRef == "" {
		return protocol.AgentSessionJSON{}, errors.New("session reference (transcript path) is required")
	}

	data, err := os.ReadFile(input.SessionRef)
	if err != nil {
		return protocol.AgentSessionJSON{}, fmt.Errorf("failed to read transcript: %w", err)
	}

	return protocol.AgentSessionJSON{
		SessionID:     input.SessionID,
		AgentName:     AgentName,
		RepoPath:      protocol.RepoRoot(),
		SessionRef:    input.SessionRef,
		NativeData:    data,
		ModifiedFiles: modifiedFiles(decodeRecords(data)),
		NewFiles:      []string{},
		DeletedFiles:  []string{},
	}, nil
}

// WriteSession restores a session's transcript.
//
// Limitation (see AGENT.md): Devin resumes conversations from its SQLite
// store, not this file, so restoring the transcript preserves it for
// explain/analysis but does not rewrite Devin's own conversation memory.
func (a *Agent) WriteSession(session protocol.AgentSessionJSON) error {
	if session.AgentName != "" && session.AgentName != AgentName {
		return fmt.Errorf("session belongs to agent %q, not %q", session.AgentName, AgentName)
	}
	if session.SessionRef == "" {
		return errors.New("session reference (transcript path) is required")
	}
	if len(bytes.TrimSpace(session.NativeData)) == 0 {
		return errors.New("session has no native data to write")
	}

	dir, err := a.GetSessionDir(protocol.RepoRoot())
	if err != nil {
		return err
	}
	if filepath.Clean(filepath.Dir(session.SessionRef)) != filepath.Clean(dir) {
		return fmt.Errorf("refusing to write a transcript outside %s", dir)
	}
	if err := prepareSessionDir(session.SessionRef); err != nil {
		return err
	}
	unlock, _ := lockSession(session.SessionRef, lockWait)
	defer unlock()
	data, err := keepFromHooks(session.SessionRef, session.NativeData)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(session.SessionRef, data, 0o600); err != nil {
		return fmt.Errorf("failed to write transcript: %w", err)
	}
	return atomicWriteFile(sibling(session.SessionRef, restoredExt), nil, 0o600)
}

// keepFromHooks adds to a restored transcript what it lacks of a session that was
// recorded from hooks here. Nothing else has it.
func keepFromHooks(sessionRef string, restored []byte) ([]byte, error) {
	existing, _, err := knownRecords(sessionRef)
	if err != nil || !onlyFromHooks(sessionRef, existing) {
		return restored, err
	}
	records := decodeRecords(restored)
	has := idSet(records)
	missing := slices.DeleteFunc(existing, func(r record) bool { return has[r.ID] })
	if !hasContent(missing) {
		return restored, nil
	}
	return encodeRecords(slices.Concat(records, missing))
}

// ReadTranscript reads the raw transcript bytes for a session.
func (a *Agent) ReadTranscript(sessionRef string) ([]byte, error) {
	data, err := os.ReadFile(sessionRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}
	return data, nil
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// shellQuote quotes s for sh unless it is plainly safe.
func shellQuote(s string) string {
	if plainShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
