package devin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Capture without Devin's session store
//
// A cloud session has no local store that anyone has documented, so what its
// hooks report is all there is: prompts, tool calls, and the last reply of each
// turn. Each event is noted in a file as it happens. If the store turns out to
// have the session, it is used and the notes are dropped, because it has more.
// Otherwise the transcript is made from the notes, and every turn says so.
//
// The transcript is then the only record of the session. It is only added to, and
// loses a turn only once checkpoints have it or it is a day old (see cleanup.go).
//
// See AGENT.md for the observed cloud hook ordering and payloads.

// eventsExt holds the noted events, one JSON object per line. Like the
// transcript it is unredacted. It is removed once the transcript has them.
const eventsExt = ".events"

// maxEventText is how much of one text of an event is kept.
const maxEventText = 256 << 10

// repeatWindow is how close together two equal events must be to count as one
// event reported by two copies of the hook, if Devin did not say which tool call
// it is about. An agent may well run the same command twice.
const repeatWindow = 2 * time.Second

const (
	eventPrompt     = "prompt"
	eventLatePrompt = "late-prompt"
	eventTool       = "tool"
	eventReply      = "reply"
	eventBroken     = "broken"
	// eventNoPrompt starts a turn whose prompt was not reported.
	eventNoPrompt = "no-prompt"
)

type hookEvent struct {
	Time     time.Time       `json:"time"`
	Kind     string          `json:"kind"`
	PromptID string          `json:"prompt_id,omitempty"`
	Hash     string          `json:"hash"` // of the payload
	Text     string          `json:"text,omitempty"`
	Tool     string          `json:"tool,omitempty"`
	CallID   string          `json:"call_id,omitempty"` // Devin's ID for the tool call
	Input    json.RawMessage `json:"input,omitempty"`
	Failed   bool            `json:"failed,omitempty"`
}

// noteEvent notes a hook event, unless Devin's store has the session. Once one
// event is noted the next ones are too: the store may only have been late, and
// what is right is decided when the transcript is written. A transcript that was
// made from hooks goes on that way.
func noteEvent(sessionRef, kind string, raw hookPayload, payload []byte) error {
	path := sibling(sessionRef, eventsExt)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to write to %s: not a regular file", path)
		}
	} else if stored, err := sessionIsStored(sessionIDFromRef(sessionRef)); (stored || err != nil) && !madeFromHooks(sessionRef) {
		return err
	}
	sum := sha256.Sum256(payload)
	e := hookEvent{Time: time.Now().UTC(), Kind: kind, PromptID: raw.PromptID, Hash: hex.EncodeToString(sum[:8])}
	if e.PromptID == "" {
		if t := readTurn(sessionRef); t != nil {
			e.PromptID = t.Started
		}
	}
	switch kind {
	case eventPrompt, eventLatePrompt:
		e.Text = raw.Prompt
	case eventReply:
		e.Text = raw.LastAssistantMessage
	case eventTool:
		e.Tool, e.CallID, e.Input = raw.ToolName, raw.ToolUseID, raw.ToolInput
		e.Text, e.Failed = toolOutput(raw.ToolResponse)
		if len(e.Input) > maxEventText {
			e.Input = shortenInput(e.Input, maxEventText)
		}
	}
	e.Text = shortenText(e.Text, maxEventText)
	line, err := marshalJSON(e)
	if err != nil {
		return err
	}
	// One write, so that tools running side by side do not mix their lines. It
	// starts a line, in case the last one was cut short by a crash.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(slices.Concat([]byte{'\n'}, line, []byte{'\n'}))
	return errors.Join(err, f.Close())
}

// toolOutput reads a tool_response, documented as an object with success, output
// and error. Anything else is kept as it is, without images.
func toolOutput(raw json.RawMessage) (output string, failed bool) {
	raw = withoutImages(raw)
	var response struct {
		Success *bool   `json:"success"`
		Output  *string `json:"output"`
		Error   *string `json:"error"`
	}
	if json.Unmarshal(raw, &response) == nil && (response.Success != nil || response.Output != nil || response.Error != nil) {
		failed = response.Success != nil && !*response.Success
		if response.Output != nil {
			output = *response.Output
		}
		if response.Error != nil && *response.Error != "" {
			output = strings.TrimPrefix(output+"\n"+*response.Error, "\n")
		}
		return output, failed
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, false
	}
	return string(raw), false
}

// minImageData is the length from which base64 counts as a file's content. Keys
// and signatures are shorter.
const minImageData = 4096

var (
	base64Text = regexp.MustCompile(`^[A-Za-z0-9+/_\-\s]+=*\s*$`)
	dataURL    = regexp.MustCompile(`(data:[A-Za-z0-9.+/-]+;base64,)[A-Za-z0-9+/_-]+=*`)
)

// withoutImages replaces images, and other files in base64, by a note. How Devin
// reports an image is not documented, so they are found by their content.
func withoutImages(raw json.RawMessage) json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw
	}
	changed := false
	note := func(n int) string {
		changed = true
		return fmt.Sprintf("[%d bytes of image or file data left out by Entire]", n)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for name := range v {
				v[name] = walk(v[name])
			}
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		case string:
			// A long word is not enough: it takes the variety of real data.
			if len(v) >= minImageData && len(strings.Fields(v)) <= len(v)/60+1 && base64Text.MatchString(v) && strings.ContainsAny(v, "0123456789") {
				return note(len(v))
			}
			return dataURL.ReplaceAllStringFunc(v, func(url string) string {
				head, data, _ := strings.Cut(url, ",")
				return head + "," + note(len(data))
			})
		}
		return v
	}
	value = walk(value)
	if !changed {
		return raw
	}
	data, err := marshalJSON(value)
	if err != nil {
		return raw
	}
	return data
}

// readEvents returns the noted events in order, each once.
func readEvents(sessionRef string) ([]hookEvent, error) {
	path := sibling(sessionRef, eventsExt)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read %s: not a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var events []hookEvent
	last := map[string]time.Time{} // when a tool call was last reported
	reported := map[string]bool{}  // prompts and replies by turn, tool calls by ID and payload
	var before hookEvent           // the last prompt or reply
	for line := range bytes.Lines(data) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var e hookEvent
		if json.Unmarshal(line, &e) != nil {
			events = append(events, hookEvent{Kind: eventBroken, Hash: hashText(string(line))})
			continue
		}
		if e.CallID != "" {
			// The payload counts too, in case a model uses an ID again.
			if key := e.CallID + e.Hash; !reported[key] {
				events = append(events, e)
				reported[key] = true
			}
			continue
		}
		if e.Kind == eventTool {
			seen, repeated := last[e.Hash]
			last[e.Hash] = e.Time
			if repeated && e.Time.Sub(seen).Abs() < repeatWindow {
				continue
			}
			events = append(events, e)
			continue
		}
		// A turn has a prompt and a last reply once. If Devin did not name the
		// turn, both copies of the hook gave it a name of their own.
		key := e.Kind + e.Hash + e.PromptID
		copied := e.Kind == before.Kind && e.Hash == before.Hash && e.Time.Sub(before.Time).Abs() < repeatWindow
		before = e
		if !copied && !reported[key] {
			events = append(events, e)
		}
		reported[key] = true
	}
	return events, nil
}

// madeFromHooks is called for every tool call, so it decodes no other transcripts.
func madeFromHooks(sessionRef string) bool {
	return slices.ContainsFunc([]string{transcriptExt, indexExt}, func(ext string) bool {
		data, err := os.ReadFile(sibling(sessionRef, ext))
		if err != nil {
			return false
		}
		if !bytes.Contains(data, []byte(`"hook_turn"`)) && !bytes.Contains(data, []byte(`"hook-`)) && !bytes.Contains(data, []byte(`"entire-notice-hook`)) {
			return false
		}
		return slices.ContainsFunc(decodeRecords(data), isHookRecord)
	})
}

var hookNoticePrefix = notice("hooks-", "").ID

const hookRecordPrefix = "hook-"
const promptPrefix = hookRecordPrefix + eventPrompt + "-"
const latePromptPrefix = hookRecordPrefix + eventLatePrompt + "-"

// Older transcripts have the turn key only in the per-turn notice.
// Recover it once on read so all consumers can use the same metadata.
func restoreLegacyTurns(records []record) {
	var key string
	for i := range records {
		r := &records[i]
		if r.HookTurn != "" {
			key = r.HookTurn
			continue
		}
		if id, ok := strings.CutPrefix(r.ID, hookNoticePrefix); ok {
			if _, err := hex.DecodeString(id); err != nil || len(id) != len(hashText("")) {
				continue
			}
			key, r.HookTurn = id, id
			// Ordinary prompts precede their notice.
			if i > 0 && strings.HasPrefix(records[i-1].ID, promptPrefix) {
				records[i-1].HookTurn = key
			}
		} else if id, ok := strings.CutPrefix(r.ID, latePromptPrefix); ok {
			r.HookTurn = id
		} else if strings.HasPrefix(r.ID, hookRecordPrefix) {
			r.HookTurn = key
		}
	}
}

// A cleared index retains IDs but no longer records the original role.
func (r record) isHookPrompt() bool {
	if r.Role == roleCleared {
		return strings.HasPrefix(r.ID, promptPrefix) || strings.HasPrefix(r.ID, latePromptPrefix)
	}
	return r.Role == roleUser
}

func isHookRecord(r record) bool {
	return r.HookTurn != "" || strings.HasPrefix(r.ID, hookRecordPrefix)
}

// recordID names the record of an event. onFile has what is already in the
// transcript, and used the IDs given out in this run. An event that is on file
// gets the same ID again. A tool call that merely looks the same gets another.
func (e hookEvent) recordID(onFile map[string]record, used map[string]bool) string {
	if e.Kind == eventLatePrompt {
		return latePromptPrefix + hashText(e.PromptID)
	}
	if e.CallID != "" {
		return hookRecordPrefix + e.Kind + "-" + hashText(e.CallID+"\x00"+e.Hash)
	}
	base := hookRecordPrefix + e.Kind + "-" + hashText(e.PromptID+"\x00"+e.Hash)
	for n := 1; ; n++ {
		id := base
		if n > 1 {
			id = fmt.Sprintf("%s-%d", base, n)
		}
		if used[id] {
			continue
		}
		if r, ok := onFile[id]; ok && e.Kind == eventTool {
			at, err := time.Parse(time.RFC3339Nano, r.Timestamp)
			if err != nil || e.Time.Sub(at).Abs() >= repeatWindow {
				continue
			}
		}
		used[id] = true
		return id
	}
}

// recordsFromEvents turns events into transcript records.
func recordsFromEvents(events []hookEvent, onFile map[string]record) []record {
	var records []record
	used := map[string]bool{}
	marked := map[string]bool{}
	for _, e := range events {
		first := len(records)
		key := hashText(e.PromptID)
		id := e.recordID(onFile, used)
		at := e.Time.Format(time.RFC3339Nano)
		mark := func() {
			if !marked[e.PromptID] {
				marked[e.PromptID] = true
				records = append(records, notice("hooks-"+key,
					"This turn is incomplete: Devin's session database was not available, so it was recorded from Devin's hooks. What Devin wrote before its last reply, its thinking, the model and the token counts are missing. If no tool calls are shown, the PostToolUse hook may not have been installed: `entire enable --agent devin` adds it."))
			}
		}
		switch e.Kind {
		case eventPrompt, eventLatePrompt:
			records = append(records, record{ID: id, Timestamp: at, Role: roleUser, Text: e.Text})
			mark()
		case eventNoPrompt:
			records = append(records, notice(id, "This turn's prompt was not reported when it started. If Devin reported it later, it follows below."))
			mark()
		case eventTool:
			// Only a start or Stop can mark a turn. A tool may have
			// been logged without ever acquiring the session lock.
			result := record{ID: id + "-result", Timestamp: at, Role: roleTool, ToolCallID: id, Text: e.Text, Failed: e.Failed}
			if path := changedFile(e); path != "" {
				result.Files = []string{path}
			}
			records = append(records,
				record{ID: id, Timestamp: at, Role: roleAssistant, ToolCalls: []recordToolCall{{ID: id, Name: e.Tool, Input: e.Input}}}, result)
		case eventReply:
			mark()
			if e.Text != "" {
				records = append(records, record{ID: id, Timestamp: at, Role: roleAssistant, Text: e.Text})
			}
		case eventBroken:
			records = append(records, notice(id, "Incomplete: one event here could not be read."))
		}
		for i := first; i < len(records); i++ {
			records[i].HookTurn = key
		}
	}
	return records
}

func changedFile(e hookEvent) string {
	var input struct {
		FilePath string `json:"file_path"`
	}
	if e.Failed || !isFileModificationTool(e.Tool) || json.Unmarshal(e.Input, &input) != nil {
		return ""
	}
	return input.FilePath
}

// newRecords returns the records of events that are not in existing yet.
func newRecords(existing []record, events []hookEvent) []record {
	onFile := make(map[string]record, len(existing))
	for _, r := range existing {
		onFile[r.ID] = r
	}
	return slices.DeleteFunc(recordsFromEvents(events, onFile), func(r record) bool {
		_, ok := onFile[r.ID]
		return ok
	})
}

// writeFromEvents brings the transcript up to date from the noted events, and
// removes them.
func writeFromEvents(sessionRef string, existing []record, events []hookEvent) error {
	records := slices.Concat(existing, newRecords(existing, events))
	if err := writeRecords(sessionRef, records); err != nil {
		return err
	}
	// The transcript and its index now identify these turns. Cloud
	// sessions may never send SessionEnd, so don't accumulate claims.
	for _, e := range events {
		if e.PromptID != "" && (e.Kind == eventPrompt || e.Kind == eventReply || e.Kind == eventNoPrompt) {
			_ = os.Remove(claimPath(sessionRef, e.PromptID))
		}
	}
	if err := dropEvents(sessionRef, records); err != nil {
		return err
	}
	clearProblem(sessionRef)
	return nil
}

// dropEvents removes the noted events if records, now in the transcript, have all
// of them. A hook that gave up waiting for the lock may have added one since.
func dropEvents(sessionRef string, records []record) error {
	events, err := readEvents(sessionRef)
	if err != nil || len(events) == 0 || len(newRecords(records, events)) > 0 {
		return err
	}
	// Without a prompt ID, only this shows that a second copy of the prompt's hook
	// is one.
	if last := events[len(events)-1]; last.Kind == eventPrompt && time.Since(last.Time).Abs() <= repeatWindow {
		return nil
	}
	return removeIfPresent(sibling(sessionRef, eventsExt))
}

// Duplicate hooks can arrive after SessionEnd removed the claims. Compare
// the exact event, since a different payload may still carry new content.
func duplicateEvent(records []record, hookName string, raw hookPayload, input []byte) bool {
	e := hookEvent{Kind: eventReply, PromptID: raw.PromptID, Hash: hashText(string(input))}
	if hookName == HookNamePostToolUse {
		e.Kind, e.CallID = eventTool, raw.ToolUseID
	}
	id := e.recordID(nil, map[string]bool{})
	return slices.ContainsFunc(records, func(r record) bool { return r.ID == id })
}
