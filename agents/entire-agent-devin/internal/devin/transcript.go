package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

const (
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"

	// roleNotice is a message from Entire about the transcript itself.
	roleNotice = "notice"
	// roleWithheld and roleCleared are messages without their content: one not
	// known to belong to this repository, and one removed once Entire had its
	// own copy.
	roleWithheld = "withheld"
	roleCleared  = "cleared"
)

// record is a single user, assistant or tool message read from Devin's session
// store, and one line of the Entire-owned Devin transcript (see format.go for
// how it is written).
//
// Entire scopes checkpoints by line offset, so a record keeps its line for the
// life of the file: records are identified by Devin's message_id, updated in
// place, and otherwise only appended (see sync.go).
type record struct {
	// HookTurn is a hash of Devin's prompt ID. A delayed event still belongs
	// to that turn even if another turn has started in the meantime.
	HookTurn  string
	ID        string
	Timestamp string
	// Created is when Devin says it wrote the message. It is not in the
	// transcript, where Timestamp may be only when the message was stored.
	Created time.Time
	Role    string
	Text    string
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
	// subagent is the ID of the subagent whose result this is. It is not saved.
	subagent string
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
// If the session cannot be read, the transcript says so and the error is
// returned, so that neither a reader nor the caller mistakes it for a complete
// one. A session no hook has fired for is left as it is: it was restored from a
// checkpoint made elsewhere. Entire needs the file to exist before it saves the
// turn's code changes, so an empty one is left when there is none at all.
func (a *Agent) PrepareTranscript(sessionRef string) error {
	if strings.TrimSpace(sessionRef) == "" {
		return errors.New("session_ref is required")
	}
	if err := prepareSessionDir(sessionRef); err != nil {
		return err
	}
	unlock, _ := lockSession(sessionRef, lockWait)
	defer unlock()
	if fetched, err := refreshFetched(sessionRef); fetched || err != nil {
		return err
	}
	err := syncOpenTurn(sessionRef)
	if err == nil {
		return nil
	}
	if t := readTurn(sessionRef); t != nil {
		return errors.Join(err, noteMissingTurn(sessionRef, t.Started, err))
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
	if dirErr := prepareSessionDir(sessionRef); dirErr != nil {
		return errors.Join(err, dirErr)
	}
	return errors.Join(err, atomicWriteFile(sessionRef, nil, 0o600))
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
			add(call.filePath())
		}
	}
	return files
}

// filePath returns the file a call names.
func (c recordToolCall) filePath() string {
	var input struct {
		FilePath string `json:"file_path"`
	}
	if json.Unmarshal(c.Input, &input) != nil {
		return ""
	}
	return input.FilePath
}

// namedFiles returns the files that calls were asked to change, whatever their
// results list. Calls that failed count only if failed is set.
func namedFiles(records []record, failed bool) []string {
	var files []string
	answers := toolAnswers(records)
	for i, r := range records {
		for j, call := range r.ToolCalls {
			if !isFileModificationTool(call.Name) {
				continue
			}
			answer, answered := answers[callPosition{i, j}]
			if path := call.filePath(); path != "" && (failed || !answered || !records[answer].Failed) {
				files = append(files, path)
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
	// A late prompt is appended at delivery time. Attribute it to the
	// original turn unless that turn already lies before this checkpoint.
	// The current turn's notice can itself precede the offset at TurnStart.
	var current string
	earlier := make(map[string]bool)
	for i, r := range records {
		if r.HookTurn != "" && r.ID == hookNoticePrefix+r.HookTurn {
			current = r.HookTurn
			if i < offset {
				earlier[current] = true
			}
		}
		if i < offset || r.Role != roleUser || r.Synthetic || r.Text == "" {
			continue
		}
		if earlier[r.HookTurn] && current != r.HookTurn {
			continue
		}
		prompts = append(prompts, r.Text)
	}
	return prompts, nil
}

// ExtractSummary reports that Devin transcripts carry no native summary.
func (a *Agent) ExtractSummary(_ string) (string, bool, error) {
	return "", false, nil
}

// CalculateTokens sums the usage of model calls recorded from offset on.
func (a *Agent) CalculateTokens(data []byte, offset int) (protocol.TokenUsageResponse, error) {
	return usage(recordsFrom(decodeRecords(data), offset)), nil
}

func usage(records []record) protocol.TokenUsageResponse {
	var sum protocol.TokenUsageResponse
	for _, r := range records {
		if r.Usage == nil {
			continue
		}
		sum.InputTokens += r.Usage.InputTokens
		sum.OutputTokens += r.Usage.OutputTokens
		sum.CacheReadTokens += r.Usage.CacheReadTokens
		sum.CacheCreationTokens += r.Usage.CacheCreationTokens
		sum.APICallCount++
	}
	return sum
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
