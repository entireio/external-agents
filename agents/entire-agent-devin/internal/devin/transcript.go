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

// record is a single user, assistant or tool message read from Devin's session
// store, and one line of the Entire-owned Devin transcript (see format.go for
// how it is written).
//
// Entire scopes checkpoints by line offset, so a record keeps its line for the
// life of the file: records are identified by Devin's message_id, updated in
// place, and otherwise only appended (see mergeRecords).
type record struct {
	ID        string
	Timestamp string
	Role      string
	Text      string
	// Synthetic marks user-role messages the user did not type, such as
	// compaction summaries.
	Synthetic bool
	Thinking  string
	Model     string
	ToolCalls []recordToolCall
	Usage     *recordUsage

	// Tool results only.
	ToolCallID string
	Failed     bool
	Files      []string
}

type recordToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
	// Result is set only when the call's tool message is not among the decoded
	// lines, as when a commit made by the call splits the transcript.
	Result *toolResult
}

// recordUsage is one model call's token usage. InputTokens excludes cache
// reads, matching both Devin's metrics and Entire's accounting.
type recordUsage struct {
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CacheReadTokens     int `json:"cache_read_tokens"`
	CacheCreationTokens int `json:"cache_creation_tokens"`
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
	if cloudSession.MatchString(strings.TrimSuffix(filepath.Base(sessionRef), ".jsonl")) {
		return saveWaiting(sessionRef)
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
	return syncRecords(sessionRef, func(current []record) []record { return current })
}

// syncBeforeTurn records everything before the turn that is starting. Devin may
// already have stored that turn's prompt, possibly expanded (an @-file or slash
// command) and followed by synthetic messages, so it is recognized as the last
// typed message without a reply rather than by its text.
func syncBeforeTurn(sessionRef string) error {
	return syncRecords(sessionRef, func(current []record) []record {
		for i := len(current) - 1; i >= 0 && current[i].Role == roleUser; i-- {
			if !current[i].Synthetic {
				return current[:i]
			}
		}
		return current
	})
}

func syncRecords(sessionRef string, limit func([]record) []record) error {
	sessionID := strings.TrimSuffix(filepath.Base(sessionRef), filepath.Ext(sessionRef))
	current, err := loadSessionRecords(sessionID)
	if err != nil {
		return err
	}
	existing, err := readRecords(sessionRef)
	if err != nil {
		return err
	}
	data, err := encodeRecords(mergeRecords(existing, limit(current)))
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

// callPosition locates a tool call: a record and an index in its ToolCalls.
type callPosition struct{ record, call int }

// toolAnswers maps each call to the record holding its result. Some model
// providers reuse call IDs within a session, so a result belongs to the latest
// call before it with its ID, and a call takes only one.
func toolAnswers(records []record) map[callPosition]int {
	latest := map[string]callPosition{}
	answers := map[callPosition]int{}
	for i, r := range records {
		for j, call := range r.ToolCalls {
			latest[call.ID] = callPosition{i, j}
		}
		if r.Role != roleTool {
			continue
		}
		if pos, ok := latest[r.ToolCallID]; ok {
			answers[pos] = i
			delete(latest, r.ToolCallID)
		}
	}
	return answers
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
	answers := toolAnswers(records)
	for i, r := range records {
		for _, path := range r.Files {
			add(path)
		}
		for j, call := range r.ToolCalls {
			if _, answered := answers[callPosition{i, j}]; answered || !isFileModificationTool(call.Name) {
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
