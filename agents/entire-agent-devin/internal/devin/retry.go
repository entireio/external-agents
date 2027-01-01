package devin

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// A prompt hook can die, or run while the store is inaccessible. Only retry
// the first write of a local turn when the store and a live tool hook agree.
// Never search backwards for a plausible prompt across missing messages.
func retryToolPrompt(event *protocol.EventJSON, raw hookPayload, prev *turn, knownPrompt bool, history turnHistory) bool {
	if prev == nil || raw.PromptID == "" || raw.ToolUseID == "" || (raw.ToolName != ToolWrite && raw.ToolName != ToolEdit) {
		return false
	}
	ref := event.SessionRef
	if prev.Open {
		if prev.Settled || prev.Ended != "" || prev.PromptID != raw.PromptID || prev.Prompt == "" || prev.PromptMessage != "" {
			return false
		}
	} else if knownPrompt || prev.PromptID == "" || prev.EndID != prev.PromptID || prev.PromptID == raw.PromptID {
		return false
	}
	existing, known, err := knownRecords(ref)
	fromHooks, fromStore := recordSources(existing)
	if err != nil || !known || fromHooks || !fromStore {
		return false
	}
	s, err := loadSession(raw.SessionID)
	if err != nil || s.cutAt != "" {
		return false
	}
	user, ok := verifiedFirstWrite(raw, s.records, existing)
	if !ok {
		return false
	}
	// A prompt that reached the CLI must not start a second turn.
	if prev.Open {
		if !prev.isPrompt(user) {
			return false
		}
		next := *prev
		next.Settled = true
		next.LeftPrompt = user.ID
		if writeTurn(ref, next) == nil {
			*prev = next
		}
		return false
	}
	next := turn{
		Recent:   history.displaced(prev),
		Started:  user.Created.UTC().Format(time.RFC3339Nano),
		PromptID: raw.PromptID, Prompt: hashPrompt(user.Text),
		Open: true, Settled: true, LeftPrompt: user.ID,
	}
	if writeTurn(ref, next) != nil {
		return false
	}
	_ = os.Remove(sibling(ref, closedExt))
	event.Type, event.Prompt, event.Model = eventTurnStart, user.Text, s.model
	return true
}

// The known transcript must end immediately before one real user message,
// one matching local edit, and its successful result. Reject ambiguous IDs,
// changes outside the worktree, delayed events and intervening messages.
func verifiedFirstWrite(raw hookPayload, all, existing []record) (record, bool) {
	// Entire's own notices have no corresponding store message. Keep
	// withheld message IDs in the boundary check, but skip trailing notices.
	last := len(existing) - 1
	for last >= 0 && existing[last].Role == roleNotice {
		last--
	}
	if len(all) < 4 || last < 0 || existing[last].ID != all[len(all)-4].ID {
		return record{}, false
	}
	i := len(all) - 3
	seen := idSet(existing)
	for _, r := range all[:i] {
		if !seen[r.ID] || r.ToolCallID == raw.ToolUseID {
			return record{}, false
		}
		for _, c := range r.ToolCalls {
			if c.ID == raw.ToolUseID {
				return record{}, false
			}
		}
	}
	for _, r := range all[i:] {
		if r.ID == "" || seen[r.ID] || r.Created.IsZero() || time.Since(r.Created).Abs() > promptDelay {
			return record{}, false
		}
		seen[r.ID] = true
	}
	user, action, result := all[i], all[i+1], all[i+2]
	if user.Role != roleUser || user.Synthetic || user.Text == "" || action.Role != roleAssistant || len(action.ToolCalls) != 1 ||
		result.Role != roleTool || result.ToolCallID != raw.ToolUseID || result.Failed || result.subagent != "" ||
		action.Created.Before(user.Created) || result.Created.Before(action.Created) {
		return record{}, false
	}
	call := action.ToolCalls[0]
	output, failed := toolOutput(raw.ToolResponse)
	if failed || result.Text != output || call.ID != raw.ToolUseID || call.Name != raw.ToolName {
		return record{}, false
	}
	var a, b bytes.Buffer
	if json.Compact(&a, call.Input) != nil || json.Compact(&b, raw.ToolInput) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
		return record{}, false
	}
	root, err := filepath.EvalSymlinks(protocol.RepoRoot())
	if err != nil || !filepath.IsAbs(call.filePath()) {
		return record{}, false
	}
	dest, err := filepath.EvalSymlinks(call.filePath())
	if err != nil {
		return record{}, false
	}
	rel, err := filepath.Rel(root, dest)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return record{}, false
	}
	return user, true
}
