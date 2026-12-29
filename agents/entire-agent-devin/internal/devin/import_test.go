package devin

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// edit is a turn's call that wrote a file, with its result.
func editMsgs(id, path string) []string {
	return []string{
		fmt.Sprintf(`{"message_id":"%s-call","role":"assistant","content":"","tool_calls":[{"id":"%s-c","name":"write","arguments":{"file_path":%q}}]}`, id, id, path),
	}
}

func importAll(t *testing.T, ids ...string) protocol.ImportSessionsResponse {
	t.Helper()
	resp, err := New().ImportSessions(protocol.ImportSessionsRequest{Since: time.Now().Add(-30 * 24 * time.Hour), SessionIDs: ids, OutputDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func reasons(resp protocol.ImportSessionsResponse) map[string]string {
	out := map[string]string{}
	for _, s := range resp.LeftOut {
		out[s.SessionID] = s.Reason
	}
	return out
}

func TestImportSessions_OnlyTurnsThatEditedHere(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	other := newRepo(t).repo
	c.enter()
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	in := func(id, dir string) {
		mustExec(t, db, `UPDATE sessions SET working_directory = ? WHERE id = ?`, dir, id)
	}

	putChain(t, db, "mixed", slices.Concat(
		[]string{userMsg("u1", "ONE")}, editMsgs("e1", filepath.Join(c.repo, "a.txt")), []string{assistantMsg("a1", "DONE1")},
		[]string{userMsg("u2", "TALK"), assistantMsg("a2", "TALKED")},
		[]string{userMsg("u3", "AWAY")}, editMsgs("e3", filepath.Join(other, "a.txt")),
		[]string{userMsg("u4", "BOTH")}, editMsgs("e4", filepath.Join(c.repo, "a.txt")), editMsgs("e5", filepath.Join(other, "b.txt")),
		[]string{userMsg("u6", "SIX")}, editMsgs("e6", "sub/a.txt"), []string{assistantMsg("a6", "DONE6")},
	)...)
	in("mixed", c.repo)
	putChain(t, db, "chat", userMsg("u1", "CHAT"), assistantMsg("a1", "CHATTED"))
	in("chat", c.repo)
	putChain(t, db, "elsewhere", append([]string{userMsg("u1", "ELSEWHERE")}, editMsgs("e1", filepath.Join(c.repo, "a.txt"))...)...)
	in("elsewhere", other)
	putChain(t, db, "gone", append([]string{userMsg("u1", "GONE")}, editMsgs("e1", filepath.Join(c.repo, "clone", "a.txt"))...)...)
	in("gone", filepath.Join(c.repo, "clone"))
	if err := os.Mkdir(filepath.Join(c.repo, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	putChain(t, db, "nowhere", userMsg("u1", "NOWHERE"))
	putChain(t, db, "old", append([]string{userMsg("u1", "OLD")}, editMsgs("e1", filepath.Join(c.repo, "a.txt"))...)...)
	in("old", c.repo)
	mustExec(t, db, `UPDATE message_nodes SET created_at = ? WHERE session_id = 'old'`, time.Now().Add(-31*24*time.Hour).Unix())
	putChain(t, db, "hooked", userMsg("u1", "HOOKED"))
	in("hooked", c.repo)
	c.hook(HookNameSessionStart, "hooked", "")
	c.hook(HookNameUserPromptSubmit, "hooked", "HOOKED")
	if _, err := c.stop("hooked"); err != nil {
		t.Fatal(err)
	}

	resp := importAll(t)
	if want := map[string]string{"chat": noEditsHere, "elsewhere": otherFolder, "gone": goneFolder, "nowhere": unknownFolder, "hooked": alreadyKnown}; !reflect.DeepEqual(reasons(resp), want) {
		t.Errorf("left out %v, want %v", reasons(resp), want)
	}
	if len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != "mixed" || resp.Sessions[0].TurnsLeftOut != 3 {
		t.Fatalf("sessions = %+v", resp.Sessions)
	}
	s := resp.Sessions[0]
	data := readString(t, s.SessionFile)
	wantText(t, data, []string{"ONE", "DONE1", "SIX", "DONE6", "not captured"}, []string{"TALK", "AWAY", "BOTH", "b.txt", other})
	if info, err := os.Stat(s.SessionFile); err != nil || os.PathSeparator == '/' && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("the transcript is open to others: %v, %v", info.Mode(), err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(data, "\n"), "\n")
	var prompts []string
	for _, turn := range s.Turns {
		prompts = append(prompts, turn.Prompt)
		part := strings.Join(lines[turn.LineStart:turn.LineEnd], "")
		if !strings.Contains(lines[turn.LineStart], turn.Prompt) || !strings.Contains(part, "DONE"+turn.ID[1:]) || strings.Contains(part, "withheld") {
			t.Errorf("turn %s is not lines %d to %d:\n%s", turn.ID, turn.LineStart, turn.LineEnd, part)
		}
		if at, err := time.Parse(time.RFC3339Nano, turn.CreatedAt); err != nil || at.IsZero() {
			t.Errorf("created_at = %q", turn.CreatedAt)
		}
		if turn.Model != "m" || turn.TokenUsage.APICallCount != 1 {
			t.Errorf("model %q, usage %+v", turn.Model, turn.TokenUsage)
		}
	}
	if !slices.Equal(prompts, []string{"ONE", "SIX"}) {
		t.Errorf("turns = %q", prompts)
	}

	// Nothing else is left behind, and what hooks recorded is untouched.
	if left := c.copies("DONE"); len(left) != 0 {
		t.Errorf("raw content in the repository: %v", left)
	}
}

func TestImportSessions_ByName(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	other := newRepo(t).repo
	c.enter()
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	putChain(t, db, "talk", userMsg("u1", "ONE"), assistantMsg("a1", "R1"), userMsg("u2", "TWO"), assistantMsg("a2", "R2"))
	putChain(t, db, "away", append([]string{userMsg("u1", "ONE")}, editMsgs("e1", filepath.Join(other, "a.txt"))...)...)
	putChain(t, db, "moved", userMsg("u1", "ONE"))
	mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
	mustExec(t, db, `UPDATE sessions SET working_directory = ? WHERE id = 'moved'`, other)

	resp := importAll(t, "talk", "talk", "away", "moved", "missing", "../talk")
	left := reasons(resp)
	for id, want := range map[string]string{
		"away": "also edited files in another folder", "moved": "belongs to another folder", "missing": "not on this machine", "../talk": unusualID,
	} {
		if !strings.Contains(left[id], want) {
			t.Errorf("%s: left out because %q, want %q", id, left[id], want)
		}
	}
	if len(resp.Sessions) != 1 || len(resp.Sessions[0].Turns) != 2 || resp.Sessions[0].TurnsLeftOut != 0 {
		t.Fatalf("sessions = %+v", resp.Sessions)
	}
	wantText(t, visible(t, readString(t, resp.Sessions[0].SessionFile)), []string{"ONE", "R1", "TWO", "R2", "imported afterwards"}, []string{"not captured"})
}

func TestImportSessions_WhatCannotBeTaken(t *testing.T) {
	dir := dataDir(t)
	db, desktop := newStore(t, dir, "cli"), newStore(t, dir, "cli-next")
	c := newRepo(t)
	// Known only from its hooks, until its store turns up.
	c.hook(HookNameUserPromptSubmit, "events", "ask")
	turn := append([]string{userMsg("u1", "ask")}, editMsgs("e1", filepath.Join(c.repo, "a.txt"))...)
	putChain(t, db, "events", turn...)
	putChain(t, db, "twice", turn...)
	putChain(t, desktop, "twice", turn...)
	putChain(t, db, "talk", userMsg("u1", "ask"))
	putChain(t, desktop, "talk", userMsg("u1", "ask"))
	mustExec(t, db, `INSERT INTO sessions VALUES ('long', 69999)`)
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 69999)
		INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at)
		SELECT 'long', i, CASE WHEN i > 0 THEN i-1 END,
			json_object('message_id', 'm' || i, 'role', CASE WHEN i = 0 THEN 'user' ELSE 'assistant' END,
				'content', 'ask', 'metadata', json_object('is_user_input', json('true'))), unixepoch() FROM n`)
	for _, db := range []*sql.DB{db, desktop} {
		mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
		mustExec(t, db, `UPDATE sessions SET working_directory = ? WHERE id != 'talk'`, c.repo)
	}

	resp := importAll(t)
	if want := map[string]string{"events": alreadyKnown, "long": noEditsHere, "talk": unknownFolder}; !reflect.DeepEqual(reasons(resp), want) || len(resp.LeftOut) != len(want) {
		t.Errorf("left out %+v, want %v", resp.LeftOut, want)
	}
	if len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != "twice" {
		t.Errorf("sessions = %+v, want the one in both stores once", resp.Sessions)
	}
	if got := reasons(importAll(t, "events", "long")); got["events"] != alreadyKnown || got["long"] != "is too long" {
		t.Errorf("left out by name: %v", got)
	}
}

// Messages the user did not type belong to the turn they arrive in.
func TestImportSessions_SyntheticMessagesStartNoTurn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	putChain(t, db, "s1", slices.Concat([]string{userMsg("u1", "ONE")}, editMsgs("e1", filepath.Join(c.repo, "a.txt")),
		[]string{untypedMsg("x", "REMINDER"), assistantMsg("a1", "DONE"), userMsg("u2", "TWO")}, editMsgs("e2", filepath.Join(c.repo, "a.txt")))...)
	mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
	resp := importAll(t)
	if len(resp.Sessions) != 1 || len(resp.Sessions[0].Turns) != 2 || resp.Sessions[0].Turns[1].Prompt != "TWO" || resp.Sessions[0].Turns[0].LineEnd != 4 {
		t.Errorf("sessions = %+v", resp.Sessions)
	}
}

func TestImportSessions_NoStore(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	newRepo(t)
	if resp := importAll(t); len(resp.Sessions)+len(resp.LeftOut) != 0 {
		t.Errorf("resp = %+v", resp)
	}
	if got := reasons(importAll(t, "s1"))["s1"]; got != "is not on this machine" {
		t.Errorf("reason = %q", got)
	}
}

func TestWrittenAt(t *testing.T) {
	late := time.Date(9999, 12, 31, 23, 0, 0, 0, time.FixedZone("", -5*3600)) // the year 10000 in UTC
	for want, r := range map[string]record{
		"2026-12-27T01:11:56Z": {Timestamp: "2026-12-27T03:11:56+02:00"},
		"2026-12-27T01:11:57Z": {Timestamp: "x", Created: time.Date(2026, 12, 27, 1, 11, 57, 0, time.UTC)},
	} {
		if got := r.writtenAt(); got != want {
			t.Errorf("%+v: %q, want %q", r, got, want)
		}
	}
	for _, r := range []record{{}, {Timestamp: "11970-01-01T00:00:00Z"}, {Created: late}} {
		if got := r.writtenAt(); got != "" {
			t.Errorf("%+v: %q", r, got)
		}
	}
}
