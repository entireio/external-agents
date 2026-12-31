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
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" driver
)

// errSessionNotFound means no local Devin store holds the session.
var errSessionNotFound = errors.New("session not found in any Devin session store")

// errNoStore means there is no local Devin store at all, as in a cloud session.
var errNoStore = fmt.Errorf("%w: there is none", errSessionNotFound)

// compactedText stands in for the summary Devin writes when it compacts.
const compactedText = "[Entire] Devin compacted the conversation here. Its summary is not saved."

// storedSession is a session as read from one store.
type storedSession struct {
	// records is the active conversation, oldest first.
	records []record
	// stored returns every message kept for the session by ID, including those
	// no longer in the conversation.
	stored func() map[string]record
	// cutAt is the ID of the summary the conversation starts with when Devin
	// compacted it and nothing leads to what came before, or "".
	cutAt string
	// directory is the one Devin says the session belongs to, or "".
	directory string
	// model is the one Devin has selected for the session, or "".
	model string
	// updated is when the newest message was stored, in Unix seconds.
	updated int64
}

// sessionsDBCandidates lists Devin's SQLite session stores: cli-next is Devin
// Desktop, cli is the standalone CLI, and cli-federal is the air-gapped build
// (named in Devin's docs, not verified). A session lives in whichever product
// created it.
func sessionsDBCandidates(dataDirs []string) []string {
	var paths []string
	for _, dir := range dataDirs {
		for _, store := range []string{"cli-next", "cli", "cli-federal"} {
			paths = append(paths, filepath.Join(dir, store, "sessions.db"))
		}
	}
	return paths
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

// loadSession reads a session from the store that holds it. Should several hold
// the ID, the most recently used one is meant. A store that cannot be read is
// reported only when no other store has the session.
func loadSession(sessionID string) (*storedSession, error) {
	dataDirs, err := devinDataDirs()
	if err != nil {
		return nil, err
	}
	var found *storedSession
	var failures []error
	stores := 0
	for _, path := range sessionsDBCandidates(dataDirs) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		stores++
		s, err := loadFromStore(path, sessionID)
		switch {
		case err == nil:
			if found == nil || s.updated > found.updated {
				found = s
			}
		case !errors.Is(err, errSessionNotFound):
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
		}
	}
	switch {
	case found != nil:
		return found, nil
	case len(failures) > 0:
		return nil, errors.Join(failures...)
	case stores == 0:
		return nil, errNoStore
	}
	return nil, fmt.Errorf("%w: %q", errSessionNotFound, sessionID)
}

// sessionIsStored reports whether loadSession would find the session, without
// reading it. It fails if a store cannot be read.
func sessionIsStored(sessionID string) (bool, error) {
	dataDirs, err := devinDataDirs()
	if err != nil {
		return false, err
	}
	var failures []error
	for _, path := range sessionsDBCandidates(dataDirs) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		db, err := openSessionsDBReadOnly(path)
		if err != nil {
			return false, err
		}
		var one int
		err = db.QueryRow(`SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			_, _, err = findSessionByFileStem(db, sessionID)
		}
		_ = db.Close()
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, errSessionNotFound) {
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
		}
	}
	return false, errors.Join(failures...)
}

// latestModel returns the model behind the session's most recent reply. Before the
// first one, it is the model Devin has for the session, or "".
func latestModel(sessionID string) string {
	s, err := loadSession(sessionID)
	if err != nil {
		return ""
	}
	for i := len(s.records) - 1; i >= 0; i-- {
		if s.records[i].Model != "" {
			return s.records[i].Model
		}
	}
	return s.model
}

func loadFromStore(path, sessionID string) (*storedSession, error) {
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

	s := &storedSession{}
	// Best-effort, since only attaching a session needs it.
	_ = tx.QueryRow(`SELECT COALESCE(working_directory, '') FROM sessions WHERE id = ?`, sessionID).Scan(&s.directory)
	_ = tx.QueryRow(`SELECT COALESCE(model, '') FROM sessions WHERE id = ?`, sessionID).Scan(&s.model)
	summaries := summarySources(nodes)
	chain, complete := conversation(nodes, head, summaries)
	if !complete {
		s.records = append(s.records, notice("gap",
			"This session is incomplete: some earlier messages are missing from Devin's session database."))
	}
	subagents := loadSubagents(tx, sessionID, nodes)
	var times []int64 // of the messages in s.records
	seen := map[string]int{}
	for _, n := range chain {
		r, keep := n.toRecord()
		if !keep {
			if _, linked := summaries[n.messageID()]; !linked {
				continue
			}
			// The CLI stores the summary as a system message.
			r = record{ID: n.messageID(), Timestamp: time.Unix(n.CreatedAt, 0).UTC().Format(time.RFC3339), Role: roleUser, Synthetic: true}
		}
		// Only derived IDs repeat: two identical messages are still two.
		if seen[r.ID]++; seen[r.ID] > 1 {
			r.ID = fmt.Sprintf("%s-%d", r.ID, seen[r.ID])
		}
		if r.Role == roleUser && r.Synthetic {
			_, linked := summaries[n.messageID()]
			if len(s.records) == 0 && !linked {
				s.cutAt = r.ID
			}
			if len(s.records) == 0 || linked {
				// The messages themselves are recorded. The summary may also
				// tell of work in another repository.
				r.Text = compactedText
			}
		}
		s.records = append(s.records, r)
		times = append(times, n.CreatedAt)
	}
	s.records = noteSubagents(s.records, times, subagents)
	for _, n := range nodes {
		s.updated = max(s.updated, n.CreatedAt)
	}
	s.stored = sync.OnceValue(func() map[string]record {
		byID := make(map[string]record, len(nodes))
		for _, n := range nodes {
			if r, keep := n.toRecord(); keep {
				byID[r.ID] = r
			}
		}
		return byID
	})
	return s, nil
}

// subagent is an agent that Devin started within the session.
type subagent struct {
	id   string
	last int64 // when it stored its latest message, in Unix seconds
}

// loadSubagents returns the session's subagents. Best-effort: without them, only
// a notice is missing. The table is Devin CLI 3000.18.13's.
func loadSubagents(tx *sql.Tx, sessionID string, nodes []messageNode) []subagent {
	rows, err := tx.Query(`SELECT agent_id, chain_node_id FROM subagent_heads WHERE session_id = ? ORDER BY chain_node_id, agent_id`, sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	created := make(map[int64]int64, len(nodes))
	for _, n := range nodes {
		created[n.NodeID] = n.CreatedAt
	}
	var found []subagent
	for rows.Next() {
		var id sql.NullString
		var head sql.NullInt64
		if rows.Scan(&id, &head) != nil {
			return found
		}
		if at, ok := created[head.Int64]; ok && head.Valid {
			found = append(found, subagent{id: id.String, last: at})
		}
	}
	return found
}

// noteSubagents says in the transcript where subagents worked: behind the result
// that names the subagent. One without a result, such as one still at work, is
// placed by time, behind a reply or tool result and never directly behind a
// prompt. times are those of the last len(times) records.
func noteSubagents(records []record, times []int64, subagents []subagent) []record {
	first := len(records) - len(times)
	noted := map[string]bool{}
	after := map[int][]record{}
	note := func(id string, i int) {
		if !noted[id] {
			noted[id] = true
			after[i] = append(after[i], notice("subagent-"+hashText(id),
				"A subagent worked here. What it was asked and what it reported are saved, but not its own steps, model or token counts."))
		}
	}
	for i, r := range records {
		if r.subagent != "" {
			note(r.subagent, i)
		}
	}
	for _, sub := range subagents {
		at := -1
		for i := first; i < len(records); i++ {
			if r := records[i]; (r.Role == roleAssistant || r.Role == roleTool) && (at < 0 || times[i-first] <= sub.last) {
				at = i
			}
		}
		if at >= 0 {
			note(sub.id, at)
		}
	}
	if len(after) == 0 {
		return records
	}
	var out []record
	for i, r := range records {
		out = append(append(out, r), after[i]...)
	}
	return out
}

// findSessionByFileStem finds the session whose transcript is named stem, for
// IDs that safePathSessionID had to change.
func findSessionByFileStem(db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, stem string) (id string, head sql.NullInt64, err error) {
	rows, err := db.Query(`SELECT id, main_chain_id FROM sessions`)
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

// conversation returns the messages up to head, oldest first. When Devin
// compacts, it starts a new chain with a summary and notes there which message
// the summary was made from, so what came before is found by following that.
// complete is false when messages are missing on the way.
func conversation(nodes []messageNode, head sql.NullInt64, summaries map[string]int64) (messages []messageNode, complete bool) {
	complete = true
	var chains [][]messageNode // newest first
	visited, stored := map[int64]bool{}, map[string]bool{}
	for head.Valid && !visited[head.Int64] {
		visited[head.Int64] = true
		chain, whole := activeChain(nodes, head)
		complete = complete && whole
		head = sql.NullInt64{}
		summarizer := false
		for _, n := range chain {
			if from, ok := summaries[n.messageID()]; ok {
				head = sql.NullInt64{Int64: from, Valid: true}
				summarizer = n.role() == roleAssistant
			}
		}
		if summarizer {
			// The chain in which Devin has a model write the summary. Its
			// prompt repeats the whole conversation, system messages included.
			continue
		}
		// Messages that compaction kept are in both chains.
		chain = slices.DeleteFunc(chain, func(n messageNode) bool { return stored[n.messageID()] })
		for _, n := range chain {
			if id := n.messageID(); id != "" {
				stored[id] = true
			}
		}
		chains = append(chains, chain)
	}
	slices.Reverse(chains)
	return slices.Concat(chains...), complete
}

// summarySources returns, by the ID of each compaction summary, the node that it
// was made from. Devin CLI 3000.18.13 notes it on the system message that opens the
// new chain and on the reply of the model that wrote the summary. Devin may store
// the conversation again later, so any copy of the summary will do.
func summarySources(nodes []messageNode) map[string]int64 {
	sources := map[string]int64{}
	for _, n := range nodes {
		if !strings.Contains(n.Metadata, "summarized_from") {
			continue
		}
		var metadata struct {
			SummarizedFrom *int64 `json:"summarized_from"`
		}
		if json.Unmarshal([]byte(n.Metadata), &metadata) == nil && metadata.SummarizedFrom != nil {
			sources[n.messageID()] = *metadata.SummarizedFrom
		}
	}
	return sources
}

func (n messageNode) role() string {
	var msg struct {
		Role string `json:"role"`
	}
	_ = json.Unmarshal([]byte(n.ChatMessage), &msg)
	return msg.Role
}

func (n messageNode) messageID() string {
	var msg struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal([]byte(n.ChatMessage), &msg)
	return msg.MessageID
}

// activeChain returns the messages from the root to head, oldest first. The
// table is a forest: Devin re-inserts the conversation under new node IDs on
// resume and when system messages change, so rows off the chain are copies or
// abandoned branches. With no head there is no conversation yet. complete is
// false when the chain does not lead back to a root, so messages are missing.
func activeChain(nodes []messageNode, head sql.NullInt64) (chain []messageNode, complete bool) {
	byID := make(map[int64]messageNode, len(nodes))
	for _, n := range nodes {
		byID[n.NodeID] = n
	}
	complete = true
	for cur := head; cur.Valid; {
		n, ok := byID[cur.Int64]
		if !ok {
			complete = false
			break
		}
		delete(byID, cur.Int64) // guards against a cycle
		chain = append(chain, n)
		cur = n.ParentNodeID
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, complete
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
			// SubagentID is on the result of a subagent.
			SubagentID string `json:"subagent/agent_id"`
		} `json:"extensions"`
	} `json:"metadata"`
}

// toRecord converts a stored message. keep is false for messages that do not
// belong in a checkpoint: system messages carry Devin's own prompt plus the
// user's rules and skills, not conversation. A message that cannot be read
// becomes a notice, so that it does not cost the rest of the session.
func (n messageNode) toRecord() (r record, keep bool) {
	var msg chatMessage
	if err := json.Unmarshal([]byte(n.ChatMessage), &msg); err != nil {
		return notice("unreadable-"+hashText(n.ChatMessage), "Incomplete: one message here could not be read from Devin's session database."), true
	}
	r = record{
		ID:        msg.MessageID,
		Timestamp: msg.Metadata.CreatedAt,
		Role:      msg.Role,
		Text:      contentText(msg.Content),
	}
	if at, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
		r.Created = at
	}
	if r.Timestamp == "" {
		r.Timestamp = time.Unix(n.CreatedAt, 0).UTC().Format(time.RFC3339)
	}
	switch msg.Role {
	case roleUser:
		r.Synthetic = !msg.Metadata.IsUserInput
		r.Text = promptText(r.Text) // as the prompt's hook reports it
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
		r.subagent = msg.Metadata.Extensions.SubagentID
		if result := msg.Metadata.Extensions.ToolResult; result != nil && result.Success != nil {
			r.Failed = !*result.Success
		}
		for _, op := range msg.Metadata.Extensions.FileOperations {
			if op.FilePath != "" {
				r.Files = append(r.Files, op.FilePath)
			}
		}
	default:
		return record{}, false
	}
	if r.ID == "" {
		// Node IDs change on resume, so derive a stable ID from the content
		// as it is stored.
		key := []string{msg.Role, msg.Metadata.CreatedAt, msg.ToolCallID, contentText(msg.Content)}
		for _, call := range r.ToolCalls {
			key = append(key, call.ID)
		}
		sum := sha256.Sum256([]byte(strings.Join(key, "\x00")))
		r.ID = "sha256-" + hex.EncodeToString(sum[:8])
	}
	return r, true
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
