package devin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// The transcript is written in Entire Transcript Format, one line per record,
// with what the format has no place for under a "devin" key. Entire's web app
// recognizes the format by its first line and renders it for any agent; other
// layouts from an agent it does not know come out as an empty checkpoint.

// typeHidden is the type of lines that carry only Devin's metadata.
const typeHidden = "devin"

type transcriptLine struct {
	V          int             `json:"v"`
	Agent      string          `json:"agent"`
	CLIVersion string          `json:"cli_version"`
	Type       string          `json:"type"`
	TS         string          `json:"ts,omitempty"`
	ID         string          `json:"id,omitempty"`
	Content    []contentBlock  `json:"content"`
	Devin      *nativeMetadata `json:"devin,omitempty"`
}

// contentBlock is a user text, assistant text or tool_use block. User text
// blocks carry no type.
type contentBlock struct {
	Type   string          `json:"type,omitempty"`
	ID     string          `json:"id,omitempty"`
	Text   string          `json:"text,omitempty"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Result *toolResult     `json:"result,omitempty"`
}

type toolResult struct {
	Output string `json:"output"`
	Status string `json:"status"`
}

type nativeMetadata struct {
	Role       string       `json:"role"`
	Text       string       `json:"text,omitempty"` // only when not in content
	Synthetic  bool         `json:"synthetic,omitempty"`
	Thinking   string       `json:"thinking,omitempty"`
	Model      string       `json:"model,omitempty"`
	Usage      *recordUsage `json:"usage,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	Failed     bool         `json:"failed,omitempty"`
	Files      []string     `json:"files,omitempty"`
}

// toLines renders each record as one line. Tool results are nested in the call
// that produced them. Records with nothing to show (tool results, synthetic
// messages) get a type readers skip, except on the first line, which must be a
// user or assistant line for the format to be recognized.
func toLines(records []record) []transcriptLine {
	// Results belong to calls in order: the same call ID can occur twice.
	calls := map[string]int{}
	results := map[string][]*toolResult{}
	for _, r := range records {
		for _, call := range r.ToolCalls {
			calls[call.ID]++
		}
		if r.Role == roleTool {
			status := "success"
			if r.Failed {
				status = "error"
			}
			results[r.ToolCallID] = append(results[r.ToolCallID], &toolResult{Output: r.Text, Status: status})
		}
	}

	lines := make([]transcriptLine, 0, len(records))
	for i, r := range records {
		line := transcriptLine{
			V: 1, Agent: AgentName, CLIVersion: "unknown", Type: roleAssistant,
			TS: r.Timestamp, ID: r.ID, Content: []contentBlock{},
			Devin: &nativeMetadata{
				Role: r.Role, Synthetic: r.Synthetic, Thinking: r.Thinking, Model: r.Model,
				Usage: r.Usage, ToolCallID: r.ToolCallID, Failed: r.Failed, Files: r.Files,
			},
		}
		switch {
		case r.Role == roleUser && !r.Synthetic:
			line.Type = roleUser
			if r.Text != "" {
				line.Content = append(line.Content, contentBlock{ID: r.ID, Text: r.Text})
			}
		case r.Role == roleAssistant || r.Role == roleNotice:
			if r.Text != "" {
				line.Content = append(line.Content, contentBlock{Type: "text", Text: r.Text})
			}
			for _, call := range r.ToolCalls {
				result := call.Result
				if left := results[call.ID]; len(left) > 0 {
					result, results[call.ID] = left[0], left[1:]
				}
				line.Content = append(line.Content, contentBlock{
					Type: "tool_use", ID: call.ID, Name: call.Name, Input: call.Input, Result: result,
				})
			}
		case r.Role == roleTool && calls[r.ToolCallID] > 0:
			calls[r.ToolCallID]-- // shown in the call
		default:
			line.Devin.Text = r.Text
		}
		if len(line.Content) == 0 && i > 0 {
			line.Type = typeHidden
		}
		lines = append(lines, line)
	}
	return lines
}

func writeLines(lines []transcriptLine) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, line := range lines {
		if err := enc.Encode(line); err != nil {
			return nil, fmt.Errorf("encode transcript line: %w", err)
		}
	}
	return buf.Bytes(), nil
}

// decodeRecords parses transcript lines. Each returned record sits at its line
// offset; a line that does not parse yields a zero record so offsets hold.
func decodeRecords(data []byte) []record {
	var records []record
	results := map[string][]*toolResult{}
	answered := map[string]int{}
	for raw := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var line transcriptLine
		if err := json.Unmarshal(raw, &line); err != nil || line.Devin == nil {
			records = append(records, record{})
			continue
		}
		n := line.Devin
		r := record{
			ID: line.ID, Timestamp: line.TS, Role: n.Role, Text: n.Text, Synthetic: n.Synthetic,
			Thinking: n.Thinking, Model: n.Model, Usage: n.Usage,
			ToolCallID: n.ToolCallID, Failed: n.Failed, Files: n.Files,
		}
		for _, block := range line.Content {
			if block.Type != "tool_use" {
				r.Text = block.Text
				continue
			}
			r.ToolCalls = append(r.ToolCalls, recordToolCall{ID: block.ID, Name: block.Name, Input: block.Input})
			results[block.ID] = append(results[block.ID], block.Result)
		}
		records = append(records, r)
	}
	for i, r := range records {
		if n := answered[r.ToolCallID]; r.Role == roleTool && n < len(results[r.ToolCallID]) {
			if result := results[r.ToolCallID][n]; result != nil {
				records[i].Text = result.Output
			}
			answered[r.ToolCallID]++
		}
	}
	calls := map[string]int{}
	for _, r := range records {
		for i, call := range r.ToolCalls {
			if n := calls[call.ID]; n >= answered[call.ID] {
				r.ToolCalls[i].Result = results[call.ID][n]
			}
			calls[call.ID]++
		}
	}
	return records
}

// CompactTranscript returns the transcript as plain Entire Transcript Format:
// the same lines without Devin's metadata or the lines that show nothing.
func (a *Agent) CompactTranscript(sessionRef string) (protocol.CompactTranscriptResponse, error) {
	data, err := os.ReadFile(sessionRef)
	if err != nil {
		return protocol.CompactTranscriptResponse{}, err
	}
	compacted, err := compactRecords(decodeRecords(data))
	if err != nil {
		return protocol.CompactTranscriptResponse{}, err
	}
	return protocol.CompactTranscriptResponse{Transcript: base64.StdEncoding.EncodeToString(compacted)}, nil
}

func compactRecords(records []record) ([]byte, error) {
	var visible []transcriptLine
	for _, line := range toLines(records) {
		if len(line.Content) > 0 {
			line.Devin = nil
			visible = append(visible, line)
		}
	}
	return writeLines(visible)
}
