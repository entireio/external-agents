package devin

import (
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
	wantText(t, data, []string{"ONE", "DONE1", "SIX", "DONE6", "not captured"}, []string{"TALK", "AWAY", "BOTH", "b.txt", filepath.Base(other)})
	if info, err := os.Stat(s.SessionFile); err != nil || info.Mode().Perm()&0o077 != 0 {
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

func TestImportSessions_NoStore(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	newRepo(t)
	if resp := importAll(t); len(resp.Sessions)+len(resp.LeftOut) != 0 {
		t.Errorf("resp = %+v", resp)
	}
}
