package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

const (
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"
)

// record is one line of the Entire-owned Devin transcript: a single user,
// assistant or tool message read from Devin's session store.
//
// Entire scopes checkpoints by line offset, so a record keeps its line for the
// life of the file: records are identified by Devin's message_id, updated in
// place, and otherwise only appended (see mergeRecords).
type record struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp,omitempty"`
	Role      string `json:"role"`
	Text      string `json:"text,omitempty"`
	// Synthetic marks user-role messages the user did not type, such as
	// compaction summaries.
	Synthetic bool             `json:"synthetic,omitempty"`
	Thinking  string           `json:"thinking,omitempty"`
	Model     string           `json:"model,omitempty"`
	ToolCalls []recordToolCall `json:"tool_calls,omitempty"`
	Usage     *recordUsage     `json:"usage,omitempty"`

	// Tool results only.
	ToolCallID string   `json:"tool_call_id,omitempty"`
	Failed     bool     `json:"failed,omitempty"`
	Files      []string `json:"files,omitempty"`
}

type recordToolCall struct {
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
}

// recordUsage is one model call's token usage. InputTokens excludes cache
// reads, matching both Devin's metrics and Entire's accounting.
type recordUsage struct {
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CacheReadTokens     int `json:"cache_read_tokens"`
	CacheCreationTokens int `json:"cache_creation_tokens"`
}

// decodeRecords parses transcript lines. Each returned record sits at its line
// offset; a line that does not parse yields a zero record so offsets hold.
func decodeRecords(data []byte) []record {
	var records []record
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			r = record{}
		}
		records = append(records, r)
	}
	return records
}

func encodeRecords(records []record) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			return nil, fmt.Errorf("encode transcript record: %w", err)
		}
	}
	return buf.Bytes(), nil
}

// mergeRecords folds the session's current messages into the records already
// on disk. Known messages are updated in place and new ones appended, so
// messages Devin drops from its active chain (compaction, revert) stay in the
// transcript and no existing line moves.
func mergeRecords(existing, current []record) []record {
	merged := append([]record(nil), existing...)
	index := make(map[string]int, len(merged))
	for i, r := range merged {
		if r.ID != "" {
			index[r.ID] = i
		}
	}
	for _, r := range current {
		if i, ok := index[r.ID]; ok {
			merged[i] = r
			continue
		}
		index[r.ID] = len(merged)
		merged = append(merged, r)
	}
	return merged
}

func readRecords(path string) ([]record, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transcript: %w", err)
	}
	return decodeRecords(data), nil
}

func recordsFrom(records []record, offset int) []record {
	return records[min(max(offset, 0), len(records)):]
}

// PrepareTranscript brings the transcript at sessionRef up to date with
// Devin's session store.
//
// A session absent from the store leaves an existing transcript alone: it was
// restored from a checkpoint made elsewhere. Any other failure is returned so
// the caller does not mistake an old transcript for a current one. When there
// is no transcript at all, an empty one is left behind because Entire needs
// the file to exist before it saves the turn's code changes.
func (a *Agent) PrepareTranscript(sessionRef string) error {
	if strings.TrimSpace(sessionRef) == "" {
		return errors.New("session_ref is required")
	}
	err := syncTranscript(sessionRef)
	if err == nil {
		return nil
	}
	_, statErr := os.Stat(sessionRef)
	if statErr == nil {
		if errors.Is(err, errSessionNotFound) {
			return nil
		}
		return err
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return errors.Join(err, statErr)
	}
	if mkErr := os.MkdirAll(filepath.Dir(sessionRef), 0o750); mkErr != nil {
		return errors.Join(err, mkErr)
	}
	return errors.Join(err, atomicWriteFile(sessionRef, nil, 0o600))
}

func syncTranscript(sessionRef string) error {
	sessionID := strings.TrimSuffix(filepath.Base(sessionRef), filepath.Ext(sessionRef))
	current, err := loadSessionRecords(sessionID)
	if err != nil {
		return err
	}
	existing, err := readRecords(sessionRef)
	if err != nil {
		return err
	}
	data, err := encodeRecords(mergeRecords(existing, current))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(sessionRef), 0o750); err != nil {
		return fmt.Errorf("create transcript directory: %w", err)
	}
	return atomicWriteFile(sessionRef, data, 0o600)
}

// GetTranscriptPosition returns the number of records in the transcript.
func (a *Agent) GetTranscriptPosition(path string) (int, error) {
	records, err := readRecords(path)
	return len(records), err
}

// ExtractModifiedFiles returns files changed by records from offset on, and
// the transcript's current position.
func (a *Agent) ExtractModifiedFiles(path string, offset int) ([]string, int, error) {
	records, err := readRecords(path)
	if err != nil {
		return nil, 0, err
	}
	return modifiedFiles(recordsFrom(records, offset)), len(records), nil
}

// modifiedFiles collects changed paths in first-seen order. Devin lists the
// files a tool touched on its result; a write whose result is missing (an
// interrupted turn) falls back to the path it was called with.
func modifiedFiles(records []record) []string {
	files := []string{}
	seen := map[string]bool{}
	add := func(path string) {
		if path != "" && !seen[path] {
			seen[path] = true
			files = append(files, path)
		}
	}
	answered := map[string]bool{}
	for _, r := range records {
		if r.Role == roleTool {
			answered[r.ToolCallID] = true
		}
	}
	for _, r := range records {
		for _, path := range r.Files {
			add(path)
		}
		for _, call := range r.ToolCalls {
			if answered[call.ID] || !isFileModificationTool(call.Name) {
				continue
			}
			var input struct {
				FilePath string `json:"file_path"`
			}
			if json.Unmarshal(call.Input, &input) == nil {
				add(input.FilePath)
			}
		}
	}
	return files
}

// ExtractPrompts returns the prompts the user typed from offset on.
func (a *Agent) ExtractPrompts(sessionRef string, offset int) ([]string, error) {
	records, err := readRecords(sessionRef)
	if err != nil {
		return nil, err
	}
	prompts := []string{}
	for _, r := range recordsFrom(records, offset) {
		if r.Role == roleUser && !r.Synthetic && r.Text != "" {
			prompts = append(prompts, r.Text)
		}
	}
	return prompts, nil
}

// ExtractSummary reports that Devin transcripts carry no native summary.
func (a *Agent) ExtractSummary(_ string) (string, bool, error) {
	return "", false, nil
}

// CalculateTokens sums the usage of model calls recorded from offset on.
func (a *Agent) CalculateTokens(data []byte, offset int) (protocol.TokenUsageResponse, error) {
	var usage protocol.TokenUsageResponse
	for _, r := range recordsFrom(decodeRecords(data), offset) {
		if r.Usage == nil {
			continue
		}
		usage.InputTokens += r.Usage.InputTokens
		usage.OutputTokens += r.Usage.OutputTokens
		usage.CacheReadTokens += r.Usage.CacheReadTokens
		usage.CacheCreationTokens += r.Usage.CacheCreationTokens
		usage.APICallCount++
	}
	return usage, nil
}

// ChunkTranscript splits content into chunks of at most maxSize bytes,
// breaking after a line where one ends inside the chunk.
func (a *Agent) ChunkTranscript(content []byte, maxSize int) ([][]byte, error) {
	if maxSize <= 0 {
		return nil, fmt.Errorf("max-size must be positive, got %d", maxSize)
	}
	chunks := [][]byte{}
	for len(content) > maxSize {
		end := maxSize
		if i := bytes.LastIndexByte(content[:maxSize], '\n'); i >= 0 {
			end = i + 1
		}
		chunks = append(chunks, content[:end])
		content = content[end:]
	}
	return append(chunks, content), nil
}

// ReassembleTranscript is the inverse of ChunkTranscript.
func (a *Agent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	if len(chunks) == 0 {
		return nil, errors.New("no chunks to reassemble")
	}
	return bytes.Join(chunks, nil), nil
}
