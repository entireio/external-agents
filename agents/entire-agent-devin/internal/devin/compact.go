package devin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

const compactCLIVersion = "unknown"

type compactLine struct {
	V          int    `json:"v"`
	Agent      string `json:"agent"`
	CLIVersion string `json:"cli_version"`
	Type       string `json:"type"`
	TS         string `json:"ts,omitempty"`
	ID         string `json:"id,omitempty"`
	Content    any    `json:"content"`
}

type compactUserTextBlock struct {
	Text string `json:"text"`
}

type compactAssistantTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type compactToolUseBlock struct {
	Type   string             `json:"type"`
	ID     string             `json:"id,omitempty"`
	Name   string             `json:"name"`
	Input  any                `json:"input,omitempty"`
	Result *compactToolResult `json:"result,omitempty"`
}

type compactToolResult struct {
	Output string `json:"output"`
	Status string `json:"status"`
}

// CompactTranscript converts the Devin transcript into Entire Transcript
// Format: user and assistant lines, with each tool result nested in the
// tool_use block that produced it.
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
	results := map[string]*compactToolResult{}
	for _, r := range records {
		if r.Role == roleTool {
			status := "success"
			if r.Failed {
				status = "error"
			}
			results[r.ToolCallID] = &compactToolResult{Output: r.Text, Status: status}
		}
	}

	var buf bytes.Buffer
	for _, r := range records {
		line := compactLine{V: 1, Agent: AgentName, CLIVersion: compactCLIVersion, Type: r.Role, TS: r.Timestamp, ID: r.ID}
		switch r.Role {
		case roleUser:
			if r.Synthetic || r.Text == "" {
				continue
			}
			line.Content = []compactUserTextBlock{{Text: r.Text}}
		case roleAssistant:
			var content []any
			if r.Text != "" {
				content = append(content, compactAssistantTextBlock{Type: "text", Text: r.Text})
			}
			for _, call := range r.ToolCalls {
				content = append(content, compactToolUseBlock{
					Type: "tool_use", ID: call.ID, Name: call.Name,
					Input: decodeRawObject(call.Input), Result: results[call.ID],
				})
			}
			if len(content) == 0 {
				continue
			}
			line.Content = content
		default:
			continue
		}
		if err := writeCompactLine(&buf, line); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// decodeRawObject decodes raw JSON into a generic value for re-marshaling,
// falling back to the raw string when it isn't valid JSON.
func decodeRawObject(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	return value
}

func writeCompactLine(buf *bytes.Buffer, line compactLine) error {
	data, err := json.Marshal(line)
	if err != nil {
		return fmt.Errorf("marshal compact line: %w", err)
	}
	buf.Write(data)
	buf.WriteByte('\n')
	return nil
}
