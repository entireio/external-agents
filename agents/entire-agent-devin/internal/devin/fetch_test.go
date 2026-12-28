package devin

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
	git(t, c.repo, "commit", "-q", "--allow-empty", "-m", "x")
	worktree := filepath.Join(t.TempDir(), "worktree")
	git(t, c.repo, "worktree", "add", "-q", worktree)
	other := newRepo(t).repo
	nested := filepath.Join(c.repo, "nested")
	if err := os.Mkdir(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, nested, "init", "-q")
	c.enter()
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN working_directory TEXT`)
	for path, ok := range map[string]bool{
		filepath.Join(c.repo, "a.txt"):                 true,
		filepath.Join(c.repo, "gone", "sub", "a"):      true,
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
