package devin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// snapshot is a session captured from Devin CLI 3000.18.13 by
// scripts/verify-devin.sh, with system prompts and local paths scrubbed.
type snapshot struct {
	ID          string `json:"id"`
	MainChainID int64  `json:"main_chain_id"`
	Nodes       []struct {
		NodeID       int64           `json:"node_id"`
		ParentNodeID *int64          `json:"parent_node_id"`
		CreatedAt    int64           `json:"created_at"`
		ChatMessage  json.RawMessage `json:"chat_message"`
	} `json:"nodes"`
}

func loadSnapshot(t *testing.T, name string) snapshot {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var s snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// newStore creates an empty Devin store ("cli" or "cli-next") in a directory
// whose name needs URI escaping, and points the agent at it.
func newStore(t *testing.T, dataDir, store string) *sql.DB {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("APPDATA", dataDir)
	dir := filepath.Join(dataDir, "devin", store)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, `PRAGMA journal_mode=WAL`)
	mustExec(t, db, `CREATE TABLE sessions (id TEXT PRIMARY KEY, main_chain_id INTEGER)`)
	mustExec(t, db, `CREATE TABLE message_nodes (
		row_id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, node_id INTEGER NOT NULL,
		parent_node_id INTEGER, chat_message TEXT NOT NULL, created_at INTEGER NOT NULL, metadata TEXT,
		UNIQUE(session_id, node_id))`)
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func dataDir(t *testing.T) string {
	return filepath.Join(t.TempDir(), "data dir 100%")
}

func putSnapshot(t *testing.T, db *sql.DB, s snapshot) {
	t.Helper()
	mustExec(t, db, `DELETE FROM message_nodes WHERE session_id = ?`, s.ID)
	mustExec(t, db, `INSERT OR REPLACE INTO sessions (id, main_chain_id) VALUES (?, ?)`, s.ID, s.MainChainID)
	for _, n := range s.Nodes {
		mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at) VALUES (?, ?, ?, ?, ?)`,
			s.ID, n.NodeID, n.ParentNodeID, string(n.ChatMessage), n.CreatedAt)
	}
}

// putChain stores messages as a single chain, replacing the session's others.
func putChain(t *testing.T, db *sql.DB, sessionID string, messages ...string) {
	t.Helper()
	mustExec(t, db, `DELETE FROM message_nodes WHERE session_id = ?`, sessionID)
	mustExec(t, db, `INSERT OR REPLACE INTO sessions (id, main_chain_id) VALUES (?, ?)`, sessionID, len(messages)-1)
	for i, m := range messages {
		var parent any
		if i > 0 {
			parent = i - 1
		}
		mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at) VALUES (?, ?, ?, ?, 1798333916)`,
			sessionID, i, parent, m)
	}
}

// prepare brings the transcript up to date as at the end of a turn that this
// repository saw from the start.
func prepare(t *testing.T, ref string) []byte {
	t.Helper()
	if _, known, _ := knownRecords(ref); !known {
		if err := os.WriteFile(ref, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now().UTC().Format(time.RFC3339Nano)
	if err := writeTurn(ref, turn{Started: started, PromptID: "p", Settled: true, Open: true}); err != nil {
		t.Fatal(err)
	}
	endTurn(ref, "p")
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatalf("PrepareTranscript: %v", err)
	}
	data, err := os.ReadFile(ref)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func lines(data []byte) []string {
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestTranscript_RealSessionAcrossResume(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	first := loadSnapshot(t, "first-turn")
	ref := filepath.Join(t.TempDir(), first.ID+".jsonl")
	a := New()

	putSnapshot(t, db, first)
	turn1 := prepare(t, ref)
	offset, err := a.GetTranscriptPosition(ref)
	if err != nil {
		t.Fatal(err)
	}
	// user, write call, result, exec call, result, reply. Devin's store also
	// holds system prompts and duplicate copies of these messages.
	if offset != 6 {
		t.Fatalf("position after first turn = %d, want 6\n%s", offset, turn1)
	}
	if bytes.Contains(turn1, []byte("SYSTEM-PROMPT")) {
		t.Error("system messages must not reach the transcript")
	}
	if got := decodeRecords(turn1)[0].Timestamp; got != "2026-12-27T01:11:56.678952Z" {
		t.Errorf("timestamp = %q", got)
	}

	// Resuming renumbers every node; earlier lines must stay byte-identical.
	putSnapshot(t, db, loadSnapshot(t, "resumed"))
	turn2 := prepare(t, ref)
	if !bytes.HasPrefix(turn2, turn1) {
		t.Fatalf("resume rewrote earlier lines:\n%s", turn2)
	}

	files, position, err := a.ExtractModifiedFiles(ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/repo/hello.txt", "/repo/a.txt"}; !reflect.DeepEqual(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if position != len(lines(turn2)) {
		t.Errorf("position = %d, want line count %d", position, len(lines(turn2)))
	}
	files, _, _ = a.ExtractModifiedFiles(ref, offset)
	if want := []string{"/repo/a.txt"}; !reflect.DeepEqual(files, want) {
		t.Errorf("files in second turn = %v, want %v", files, want)
	}
	prompts, _ := a.ExtractPrompts(ref, offset)
	if want := []string{"Edit a.txt so it says PROBE-TWO. Reply PROBE-DONE-TWO."}; !reflect.DeepEqual(prompts, want) {
		t.Errorf("prompts in second turn = %q, want %q", prompts, want)
	}

	usage, _ := a.CalculateTokens(turn1, 0)
	want := protocol.TokenUsageResponse{InputTokens: 35228, OutputTokens: 105, CacheReadTokens: 14336, APICallCount: 3}
	if !reflect.DeepEqual(usage, want) {
		t.Errorf("first turn usage = %+v, want %+v", usage, want)
	}
	usage, _ = a.CalculateTokens(turn2, offset)
	want = protocol.TokenUsageResponse{InputTokens: 14759, OutputTokens: 141, CacheReadTokens: 53376, APICallCount: 4}
	if !reflect.DeepEqual(usage, want) {
		t.Errorf("second turn usage = %+v, want %+v", usage, want)
	}

	// Entire finds a checkpoint's start by compacting the lines before it and
	// counting the shared leading output lines.
	full, err := compactRecords(decodeRecords(turn2))
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := compactRecords(decodeRecords(turn1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(full, prefix) || len(full) == len(prefix) {
		t.Errorf("compact output of the first turn is not a strict prefix:\n%s\n---\n%s", prefix, full)
	}
	if !bytes.Contains(prefix, []byte("PROBE-ONE\\n\\nExit code: 0")) {
		t.Errorf("tool output missing from compact transcript:\n%s", prefix)
	}
}

// Turns taken while Entire was not watching must have their lines before the
// next turn starts, or they would count as part of it.
func TestParseHook_ReadsSessionStore(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	t.Setenv("ENTIRE_REPO_ROOT", t.TempDir())
	s := loadSnapshot(t, "first-turn")
	putSnapshot(t, db, s)
	event, err := New().ParseHook(HookNameSessionStart, []byte(`{"source":"resume","session_id":"`+s.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := New().GetTranscriptPosition(event.SessionRef); err != nil || n != 7 {
		t.Errorf("position = %d, %v, want 6 messages and a notice", n, err)
	}
	event, err = New().ParseHook(HookNameStop, []byte(`{"session_id":"`+s.ID+`"}`))
	if err != nil || event.Model != "swe-2-flash-medium" {
		t.Errorf("stop event = %+v, %v, want the session's model", event, err)
	}
}

func TestPrepareTranscript_KeepsMessagesDroppedByCompaction(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	putChain(t, db, "s1",
		`{"message_id":"u1","role":"user","content":"first","metadata":{"is_user_input":true}}`,
		`{"message_id":"a1","role":"assistant","content":"reply"}`)
	before := prepare(t, ref)
	putChain(t, db, "s1",
		`{"message_id":"sum","role":"user","content":"summary of earlier work","metadata":{}}`,
		`{"message_id":"u2","role":"user","content":"second","metadata":{"is_user_input":true}}`)
	after := prepare(t, ref)
	if !bytes.HasPrefix(after, before) || len(lines(after)) != 4 {
		t.Fatalf("transcript after compaction:\n%s", after)
	}
	prompts, _ := New().ExtractPrompts(ref, 0)
	if want := []string{"first", "second"}; !reflect.DeepEqual(prompts, want) {
		t.Errorf("prompts = %q, want %q", prompts, want)
	}
}

func TestPrepareTranscript_MessageWithoutIDIsNotDuplicated(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	user := `{"role":"user","content":[{"type":"text","text":"hi "},{"type":"text","text":"there"}],"metadata":{"is_user_input":true}}`
	putChain(t, db, "s1", user)
	prepare(t, ref)
	putChain(t, db, "s1", `{"role":"system","content":"new"}`, user) // new node ID
	if got := decodeRecords(prepare(t, ref)); len(got) != 1 || got[0].Text != "hi there" {
		t.Errorf("records = %+v", got)
	}
}

func TestPrepareTranscript_IdenticalMessagesWithoutIDsAreKept(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	user := `{"role":"user","content":"continue","metadata":{"is_user_input":true}}`
	putChain(t, db, "s1", user, `{"role":"assistant","content":"done"}`, user)
	first := prepare(t, ref)
	if got := decodeRecords(first); len(got) != 3 {
		t.Fatalf("records = %+v, want both messages", got)
	}
	if again := prepare(t, ref); !bytes.Equal(again, first) {
		t.Errorf("second sync changed the transcript:\n%s", again)
	}
}

// A turn cut short never reaches Stop, so the next prompt has to record it.
func TestParseHook_InterruptedTurnStaysOutOfTheNextOne(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	interrupted := []string{userMsg("u1", "first"), assistantMsg("a1", "partial")}
	next := userMsg("u2", "second")
	for name, stored := range map[string][]string{
		"prompt not stored yet": interrupted,
		"prompt already stored": append(slices.Clone(interrupted), next),
		"prompt stored expanded": append(slices.Clone(interrupted),
			`{"message_id":"u2","role":"user","content":"<file>x</file> second","metadata":{"is_user_input":true}}`,
			`{"message_id":"s1","role":"user","content":"reminder"}`),
	} {
		id := strings.ReplaceAll(name, " ", "-")
		c.hook(HookNameSessionStart, id, "")
		c.hook(HookNameUserPromptSubmit, id, "first")
		putChain(t, db, id, stored...)
		event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"prompt":"second","session_id":"`+id+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := New().GetTranscriptPosition(event.SessionRef); err != nil || n != 2 {
			t.Errorf("%s: turn starts at line %d, %v, want 2", name, n, err)
		}
	}
}

// Devin can commit in the middle of a turn, between a call and its result.
func TestCompactRecords_StartsCleanlyMidTurn(t *testing.T) {
	data, err := encodeRecords([]record{
		{ID: "u", Role: roleUser, Text: "commit it"},
		{ID: "a", Role: roleAssistant, ToolCalls: []recordToolCall{{ID: "c1", Name: "exec"}}},
		{ID: "t", Role: roleTool, ToolCallID: "c1", Text: "committed"},
		{ID: "b", Role: roleAssistant, Text: "done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	full, _ := compactRecords(decodeRecords(data))
	prefix, _ := compactRecords(decodeRecords([]byte(strings.Join(lines(data)[:2], "\n"))))
	if !bytes.HasPrefix(full, prefix) || len(lines(prefix)) != 2 {
		t.Errorf("lines before the checkpoint are not a prefix:\n%s\n---\n%s", prefix, full)
	}
}

func TestPrepareTranscript_Failures(t *testing.T) {
	restored := []byte(`{"v":1,"type":"user","id":"u1","content":[{"text":"restored"}],"devin":{"role":"user"}}` + "\n")

	t.Run("unknown session keeps restored transcript", func(t *testing.T) {
		newStore(t, dataDir(t), "cli")
		ref := filepath.Join(t.TempDir(), "gone.jsonl")
		if err := os.WriteFile(ref, restored, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := New().PrepareTranscript(ref); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(ref); !bytes.Equal(got, restored) {
			t.Errorf("transcript = %s", got)
		}
	})
	t.Run("unknown session without transcript", func(t *testing.T) {
		newStore(t, dataDir(t), "cli")
		ref := filepath.Join(t.TempDir(), "sub", "gone.jsonl")
		if err := New().PrepareTranscript(ref); !errors.Is(err, errSessionNotFound) {
			t.Errorf("err = %v, want errSessionNotFound", err)
		}
		if data, err := os.ReadFile(ref); err != nil || len(data) != 0 {
			t.Errorf("want empty transcript, got %q, %v", data, err)
		}
	})
	t.Run("unavailable store preserves cleared offsets", func(t *testing.T) {
		newStore(t, dataDir(t), "cli")
		ref := filepath.Join(t.TempDir(), "gone.jsonl")
		want := []record{{ID: "old", Role: roleCleared}, {ID: "foreign", Role: roleWithheld}}
		if err := writeRecords(sibling(ref, indexExt), want); err != nil {
			t.Fatal(err)
		}
		if err := New().PrepareTranscript(ref); !errors.Is(err, errSessionNotFound) {
			t.Fatalf("err = %v, want errSessionNotFound", err)
		}
		got, known, err := knownRecords(ref)
		if err != nil || !known || !reflect.DeepEqual(got, want) {
			t.Fatalf("lost prior session boundaries: got %#v known=%t err=%v", got, known, err)
		}
	})
	t.Run("blank restore keeps the transcript", func(t *testing.T) {
		ref := filepath.Join(t.TempDir(), "s1.jsonl")
		if err := os.WriteFile(ref, restored, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := New().WriteSession(protocol.AgentSessionJSON{SessionRef: ref, NativeData: []byte(" \n")}); err == nil {
			t.Error("WriteSession accepted blank data")
		}
		if got, _ := os.ReadFile(ref); !bytes.Equal(got, restored) {
			t.Errorf("transcript changed to %q", got)
		}
	})
	t.Run("corrupt store is an error, transcript untouched", func(t *testing.T) {
		dir := dataDir(t)
		db := newStore(t, dir, "cli")
		_ = db.Close()
		if err := os.WriteFile(filepath.Join(dir, "devin", "cli", "sessions.db"), []byte("not a database, at all"), 0o600); err != nil {
			t.Fatal(err)
		}
		ref := filepath.Join(t.TempDir(), "s1.jsonl")
		if err := os.WriteFile(ref, restored, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := New().PrepareTranscript(ref); err == nil || errors.Is(err, errSessionNotFound) {
			t.Errorf("err = %v, want a store error", err)
		}
		if got, _ := os.ReadFile(ref); !bytes.Equal(got, restored) {
			t.Errorf("transcript changed to %s", got)
		}
	})
}

func TestLoadSessionRecords_Stores(t *testing.T) {
	msg := func(text string) string {
		return `{"message_id":"m","role":"user","content":"` + text + `","metadata":{"is_user_input":true}}`
	}
	dir := dataDir(t)
	cli, desktop := newStore(t, dir, "cli"), newStore(t, dir, "cli-next")
	putChain(t, cli, "cli-only", msg("from cli"))
	putChain(t, desktop, "desktop-only", msg("from desktop"))
	putChain(t, cli, "both", msg("from cli"))
	putChain(t, desktop, "both", msg("from desktop"))
	for id, want := range map[string]string{"cli-only": "from cli", "desktop-only": "from desktop", "both": "from desktop"} {
		s, err := loadSession(id)
		if err != nil || len(s.records) != 1 || s.records[0].Text != want {
			t.Errorf("%s: session = %+v, err = %v, want %q", id, s, err, want)
		}
	}
}

func TestLoadSessionRecords_WhileDevinWrites(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	putChain(t, db, "s1", `{"message_id":"m","role":"user","content":"hi"}`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE sessions SET main_chain_id = NULL`); err != nil {
		t.Fatal(err)
	}
	if s, err := loadSession("s1"); err != nil || len(s.records) != 1 {
		t.Errorf("session = %+v, err = %v", s, err)
	}
}

func TestModifiedFiles(t *testing.T) {
	call := func(id, name string) record {
		return record{Role: roleAssistant, ToolCalls: []recordToolCall{{ID: id, Name: name, Input: json.RawMessage(`{"file_path":"/repo/` + id + `"}`)}}}
	}
	records := []record{
		call("read", "read"),
		call("interrupted", "edit"), // no result recorded
		call("rejected", "write"), {Role: roleTool, ToolCallID: "rejected", Failed: true},
		{Role: roleTool, ToolCallID: "patch", Files: []string{"/repo/p1", "/repo/p2", "/repo/p1"}},
	}
	want := []string{"/repo/interrupted", "/repo/p1", "/repo/p2"}
	if got := modifiedFiles(records); !reflect.DeepEqual(got, want) {
		t.Errorf("modifiedFiles = %v, want %v", got, want)
	}
}

func TestCompactRecords(t *testing.T) {
	got, err := compactRecords([]record{
		{ID: "s", Role: roleUser, Text: "summary", Synthetic: true},
		{ID: "a", Role: roleAssistant, Thinking: "private", ToolCalls: []recordToolCall{{ID: "c1", Name: "exec", Input: json.RawMessage(`{"command":"false"}`)}}},
		{ID: "t", Role: roleTool, ToolCallID: "c1", Text: "boom", Failed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"agent":"devin","cli_version":"unknown","type":"assistant","id":"a","content":[{"type":"tool_use","id":"c1","name":"exec","input":{"command":"false"},"result":{"output":"boom","status":"error"}}]}` + "\n"
	if string(got) != want {
		t.Errorf("compact =\n%s\nwant\n%s", got, want)
	}
}

// Entire's web app only renders an unknown agent's transcript when its lines
// are Entire Transcript Format, starting with the first.
func TestEncodeRecords_IsEntireTranscriptFormat(t *testing.T) {
	records := []record{
		{ID: "s", Role: roleUser, Text: "summary", Synthetic: true},
		{ID: "u", Timestamp: "2026-12-27T01:11:56Z", Role: roleUser, Text: "a < b"},
		{ID: "a", Role: roleAssistant, Text: "ok", Thinking: "hm", Model: "m", Usage: &recordUsage{InputTokens: 1},
			ToolCalls: []recordToolCall{{ID: "c1", Name: "write", Input: json.RawMessage(`{"file_path":"/f"}`)}}},
		{ID: "t", Role: roleTool, ToolCallID: "c1", Text: "boom", Failed: true, Files: []string{"/f"}},
		{ID: "o", Role: roleTool, ToolCallID: "unknown", Text: "orphan"},
	}
	data, err := encodeRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeRecords(data); !reflect.DeepEqual(got, records) {
		t.Errorf("round trip = %+v\nwant %+v", got, records)
	}
	wantTypes := []string{roleAssistant, roleUser, roleAssistant, typeHidden, typeHidden}
	for i, raw := range lines(data) {
		var line struct {
			V       int
			Type    string
			Content []map[string]any
		}
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatal(err)
		}
		if line.V != 1 || line.Type != wantTypes[i] || line.Content == nil {
			t.Errorf("line %d: want a v1 %q line with a content array: %s", i, wantTypes[i], raw)
		}
		if shown := i == 1 || i == 2; shown != (len(line.Content) > 0) {
			t.Errorf("line %d: shows content = %v, want %v: %s", i, !shown, shown, raw)
		}
	}
	if bytes.Count(data, []byte("boom")) != 1 {
		t.Errorf("tool output should be stored once:\n%s", data)
	}
}

func TestChunkTranscript_RoundTrip(t *testing.T) {
	content := []byte("short\n" + strings.Repeat("x", 25) + "\ntail")
	chunks, err := New().ChunkTranscript(content, 10)
	if err != nil {
		t.Fatal(err)
	}
	if string(chunks[0]) != "short\n" {
		t.Errorf("first chunk = %q, want a break at the line end", chunks[0])
	}
	if slices.ContainsFunc(chunks, func(c []byte) bool { return len(c) > 10 }) {
		t.Errorf("chunk over limit: %q", chunks)
	}
	if got, err := New().ReassembleTranscript(chunks); err != nil || !bytes.Equal(got, content) {
		t.Errorf("reassembled = %q, %v", got, err)
	}
}

// The hooks only pass on a file name, which for an unusual ID is not the ID.
func TestPrepareTranscript_FindsSessionWithUnsafeID(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	putChain(t, db, "team/one two", `{"message_id":"u1","role":"user","content":"hi","metadata":{"is_user_input":true}}`)
	ref := New().ResolveSessionFile(t.TempDir(), "team/one two")
	if data := prepare(t, ref); !strings.Contains(string(data), `"hi"`) {
		t.Errorf("transcript = %q", data)
	}
}

func TestTranscript_ReusedToolCallIDs(t *testing.T) {
	write := func(path string) []recordToolCall {
		return []recordToolCall{{ID: "edit:0", Name: "write", Input: json.RawMessage(`{"file_path":"` + path + `"}`)}}
	}
	records := []record{
		{ID: "u", Role: roleUser, Text: "go"},
		{ID: "a1", Role: roleAssistant, ToolCalls: write("one")},
		{ID: "t1", Role: roleTool, ToolCallID: "edit:0", Text: "first", Files: []string{"one"}},
		{ID: "t1b", Role: roleTool, ToolCallID: "edit:0", Text: "first again", Failed: true},
		{ID: "a2", Role: roleAssistant, ToolCalls: write("two")},
		{ID: "t2", Role: roleTool, ToolCallID: "edit:0", Text: "second", Files: []string{"two"}},
		{ID: "a3", Role: roleAssistant, ToolCalls: write("three")},
	}
	data, err := encodeRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeRecords(data); !reflect.DeepEqual(got, records) {
		t.Errorf("round trip:\n%+v\nwant\n%+v", got, records)
	}
	for i, want := range map[int]string{1: `"output":"first"`, 4: `"output":"second"`} {
		if line := lines(data)[i]; !strings.Contains(line, want) {
			t.Errorf("line %d lacks %s: %s", i, want, line)
		}
	}
	// The last call has no result of its own, so its path comes from the call.
	if got := modifiedFiles(records); !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Errorf("modifiedFiles = %v", got)
	}
}
