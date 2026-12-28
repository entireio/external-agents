package devin

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" driver
)

// errSessionNotFound means no local Devin store holds the session.
var errSessionNotFound = errors.New("session not found in any Devin session store")

// sessionsDBCandidates lists Devin's SQLite session stores in probe order:
// cli-next is Devin Desktop, cli is the standalone CLI. Both use the same
// schema, and a session lives in whichever product created it.
func sessionsDBCandidates(dataDir string) []string {
	return []string{
		filepath.Join(dataDir, "cli-next", "sessions.db"),
		filepath.Join(dataDir, "cli", "sessions.db"),
	}
}

// openSessionsDBReadOnly opens a live sessions.db. mode=ro keeps us from
// creating or changing it; the busy timeout rides out Devin's own writes.
func openSessionsDBReadOnly(path string) (*sql.DB, error) {
	return sql.Open("sqlite", sqliteURI(filepath.ToSlash(path))+"?mode=ro&_pragma=busy_timeout(2000)")
}

func sqliteURI(slashPath string) string {
	escaped := (&url.URL{Path: slashPath}).EscapedPath()
	if strings.HasPrefix(escaped, "//") {
		// A Windows share. SQLite would take the server name for a URI
		// authority, so give it an empty one.
		escaped = "//" + escaped
	}
	return "file:" + escaped
}

// loadSessionRecords reads a session's active message chain from whichever
// store holds it. A store that exists but cannot be read is reported only when
// no other store has the session.
func loadSessionRecords(sessionID string) ([]record, error) {
	dataDir, err := devinDataDir()
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, path := range sessionsDBCandidates(dataDir) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		records, err := loadRecordsFromStore(path, sessionID)
		if err == nil {
			return records, nil
		}
		if !errors.Is(err, errSessionNotFound) {
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
		}
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return nil, fmt.Errorf("%w: %q", errSessionNotFound, sessionID)
}

// latestModel returns the model behind the session's most recent reply, or "".
func latestModel(sessionID string) string {
	records, err := loadSessionRecords(sessionID)
	if err != nil {
		return ""
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Model != "" {
			return records[i].Model
		}
	}
	return ""
}

func loadRecordsFromStore(path, sessionID string) ([]record, error) {
	db, err := openSessionsDBReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// One transaction, so the chain head and the messages come from the same
	// snapshot while Devin keeps writing.
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var head sql.NullInt64
	err = tx.QueryRow(`SELECT main_chain_id FROM sessions WHERE id = ?`, sessionID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		sessionID, head, err = findSessionByFileStem(tx, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("load session: %w", err)
	}
	nodes, err := loadMessageNodes(tx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load messages: %w", err)
	}

	var records []record
	seen := map[string]int{}
	for _, n := range activeChain(nodes, head) {
		r, keep, err := n.toRecord()
		if err != nil {
			return nil, fmt.Errorf("message node %d: %w", n.NodeID, err)
		}
		if !keep {
			continue
		}
		// Only derived IDs repeat: two identical messages are still two.
		if seen[r.ID]++; seen[r.ID] > 1 {
			r.ID = fmt.Sprintf("%s-%d", r.ID, seen[r.ID])
		}
		records = append(records, r)
	}
	return records, nil
}

// findSessionByFileStem finds the session whose transcript is named stem, for
// IDs that safePathSessionID had to change.
func findSessionByFileStem(tx *sql.Tx, stem string) (id string, head sql.NullInt64, err error) {
	rows, err := tx.Query(`SELECT id, main_chain_id FROM sessions`)
	if err != nil {
		return "", head, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&id, &head); err != nil {
			return "", head, err
		}
		if safePathSessionID(id) == stem {
			return id, head, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", head, err
	}
	return "", head, errSessionNotFound
}

type messageNode struct {
	NodeID       int64
	ParentNodeID sql.NullInt64
	ChatMessage  string
	CreatedAt    int64 // Unix seconds
	Metadata     string
}

func loadMessageNodes(tx *sql.Tx, sessionID string) ([]messageNode, error) {
	rows, err := tx.Query(`
		SELECT node_id, parent_node_id, chat_message, created_at, COALESCE(metadata, '')
		FROM message_nodes WHERE session_id = ? ORDER BY node_id
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []messageNode
	for rows.Next() {
		var n messageNode
		if err := rows.Scan(&n.NodeID, &n.ParentNodeID, &n.ChatMessage, &n.CreatedAt, &n.Metadata); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// activeChain returns the messages from the root to head, oldest first. The
// table is a forest: Devin re-inserts the conversation under new node IDs on
// resume and when system messages change, so rows off the chain are copies or
// abandoned branches. With no head there is no conversation yet.
func activeChain(nodes []messageNode, head sql.NullInt64) []messageNode {
	byID := make(map[int64]messageNode, len(nodes))
	for _, n := range nodes {
		byID[n.NodeID] = n
	}
	var chain []messageNode
	for cur := head; cur.Valid; {
		n, ok := byID[cur.Int64]
		if !ok {
			break
		}
		delete(byID, cur.Int64) // guards against a cycle
		chain = append(chain, n)
		cur = n.ParentNodeID
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// chatMessage is the part of message_nodes.chat_message this integration reads
// (verified against Devin CLI 3000.18.13).
type chatMessage struct {
	MessageID  string          `json:"message_id"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"tool_calls"`
	Thinking *struct {
		Thinking string `json:"thinking"`
	} `json:"thinking"`
	Metadata struct {
		IsUserInput     bool   `json:"is_user_input"`
		CreatedAt       string `json:"created_at"`
		GenerationModel string `json:"generation_model"`
		Metrics         *struct {
			InputTokens         int `json:"input_tokens"`
			OutputTokens        int `json:"output_tokens"`
			CacheReadTokens     int `json:"cache_read_tokens"`
			CacheCreationTokens int `json:"cache_creation_tokens"`
		} `json:"metrics"`
		Extensions struct {
			FileOperations []struct {
				FilePath string `json:"file_path"`
			} `json:"chisel/file_operations"`
			ToolResult *struct {
				Success *bool `json:"success"`
			} `json:"chisel/tool_result_meta"`
		} `json:"extensions"`
	} `json:"metadata"`
}

// toRecord converts a stored message. keep is false for messages that do not
// belong in a checkpoint: system messages carry Devin's own prompt plus the
// user's rules and skills, not conversation.
func (n messageNode) toRecord() (r record, keep bool, err error) {
	var msg chatMessage
	if err := json.Unmarshal([]byte(n.ChatMessage), &msg); err != nil {
		return record{}, false, fmt.Errorf("parse chat_message: %w", err)
	}
	r = record{
		ID:        msg.MessageID,
		Timestamp: msg.Metadata.CreatedAt,
		Role:      msg.Role,
		Text:      contentText(msg.Content),
	}
	if r.Timestamp == "" {
		r.Timestamp = time.Unix(n.CreatedAt, 0).UTC().Format(time.RFC3339)
	}
	switch msg.Role {
	case roleUser:
		r.Synthetic = !msg.Metadata.IsUserInput
	case roleAssistant:
		r.Model = msg.Metadata.GenerationModel
		if msg.Thinking != nil {
			r.Thinking = msg.Thinking.Thinking
		}
		for _, call := range msg.ToolCalls {
			r.ToolCalls = append(r.ToolCalls, recordToolCall{ID: call.ID, Name: call.Name, Input: call.Arguments})
		}
		if m := msg.Metadata.Metrics; m != nil {
			r.Usage = &recordUsage{
				InputTokens:         m.InputTokens,
				OutputTokens:        m.OutputTokens,
				CacheReadTokens:     m.CacheReadTokens,
				CacheCreationTokens: m.CacheCreationTokens,
			}
		}
	case roleTool:
		r.ToolCallID = msg.ToolCallID
		if result := msg.Metadata.Extensions.ToolResult; result != nil && result.Success != nil {
			r.Failed = !*result.Success
		}
		for _, op := range msg.Metadata.Extensions.FileOperations {
			if op.FilePath != "" {
				r.Files = append(r.Files, op.FilePath)
			}
		}
	default:
		return record{}, false, nil
	}
	if r.ID == "" {
		// Node IDs change on resume, so derive a stable ID from the content.
		key := []string{msg.Role, msg.Metadata.CreatedAt, msg.ToolCallID, r.Text}
		for _, call := range r.ToolCalls {
			key = append(key, call.ID)
		}
		sum := sha256.Sum256([]byte(strings.Join(key, "\x00")))
		r.ID = "sha256-" + hex.EncodeToString(sum[:8])
	}
	return r, true, nil
}

// contentText flattens message content, which is a string or a list of parts.
func contentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString(p.Text)
	}
	return sb.String()
}
