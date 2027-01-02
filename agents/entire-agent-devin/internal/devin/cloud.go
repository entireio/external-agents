package devin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Devin's cloud has no session store to read, so there the transcript is made from
// what the hooks report: prompts, tool calls, and the last reply of each turn.

const (
	// maxCloudText is how much of one text is kept.
	maxCloudText = 64 << 10
	// Entire refuses a transcript of more than 10 MB, and then saves nothing. Above
	// nearlyFull, no more than a note is kept of a text longer than that note.
	// Above full10MB, only calls that changed a file are kept.
	nearlyFull     = 8 << 20
	nearlyFullText = 200
	full10MB       = 9 << 20
)

// cloudSession matches the IDs of Devin's cloud sessions. Local ones are words.
var cloudSession = regexp.MustCompile(`^devin-[0-9a-f]{32}$`)

// cloudHook is what hooks report in a cloud session.
type cloudHook struct {
	SessionID string `json:"session_id"`
	PromptID  string `json:"prompt_id"` // the same for all hooks of a turn
	Prompt    string `json:"prompt"`    // UserPromptSubmit only

	LastAssistantMessage string `json:"last_assistant_message"` // Stop only

	// PreToolUse and PostToolUse only.
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
}

// parseCloudHook records a hook of a cloud session and returns what it means to
// Entire, which is nothing for a tool call or for a second copy of a hook.
func parseCloudHook(hookName string, hook cloudHook, payload []byte) (*protocol.EventJSON, error) {
	event := &protocol.EventJSON{
		SessionID:  hook.SessionID,
		SessionRef: sessionRefForID(hook.SessionID),
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
	}
	switch hookName {
	case HookNameSessionStart:
		event.Type = eventSessionStart
		return event, nil
	case HookNameSessionEnd:
		event.Type = eventSessionEnd
		return event, nil
	}
	t, err := openCloudTranscript(event.SessionRef)
	if err != nil {
		return nil, err
	}
	defer t.unlock()
	switch hookName {
	case HookNameUserPromptSubmit:
		event.Prompt = promptText(hook.Prompt)
		event.Type, err = t.prompt(hook.PromptID, event.Prompt)
	case HookNamePreToolUse:
		event.Type, err = t.toolStarting(hook.PromptID)
	case HookNamePostToolUse:
		event.Type, err = t.tool(hook, payload)
	case HookNameStop:
		event.Type, err = t.stop(hook.PromptID, hook.LastAssistantMessage)
	}
	if err != nil || event.Type == 0 {
		return nil, err
	}
	return event, nil
}

// cloudTranscript is the transcript of a cloud session. Only one hook has it at a
// time: Devin runs tools side by side.
type cloudTranscript struct {
	path    string
	unlock  func()
	records []record
	known   map[string]bool // the IDs of records
	saved   int             // how many records the transcript has; the rest wait
	size    int             // in bytes, when it was read
}

// waitingPath is where records wait until the turn ends or Entire reads the transcript.
// Entire takes a turn's position in the transcript some time after the hook that starts
// it, so what is in the transcript by then does not count as part of the turn.
func waitingPath(transcript string) string {
	return strings.TrimSuffix(transcript, ".jsonl") + ".waiting"
}

// openCloudTranscript locks and reads the transcript, including waiting records.
func openCloudTranscript(path string) (*cloudTranscript, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create transcript directory: %w", err)
	}
	unlock, err := lockFile(strings.TrimSuffix(path, ".jsonl") + ".lock")
	if err != nil {
		return nil, fmt.Errorf("lock transcript: %w", err)
	}
	t := &cloudTranscript{path: path, unlock: unlock, known: map[string]bool{}}
	for _, file := range []string{path, waitingPath(path)} {
		data, err := os.ReadFile(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			unlock()
			return nil, fmt.Errorf("read transcript: %w", err)
		}
		t.add(decodeRecords(data)...)
		t.size += len(data)
		if file == path {
			t.saved = len(t.records)
		}
	}
	return t, nil
}

// add adds the records that are not there yet.
func (t *cloudTranscript) add(records ...record) {
	for _, r := range records {
		if r.ID == "" || !t.known[r.ID] { // a line without an ID keeps its place
			t.known[r.ID] = true
			t.records = append(t.records, r)
		}
	}
}

// save writes the transcript. Nothing waits after that.
func (t *cloudTranscript) save() error {
	data, err := encodeRecords(t.records)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(t.path, data, 0o600); err != nil {
		return fmt.Errorf("write transcript: %w", err)
	}
	t.saved = len(t.records)
	if err := os.Remove(waitingPath(t.path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove waiting records: %w", err)
	}
	return nil
}

// wait adds records that wait.
func (t *cloudTranscript) wait(records ...record) error {
	t.add(records...)
	data, err := encodeRecords(t.records[t.saved:])
	if err != nil {
		return err
	}
	if err := atomicWriteFile(waitingPath(t.path), data, 0o600); err != nil {
		return fmt.Errorf("write waiting records: %w", err)
	}
	return nil
}

// start begins a turn. What waited until now belongs to the turn before.
func (t *cloudTranscript) start(records ...record) (eventType int, err error) {
	if err := t.save(); err != nil {
		return 0, err
	}
	return eventTurnStart, t.wait(records...)
}

// turnPrefix begins the IDs of a turn's records.
func turnPrefix(promptID string) string {
	return "hook-" + hash(promptID) + "-"
}

// last returns the ID of the last record with this prefix, without the prefix, or ""
// if there is none. Tools do not count: one that runs in the background can report
// after the reply, or in a later turn.
func (t *cloudTranscript) last(prefix string) string {
	for _, r := range slices.Backward(t.records) {
		if name, ok := strings.CutPrefix(r.ID, prefix); ok && len(r.ToolCalls) == 0 && r.Role != roleTool {
			return name
		}
	}
	return ""
}

// ended reports whether the turn's reply is the last thing that was said.
func (t *cloudTranscript) ended(promptID string) bool {
	return strings.HasPrefix(t.last(""), turnPrefix(promptID)+"reply-")
}

// resume starts a turn again. Another hook can send Devin back to work after its reply,
// and Entire links commits only during a turn.
func (t *cloudTranscript) resume(promptID string, records ...record) (eventType int, err error) {
	r := newRecord(promptID, fmt.Sprint("again-", len(t.records)), roleAssistant)
	r.Text = "[Entire] Devin went on working after this reply."
	return t.start(append([]record{r}, records...)...)
}

// prompt starts a turn. If a tool call already did, the prompt only comes late.
func (t *cloudTranscript) prompt(promptID, text string) (eventType int, err error) {
	r := newRecord(promptID, "prompt", roleUser)
	r.Text = t.shorten(text)
	if t.last(turnPrefix(promptID)) == "" {
		return t.start(r)
	}
	return 0, t.wait(r)
}

// toolStarting starts a turn whose prompt was not reported, as Devin's website does
// for the first one. Entire links commits only during a turn, and the tool may commit.
func (t *cloudTranscript) toolStarting(promptID string) (eventType int, err error) {
	if t.ended(promptID) {
		return t.resume(promptID)
	}
	if t.last(turnPrefix(promptID)) != "" {
		return 0, nil
	}
	return t.start(missingPrompt(promptID))
}

func (t *cloudTranscript) tool(hook cloudHook, payload []byte) (eventType int, err error) {
	records := t.toolRecords(hook, payload)
	if t.known[records[0].ID] {
		return 0, nil // a second copy
	}
	if t.size > full10MB && len(records[1].Files) == 0 {
		records = nil
	}
	// A command that Devin starts after its reply resumes the turn in toolStarting, so
	// this one ran in the background.
	if t.ended(hook.PromptID) && hook.ToolName != "exec" {
		return t.resume(hook.PromptID, records...)
	}
	if t.last(turnPrefix(hook.PromptID)) == "" {
		return t.start(append([]record{missingPrompt(hook.PromptID)}, records...)...)
	}
	return 0, t.wait(records...)
}

// stop ends the turn. Devin reports that again, with another reply or after more tool
// calls, if another hook sent it back to work.
func (t *cloudTranscript) stop(promptID, reply string) (eventType int, err error) {
	last := t.last(turnPrefix(promptID))
	if last == "" {
		t.add(missingPrompt(promptID))
	}
	// The hash is of the whole reply: how much of it is kept can differ between copies.
	suffix := "-" + hash(reply)
	if strings.HasPrefix(last, "reply-") && (!t.ended(promptID) || strings.HasSuffix(last, suffix)) {
		return 0, nil // a second copy
	}
	r := newRecord(promptID, fmt.Sprint("reply-", len(t.records), suffix), roleAssistant)
	r.Text = t.shorten(reply)
	t.add(r)
	return eventTurnEnd, t.save()
}

func newRecord(promptID, name, role string) record {
	return record{ID: turnPrefix(promptID) + name, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Role: role}
}

func missingPrompt(promptID string) record {
	r := newRecord(promptID, "start", roleAssistant)
	r.Text = "[Entire] Devin did not report the prompt when this turn started."
	return r
}

// toolRecords are a call and its result. Models may use a call ID again, so the ID
// is made from the whole payload, which is the same in a second copy of the hook.
func (t *cloudTranscript) toolRecords(hook cloudHook, payload []byte) []record {
	call := newRecord(hook.PromptID, "tool-"+hash(string(payload)), roleAssistant)
	call.ToolCalls = []recordToolCall{{ID: call.ID, Name: hook.ToolName, Input: hook.ToolInput}}
	if short := t.shorten(string(hook.ToolInput)); len(short) != len(hook.ToolInput) {
		call.ToolCalls[0].Input = json.RawMessage(`{"note":"[Entire] This input was too long to save."}`)
	}
	result := newRecord(hook.PromptID, "result-"+hash(string(payload)), roleTool)
	result.ToolCallID = call.ID
	var response struct {
		Success *bool  `json:"success"`
		Output  string `json:"output"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(hook.ToolResponse, &response) == nil && response.Success != nil {
		result.Failed = !*response.Success
		result.Text = t.shorten(strings.TrimSpace(response.Output + "\n" + response.Error))
	} else {
		result.Text = t.shorten(string(hook.ToolResponse))
	}
	var input struct {
		FilePath string `json:"file_path"`
	}
	if isFileModificationTool(hook.ToolName) && !result.Failed && json.Unmarshal(hook.ToolInput, &input) == nil && input.FilePath != "" {
		result.Files = []string{input.FilePath}
	}
	return []record{call, result}
}

// shorten cuts a long text after a line. Entire removes secrets later, by their
// shape, and would not recognize half of one.
func (t *cloudTranscript) shorten(text string) string {
	limit := maxCloudText
	if t.size > nearlyFull {
		limit = nearlyFullText
	}
	if len(text) <= limit {
		return text
	}
	kept := text[:strings.LastIndexByte(text[:limit], '\n')+1]
	if key := strings.LastIndex(kept, "-----BEGIN "); key >= 0 && !strings.Contains(kept[key:], "-----END ") {
		kept = kept[:key]
	}
	return fmt.Sprintf("%s[Entire] %d more bytes were not saved.", kept, len(text)-len(kept))
}

// saveWaiting adds waiting records to the transcript before Entire reads it.
func saveWaiting(path string) error {
	if _, err := os.Stat(waitingPath(path)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	t, err := openCloudTranscript(path)
	if err != nil {
		return err
	}
	defer t.unlock()
	return t.save()
}
