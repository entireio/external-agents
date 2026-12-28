package devin

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

func TestFetchTranscript(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	earlier := []string{userMsg("u1", "ask"), assistantMsg("a1", "reply")}
	putChain(t, db, "s1", earlier...)
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	set := func(dir string) { mustExec(t, db, `UPDATE sessions SET working_directory = ?`, dir) }

	set(t.TempDir())
	if path, err := New().FetchTranscript("s1"); err == nil {
		t.Errorf("fetched a session of another folder: %s", path)
	}
	other := newRepo(t).repo
	c.enter()
	set(other)
	if _, err := New().FetchTranscript("s1"); err == nil || !strings.Contains(err.Error(), "another") {
		t.Errorf("err = %v, want it to name the reason", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(c.repo, ".git", "entire-devin")); len(entries) != 0 {
		t.Errorf("a refused session left files: %v", entries)
	}

	sub := filepath.Join(c.repo, "sub")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	set(sub)
	path, err := New().FetchTranscript("s1")
	if err != nil {
		t.Fatal(err)
	}
	got := readString(t, path)
	wantText(t, visible(t, got), []string{"ask", "reply", "[Entire]"}, nil)
	saveState(t, c, "s1")

	// The session goes on with hooks: nothing is added twice.
	c.hook(HookNameUserPromptSubmit, "s1", "more")
	putChain(t, db, "s1", append(earlier, userMsg("u2", "more"), assistantMsg("a2", "again"))...)
	after, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(after, got) || strings.Count(visible(t, after), `"reply"`) != 1 {
		t.Errorf("earlier lines changed:\n%s", after)
	}
	wantText(t, visible(t, after), []string{"more", "again"}, []string{"not captured"})

	for _, id := range []string{"nope", "../s1", ""} {
		if path, err := New().FetchTranscript(id); err == nil {
			t.Errorf("FetchTranscript(%q) = %s", id, path)
		}
	}
}

// A session whose raw copy was removed is filled again, without what was left out.
func TestFetchTranscript_AfterRemoval(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	putChain(t, db, "s1", userMsg("u0", "ELSEWHERE"))
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u0", "ELSEWHERE"), userMsg("u1", "ask"), assistantMsg("a1", "reply"))
	want, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := removeTranscript(ref); err != nil {
		t.Fatal(err)
	}
	path, err := New().FetchTranscript("s1")
	if err != nil {
		t.Fatal(err)
	}
	if got := readString(t, path); path != ref || visible(t, got) != visible(t, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", path, got, want)
	}
}

func TestFetchTranscript_EditsElsewhere(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	writeFile(t, filepath.Join(c.repo, "old", "sub", "b"), "x")
	git(t, c.repo, "add", ".")
	git(t, c.repo, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	git(t, c.repo, "commit", "-q", "-m", "x")
	git(t, c.repo, "rm", "-q", "-r", "--cached", ".")
	if err := os.RemoveAll(filepath.Join(c.repo, "old")); err != nil {
		t.Fatal(err)
	}
	git(t, c.repo, "commit", "-q", "-m", "y")
	// Entire's own branch has a copy of an untracked file.
	git(t, c.repo, "checkout", "-q", "-b", "entire/copy")
	writeFile(t, filepath.Join(c.repo, "copied", "b"), "x")
	git(t, c.repo, "add", "copied")
	git(t, c.repo, "commit", "-q", "-m", "z")
	git(t, c.repo, "checkout", "-q", "-")
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, c.repo, "worktree", "add", "-q", worktree)
	other := newRepo(t).repo
	nested := filepath.Join(c.repo, "nested")
	if err := os.Mkdir(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, nested, "init", "-q")
	c.enter()
	writeFile(t, filepath.Join(other, "sub", "real"), "x")
	for link, target := range map[string]string{"to-other": filepath.Join(other, "sub", "real"), "to-folder": filepath.Join(other, "sub")} {
		if err := os.Symlink(target, filepath.Join(c.repo, link)); err != nil {
			t.Skip(err)
		}
	}
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	for path, ok := range map[string]bool{
		filepath.Join(c.repo, "a.txt"):                 true,
		filepath.Join(c.repo, "old", "sub", "a"):       true, // in the history
		filepath.Join(c.repo, "old", "su", "a"):        false,
		filepath.Join(c.repo, "gone", "a"):             false, // could have been another repository
		filepath.Join(c.repo, "module", "a"):           false, // was one
		filepath.Join(c.repo, "copied", "a"):           false,
		filepath.Join(c.repo, "to-other"):              false,
		c.repo + "/to-folder/../a.txt":                 false,
		filepath.Join(worktree, "a.txt"):               true,
		"a.txt":                                        true,
		filepath.Join(other, "a.txt"):                  false,
		filepath.Join(other, "gone", "a.txt"):          false,
		filepath.Join(nested, "a.txt"):                 false,
		filepath.Join(filepath.Dir(c.repo), "a"):       false,
		filepath.Join("..", filepath.Base(other), "a"): false,
	} {
		call := fmt.Sprintf(`{"message_id":"a1","role":"assistant","content":"SECRET","tool_calls":[{"id":"c1","name":"write","arguments":{"file_path":%q}}]}`, path)
		putChain(t, db, "s1", userMsg("u1", "SECRET"), call)
		mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
		ref, err := New().FetchTranscript("s1")
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want accepted %t", path, err, ok)
		}
		if err != nil && (!strings.Contains(err.Error(), "another folder") || strings.Contains(err.Error(), "SECRET")) {
			t.Errorf("%s: err = %v", path, err)
		}
		if left := c.copies("SECRET"); len(left) != 0 && !ok {
			t.Errorf("%s: refused, but left %v", path, left)
		}
		if ok {
			if err := os.Remove(ref); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// saveState leaves what Entire keeps for a session it has saved.
func saveState(t *testing.T, c *capture, id string) {
	t.Helper()
	writeFile(t, filepath.Join(c.repo, ".git", "entire-sessions", id+".json"), "{}")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Entire asks only after the transcript is written, so a file from an earlier
// attempt says nothing about what the session did since.
func TestFetchTranscript_Again(t *testing.T) {
	again := map[string]func(ref string) error{
		"fetched":  func(string) error { _, err := New().FetchTranscript("s1"); return err },
		"prepared": func(ref string) error { return New().PrepareTranscript(ref) },
	}
	for name, read := range again {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			other := newRepo(t).repo
			c.enter()
			mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
			first := []string{userMsg("u1", "FIRST"), assistantMsg("a1", "reply")}
			put := func(messages []string) {
				putChain(t, db, "s1", messages...)
				mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
			}
			put(first)
			ref, err := New().FetchTranscript("s1")
			if err != nil {
				t.Fatal(err)
			}
			before := readString(t, ref)

			later := append(slices.Clone(first), userMsg("u2", "SECOND"), assistantMsg("a2", "more"))
			put(later)
			for range 2 {
				if err := read(ref); err != nil {
					t.Fatal(err)
				}
			}
			got := readString(t, ref)
			if !strings.HasPrefix(got, before) || strings.Count(got, "SECOND") != 1 || strings.Count(got, "added afterwards") != 1 {
				t.Errorf("transcript:\n%s", got)
			}

			put(slices.Concat(later, []string{userMsg("u3", "AWAY")}, editMsgs("e", filepath.Join(other, "a.txt"))))
			for range 2 {
				if err := read(ref); err == nil || !strings.Contains(err.Error(), "another folder") {
					t.Errorf("err = %v, want the reason", err)
				}
			}
			after := readString(t, ref)
			wantText(t, after, []string{"SECOND"}, []string{"AWAY", other})
			if want := name == "prepared"; strings.Count(after, "later messages of this session are not here") == 1 != want {
				t.Errorf("says that messages are missing: want %t:\n%s", want, after)
			}
		})
	}
}

// A checkpoint has it, so the user agreed to save it. Another clone has no state of
// Entire's for the session that would show it.
func TestFetchTranscript_RestoredInAnotherClone(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	msgs := []string{userMsg("u1", "ATTACHED"), assistantMsg("a1", "reply")}
	put := func() {
		putChain(t, db, "s1", msgs...)
		mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
	}
	put()
	ref, err := New().FetchTranscript("s1")
	if err != nil {
		t.Fatal(err)
	}
	saved := readString(t, ref)

	clone := newRepo(t)
	dir, err := New().GetSessionDir(clone.repo)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(dir, "s1.jsonl")
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionRef: restored, NativeData: []byte(saved)}); err != nil {
		t.Fatal(err)
	}
	_ = New().PrepareTranscript(restored)
	wantText(t, readString(t, restored), []string{"ATTACHED", "added afterwards"}, []string{"Incomplete"})
	clone.hook(HookNameUserPromptSubmit, "s1", "more")
	msgs = append(msgs, userMsg("u2", "more"), assistantMsg("a2", "again"))
	put()
	got, err := clone.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"ATTACHED", "reply", "more", "again"}, []string{"not captured"})
	if strings.Count(got, "ATTACHED") != 1 {
		t.Errorf("saved twice:\n%s", got)
	}
}

// What the user did not agree to save is not saved by the hooks either.
func TestFetchTranscript_Declined(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	msgs := append([]string{userMsg("u1", "DECLINED")}, editMsgs("e1", "a.txt")...)
	put := func() {
		putChain(t, db, "s1", msgs...)
		mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
	}
	put()
	ref, err := New().FetchTranscript("s1")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Count(readString(t, ref), "\n")
	if resp := importAll(t); len(resp.Sessions) != 1 {
		t.Errorf("import after a declined attach left it out: %v", reasons(resp))
	}
	saveState(t, c, "s1")
	if resp := importAll(t); reasons(resp)["s1"] != alreadyThere {
		t.Errorf("import after attach: %+v", resp)
	}
	if err := os.Remove(filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")); err != nil {
		t.Fatal(err)
	}

	c.hook(HookNameUserPromptSubmit, "s1", "more")
	msgs = append(msgs, userMsg("u2", "more"), assistantMsg("a2", "again"))
	put()
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"more", "again", "2 earlier messages of this session not captured"}, []string{"DECLINED", "added afterwards"})
	if strings.Count(got, "\n") < lines {
		t.Errorf("lines are gone:\n%s", got)
	}
}

func TestIsFetched(t *testing.T) {
	c := newRepo(t)
	ref := filepath.Join(c.repo, "s1.jsonl")
	restored := fetchedNotice
	restored.ID = restoredNoticeID
	for _, r := range []record{fetchedNotice, restored} {
		if !isFetched(ref, []record{r}) {
			t.Errorf("%s: not seen as fetched", r.ID)
		}
	}
	writeFile(t, sibling(ref, eventsExt), "")
	if isFetched(ref, []record{restored}) {
		t.Error("seen as fetched, although hooks reported the session")
	}
}

func TestHadFiles(t *testing.T) {
	c := newRepo(t)
	for _, file := range []string{"[ab]/[f]/x", "a/f"} { // the first folder is also a pattern for the second file
		writeFile(t, filepath.Join(c.repo, file), "x")
		git(t, c.repo, "add", ".")
		git(t, c.repo, "commit", "-qm", file)
	}
	other := t.TempDir()
	git(t, other, "init", "-q")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git")) // as in a hook of another repository
	for dir, want := range map[string]bool{"[ab]/[f]": true, "a": true, "b": false} {
		if got := hadFiles(c.repo, dir); got != want {
			t.Errorf("hadFiles(%q) = %t", dir, got)
		}
	}
}

// A hook is writing the same files.
func TestFetchTranscript_SessionInUse(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	putChain(t, db, "s1", append([]string{userMsg("u1", "ask")}, editMsgs("e1", filepath.Join(c.repo, "a.txt"))...)...)
	ref, err := sessionRefForID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareSessionDir(ref); err != nil {
		t.Fatal(err)
	}
	unlock, ok := lockSession(ref, 0)
	if !ok {
		t.Fatal("no lock")
	}
	defer unlock()
	if _, err := New().FetchTranscript("s1"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(ref); !os.IsNotExist(err) {
		t.Errorf("the transcript was written without the lock: %v", err)
	}
}

func TestFetchTranscript_NothingShowsWhere(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	for name, tc := range map[string]struct {
		call []string
		want string
	}{"talk": {nil, ""}, "relative": {editMsgs("e", "a.txt"), "which Devin did not record"}} {
		putChain(t, db, name, append([]string{userMsg("u", "x")}, tc.call...)...)
		if _, err := New().FetchTranscript(name); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: nothing ties the session to this repository, err = %v", name, err)
		}
	}
	putChain(t, db, "edit", append([]string{userMsg("u", "x")}, editMsgs("e", filepath.Join(c.repo, "a.txt"))...)...)
	if _, err := New().FetchTranscript("edit"); err != nil {
		t.Error(err)
	}
}

// answeredEdit is a call that wrote a file, with a result that lists no files.
func answeredEdit(id, path string, success bool) []string {
	return append(editMsgs(id, path), fmt.Sprintf(
		`{"message_id":"%s-r","role":"tool","content":"x","tool_call_id":"%s-c","metadata":{"extensions":{"chisel/tool_result_meta":{"success":%t}}}}`, id, id, success))
}

func TestNamedEditsElsewhere(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	other := newRepo(t).repo
	c.enter()
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	for id, ok := range map[string]bool{"done": true, "failed": false} {
		putChain(t, db, id, slices.Concat([]string{userMsg("u", "x")}, editMsgs("e1", filepath.Join(c.repo, "a.txt")), answeredEdit("e2", filepath.Join(other, "a.txt"), ok))...)
	}
	mustExec(t, db, `UPDATE sessions SET working_directory = ?`, c.repo)
	if resp := importAll(t); len(resp.Sessions) != 0 {
		t.Errorf("imported turns that edited elsewhere, or tried to: %+v", resp.Sessions)
	}
	if _, err := New().FetchTranscript("done"); err == nil {
		t.Error("fetched a session that edited elsewhere")
	}
	if _, err := New().FetchTranscript("failed"); err != nil {
		t.Errorf("a failed edit elsewhere changed nothing there: %v", err)
	}
}

func TestTranscriptLimit(t *testing.T) {
	for value, want := range map[string]int{"": 9 << 20, "x": 9 << 20, "5": 9 << 20, "52428800": 49 << 20} {
		t.Setenv("ENTIRE_MAX_TRANSCRIPT_BYTES", value)
		if got := maxTranscriptBytes(); got != want {
			t.Errorf("limit for %q = %d, want %d", value, got, want)
		}
	}
	t.Setenv("ENTIRE_MAX_TRANSCRIPT_BYTES", "52428800")
	long := record{ID: "a", Role: roleAssistant, Text: strings.Repeat("a line\n", 2_000_000)}
	data, err := encodeRecords([]record{long})
	if err != nil || strings.Contains(string(data), "left out by Entire") {
		t.Errorf("a 14 MB transcript was shortened: %v", err)
	}
}

// What a long session keeps is close to what there is room for.
func TestEncodeRecords_UsesTheRoomThereIs(t *testing.T) {
	var records []record
	for i := range 60 {
		records = append(records, record{ID: strconv.Itoa(i), Role: roleAssistant, Text: strings.Repeat(fmt.Sprintf("line %d\n", i), 200<<10/8)})
	}
	data, err := encodeRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	if limit := maxTranscriptBytes(); len(data) > limit || len(data) < limit*8/10 {
		t.Errorf("kept %d bytes, with room for %d", len(data), limit)
	}
}
