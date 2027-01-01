package devin

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Without hooks nothing would ever remove what was captured, so uninstalling does.
// Work that is recorded nowhere else stops it, in any worktree.
func TestUninstallHooks_CapturedSessions(t *testing.T) {
	for name, installed := range map[string]bool{"with hooks": true, "without a hooks file": false} {
		for way, resolve := range map[string]func(*capture, string){
			"commit": func(c *capture, ref string) { c.checkpoint(ref) },
			"delete": func(c *capture, ref string) {
				if err := os.RemoveAll(filepath.Dir(ref)); err != nil {
					c.t.Fatal(err)
				}
			},
			"wait": func(c *capture, ref string) { backdate(c.t, ref, 25*time.Hour) },
		} {
			t.Run(name+", "+way, func(t *testing.T) {
				dataDir(t)
				c := newRepo(t)
				git(t, c.repo, "commit", "-q", "--allow-empty", "-m", "x")
				other := filepath.Join(t.TempDir(), "worktree")
				git(t, c.repo, "worktree", "add", "-q", other)
				saved := c.prompt("s1", "p1", "SAVED")
				c.send(HookNameStop, stopPayload("s1", "p1", "done"))
				c.checkpoint(saved)
				(&capture{t: t, repo: other}).enter()
				ref := c.prompt("s2", "p1", "SECRET")
				c.send(HookNameStop, stopPayload("s2", "p1", "done"))
				c.enter()
				if installed {
					if _, err := New().InstallHooks(false, false); err != nil {
						t.Fatal(err)
					}
				}

				err := New().UninstallHooks()
				// Only the end of the path: the temporary folder can have two names.
				if err == nil || !strings.Contains(err.Error(), filepath.Join(".git", "entire-devin")+" ") || !strings.Contains(err.Error(), "1 Devin session") {
					t.Fatalf("error = %v", err)
				}
				if left := c.copies("SAVED"); len(left) != 0 {
					t.Errorf("saved content is left in %v", left)
				}
				if left := c.copies("SECRET"); len(left) != 1 {
					t.Errorf("the only record is in %v", left)
				}
				if on, err := New().AreHooksInstalled(); err != nil || on != installed {
					t.Errorf("hooks installed = %t, %v", on, err)
				}

				resolve(c, ref)
				for range 2 {
					if err := New().UninstallHooks(); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := os.Lstat(filepath.Dir(ref)); !os.IsNotExist(err) {
					t.Errorf("the folder is still there: %v", err)
				}
				if on, err := New().AreHooksInstalled(); err != nil || on {
					t.Errorf("hooks installed = %t, %v", on, err)
				}
			})
		}
	}
}

// A checkpoint had this one.
func TestUninstallHooks_RemovesWhatACheckpointBroughtBack(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
	c.checkpoint(ref)
	restored := sibling(filepath.Join(filepath.Dir(ref), "s2"), transcriptExt)
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionID: "s2", SessionRef: restored, NativeData: []byte(readString(t, ref))}); err != nil {
		t.Fatal(err)
	}
	if err := New().UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	if left := c.copies("SECRET"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// Devin's store has the session too, but Entire cannot attach it from there, and the
// user has to know that it must be attached.
func TestUninstallHooks_NamesASessionThatDevinStillHas(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
	// Entire copies the transcript at the end of a turn, and removes the copy when
	// it is uninstalled.
	c.saveStoredCopy("s1", "x")
	if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "(s1)") {
		t.Fatalf("error = %v", err)
	}
	if got := readString(t, ref); !strings.Contains(got, "SECRET") {
		t.Errorf("transcript = %q", got)
	}
	c.checkpoint(ref)
	if err := New().UninstallHooks(); err != nil {
		t.Errorf("after a commit: %v", err)
	}
	if left := c.copies("SECRET"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// When a session ends, Entire's own copy is the only one left. Uninstalling Entire
// removes it, so work that waits for a commit has to be named before that.
func TestUninstallHooks_EndedSessionWithUncommittedWork(t *testing.T) {
	// setup returns the ended session's transcript path and what the file held.
	setup := func(t *testing.T, files string) (*capture, string, string) {
		t.Helper()
		db := newStore(t, dataDir(t), "cli")
		c := newRepo(t)
		c.hook(HookNameSessionStart, "s1", "")
		ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
		putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
		if _, err := c.stop("s1"); err != nil {
			t.Fatal(err)
		}
		transcript := readString(t, ref)
		c.saveStoredCopy("s1", transcript)
		c.hook(HookNameSessionEnd, "s1", "")
		if _, err := os.Lstat(ref); !os.IsNotExist(err) {
			t.Fatalf("the raw transcript is still there: %v", err)
		}
		c.entireState("s1", files, 0)
		return c, ref, transcript
	}
	refused := func(t *testing.T) {
		t.Helper()
		if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "1 Devin session(s) (s1)") {
			t.Fatalf("error = %v", err)
		}
	}
	removed := func(t *testing.T, c *capture, ref string) {
		t.Helper()
		if err := New().UninstallHooks(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Dir(ref)); !os.IsNotExist(err) {
			t.Errorf("the folder is still there: %v", err)
		}
		if left := c.copies("SECRET"); len(left) != 0 {
			t.Errorf("raw content is left in %v", left)
		}
	}
	t.Run("commit", func(t *testing.T) {
		c, ref, transcript := setup(t, `["a.txt"]`)
		refused(t)
		refused(t) // trying again changes nothing
		if got := readString(t, ref); got != transcript {
			t.Errorf("transcript = %q, want %q", got, transcript)
		}
		c.entireState("s1", `[]`, strings.Count(transcript, "\n"))
		removed(t, c, ref)
	})
	t.Run("delete the folder", func(t *testing.T) {
		c, ref, _ := setup(t, `["a.txt"]`)
		refused(t)
		if err := os.RemoveAll(filepath.Dir(ref)); err != nil {
			t.Fatal(err)
		}
		removed(t, c, ref)
	})
	t.Run("a day later", func(t *testing.T) {
		c, ref, _ := setup(t, `["a.txt"]`)
		backdate(t, filepath.Join(c.repo, ".entire", "metadata", "s1", "full.jsonl"), 25*time.Hour)
		removed(t, c, ref)
	})
	t.Run("no file changed", func(t *testing.T) {
		c, ref, _ := setup(t, `[]`)
		removed(t, c, ref)
	})
	t.Run("all in a checkpoint", func(t *testing.T) {
		c, ref, transcript := setup(t, `["a.txt"]`)
		c.entireState("s1", `["a.txt"]`, strings.Count(transcript, "\n"))
		removed(t, c, ref)
	})
	t.Run("twice, and Entire is gone after the first time", func(t *testing.T) {
		c, ref, transcript := setup(t, `["a.txt"]`)
		refused(t)
		for _, dir := range []string{".entire", filepath.Join(".git", "entire-sessions")} {
			if err := os.RemoveAll(filepath.Join(c.repo, dir)); err != nil {
				t.Fatal(err)
			}
		}
		refused(t)
		if got := readString(t, ref); got != transcript {
			t.Errorf("transcript = %q, want %q", got, transcript)
		}
	})
	t.Run("the repository was renamed", func(t *testing.T) {
		c, _, _ := setup(t, `["a.txt"]`)
		renamed := filepath.Join(t.TempDir(), "renamed")
		if err := os.Rename(c.repo, renamed); err != nil {
			t.Fatal(err)
		}
		(&capture{t: t, repo: renamed}).enter()
		refused(t)
	})
	t.Run("Entire's copy is behind a link", func(t *testing.T) {
		c, ref, _ := setup(t, `["a.txt"]`)
		dir := filepath.Join(c.repo, ".entire", "metadata", "s1")
		elsewhere := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Rename(dir, elsewhere); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, dir); err != nil {
			t.Skip("no links here:", err)
		}
		removed(t, c, ref)
		if _, err := os.Stat(filepath.Join(elsewhere, "full.jsonl")); err != nil {
			t.Error(err)
		}
	})
	t.Run("from another worktree", func(t *testing.T) {
		c, _, _ := setup(t, `["a.txt"]`)
		git(t, c.repo, "commit", "-q", "--allow-empty", "-m", "x")
		other := filepath.Join(t.TempDir(), "worktree")
		git(t, c.repo, "worktree", "add", "-q", other)
		(&capture{t: t, repo: other}).enter()
		refused(t)
	})
}

// Entire has no copy of a turn that was interrupted, so the raw one stays when the
// session ends. It must not be taken for one that a checkpoint brought back.
func TestUninstallHooks_InterruptedTurnOfAnEndedSession(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
	c.hook(HookNameSessionEnd, "s1", "")
	if got := readString(t, ref); !strings.Contains(got, "SECRET") {
		t.Fatalf("transcript = %q", got)
	}
	for range 2 {
		if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "(s1)") {
			t.Fatalf("error = %v", err)
		}
	}
}

// Devin commits during its turn: the reply is added to the checkpoint afterwards,
// so the transcript has outgrown the size that Entire noted.
func TestUninstallHooks_CommitDuringTheTurnOfAnOpenSession(t *testing.T) {
	for name, tc := range map[string]struct {
		pending string
		refused bool
	}{"checkpoint is complete": {`[]`, false}, "checkpoint waits for the end": {`["c1"]`, true}} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
			putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
			if _, err := c.stop("s1"); err != nil {
				t.Fatal(err)
			}
			state := fmt.Appendf(nil, `{"checkpoint_transcript_size":10,"checkpoint_transcript_start":%d,"turn_checkpoint_ids":%s}`,
				strings.Count(readString(t, ref), "\n"), tc.pending)
			path := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, state, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := New().UninstallHooks(); (err != nil) != tc.refused {
				t.Errorf("error = %v, want one: %t", err, tc.refused)
			}
		})
	}
}

func TestUninstallHooks_LeavesTheTargetOfALink(t *testing.T) {
	c := newRepo(t)
	target := t.TempDir()
	kept := filepath.Join(target, "kept")
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(c.repo, ".git", transcriptSubdir)); err != nil {
		t.Skip(err)
	}
	if err := New().UninstallHooks(); err == nil {
		t.Error("the link was not reported")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Error(err)
	}
}

// A turn whose process was killed never ends. It must not block removal for good.
func TestUninstallHooks_TurnThatNeverStopped(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "SECRET")
	if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "(s1)") {
		t.Fatalf("error = %v, want one that names the session", err)
	}
	backdate(t, ref, 25*time.Hour)
	if err := New().UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	if left := c.copies("SECRET"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// The same if the content was cleared before, by another session's hook.
func TestUninstallHooks_ClearedTurnThatNeverStopped(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "SECRET")
	backdate(t, ref, 25*time.Hour)
	if err := expireTurns(ref, false); err != nil {
		t.Fatal(err)
	}
	if tn := readTurn(ref); tn == nil || !tn.Open {
		t.Fatalf("turn = %+v, want one that is still open", tn)
	}
	if err := New().UninstallHooks(); err != nil {
		t.Fatal(err)
	}
}

// Only the line count shows what is saved. Entire also sets fully_condensed on a
// review session whose last turn, which changed no file, is in no checkpoint.
func TestUninstallHooks_OnlyTheLineCountShowsWhatIsSaved(t *testing.T) {
	for state, saved := range map[string]bool{
		`{"kind":"agent_review","fully_condensed":true,"checkpoint_ids":["a1"],"checkpoint_transcript_start":1}`: false,
		`{"kind":"agent_review","fully_condensed":true,"checkpoint_ids":["a1"]}`:                                 false,
		`{"checkpoint_transcript_start":LINES}`:                                                                  true,
		`{"checkpoint_transcript_start":LINES,"turn_checkpoint_ids":["a1"]}`:                                     false,
	} {
		t.Run(state, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "SECRET")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			c.checkpoint(ref)
			records, err := readRecords(ref)
			if err != nil || len(records) < 2 {
				t.Fatal(len(records), err)
			}
			state := strings.Replace(state, "LINES", strconv.Itoa(len(records)), 1)
			if err := os.WriteFile(filepath.Join(c.repo, ".git", "entire-sessions", "s1.json"), []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := New().UninstallHooks(); (err == nil) != saved {
				t.Errorf("error = %v, want saved %t", err, saved)
			}
		})
	}
}

// Events that no hook has added to the transcript yet are work, too.
func TestUninstallHooks_OnlyEvents(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "SECRET")
	if err := removeIfPresent(ref); err != nil {
		t.Fatal(err)
	}
	if !hasEvents(ref) {
		t.Fatal("the prompt is not among the events")
	}
	if err := New().UninstallHooks(); err == nil {
		t.Error("nothing stopped the removal")
	}
	if left := c.copies("SECRET"); len(left) != 1 {
		t.Errorf("the only record is in %v", left)
	}
}

// A hook that is running may be about to record more.
func TestUninstallHooks_SessionInUse(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "SECRET")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	unlock, ok := lockSession(ref, 0)
	if !ok {
		t.Fatal("not locked")
	}
	if err := New().UninstallHooks(); err == nil {
		t.Error("nothing stopped the removal")
	}
	unlock()
	if err := New().UninstallHooks(); err != nil {
		t.Error(err)
	}
}

// Sessions that were read from Devin's store, which is gone since.
func TestUninstallHooks_StoreIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*capture, string)
		saved  bool
	}{
		"not saved":   {func(*capture, string) {}, false},
		"checkpoint":  {func(c *capture, ref string) { c.checkpoint(ref) }, true},
		"a day later": {func(c *capture, ref string) { backdate(c.t, ref, 25*time.Hour) }, true},
		"no content":  {func(c *capture, ref string) { c.empty(ref) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := dataDir(t)
			db := newStore(t, dir, "cli")
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
			putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
			if _, err := c.stop("s1"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("DELETE FROM sessions"); err != nil {
				t.Fatal(err)
			}
			tc.change(c, ref)
			if err := New().UninstallHooks(); (err == nil) != tc.saved {
				t.Errorf("error = %v, want saved %t", err, tc.saved)
			}
		})
	}
}

func (c *capture) empty(ref string) {
	c.t.Helper()
	records, err := readRecords(ref)
	if err != nil {
		c.t.Fatal(err)
	}
	for i := range records {
		records[i] = records[i].clear()
	}
	if err := writeRecords(ref, records); err != nil {
		c.t.Fatal(err)
	}
}

func TestUninstallHooks_NamesFiveSessionsInOrder(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	for _, id := range []string{"s6", "s3", "s1", "s5", "s2", "s4"} {
		c.prompt(id, "p1", "ask")
		c.send(HookNameStop, stopPayload(id, "p1", "done"))
	}
	for range 20 {
		if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "6 Devin session(s) (s1, s2, s3, s4, s5, ...)") {
			t.Fatalf("error = %v", err)
		}
	}
}

// Earlier versions of this agent kept their transcripts in .entire/tmp/devin.
func TestUninstallHooks_EarlierTranscripts(t *testing.T) {
	data, err := encodeRecords([]record{{ID: "u1", Role: roleUser, Text: "SECRET"}})
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	state := func(format string, args ...any) func(*capture, string) {
		return func(c *capture, id string) {
			dir := filepath.Join(c.repo, ".git", "entire-sessions")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				c.t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, id+".json"), fmt.Appendf(nil, format, args...), 0o600); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	index := func(records ...record) func(*capture, string) { // of this version, once the turn is saved
		return func(c *capture, id string) {
			ref, err := sessionRefForID(id)
			if err != nil {
				c.t.Fatal(err)
			}
			data, err := encodeRecords(records)
			if err != nil {
				c.t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(ref), 0o700); err != nil {
				c.t.Fatal(err)
			}
			if err := os.WriteFile(sibling(ref, indexExt), data, 0o600); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	for name, tt := range map[string]struct {
		prepare func(*capture, string)
		age     time.Duration
		kept    bool
	}{
		"in a checkpoint":    {prepare: state(`{"checkpoint_transcript_size":%d,"checkpoint_transcript_start":1}`, len(text))},
		"attached":           {prepare: state(`{"checkpoint_transcript_start":1}`)},
		"captured since":     {prepare: index(record{ID: "u1", Role: roleCleared})},
		"left out since":     {prepare: index(record{ID: "u1", Role: roleWithheld}), kept: true},
		"old":                {age: 25 * time.Hour},
		"not saved":          {prepare: state(`{"transcript_path":"/r/.entire/tmp/devin/s1.jsonl"}`), kept: true},
		"unknown and new":    {kept: true},
		"partly in a commit": {prepare: state(`{"checkpoint_transcript_size":3,"checkpoint_transcript_start":1}`), kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			path := filepath.Join(c.repo, ".entire", "tmp", "devin", "s1.jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(c, "s1")
			}
			if tt.age > 0 {
				backdate(t, path, tt.age)
			}
			if err := New().UninstallHooks(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(path); (err == nil) != tt.kept {
				t.Errorf("kept = %t, want %t", err == nil, tt.kept)
			}
		})
	}
}

// A repository can ship links at these paths.
func TestUninstallHooks_EarlierTranscriptsBehindALink(t *testing.T) {
	for link, rest := range map[string]string{".entire": "tmp/devin", ".entire/tmp": "devin", ".entire/tmp/devin": ""} {
		t.Run(link, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			target := t.TempDir()
			kept := filepath.Join(target, rest, "kept.jsonl")
			if err := os.MkdirAll(filepath.Dir(kept), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(kept, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			backdate(t, kept, 25*time.Hour)
			path := filepath.Join(c.repo, filepath.FromSlash(link))
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Skip(err)
			}
			_ = New().UninstallHooks()
			if _, err := os.Lstat(kept); err != nil {
				t.Error(err)
			}
		})
	}
}

// The refusal names a command to paste the ID into.
func TestUninstallHooks_QuotesTheSessionID(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.prompt("$(x)", "p1", "SECRET")
	c.send(HookNameStop, stopPayload("$(x)", "p1", "done"))
	dir := filepath.Join(c.repo, ".git", "entire-sessions") // Entire's state has the ID as it is
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "$(x).json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "('$(x)')") {
		t.Errorf("error = %v", err)
	}
}

// A checkpoint of one turn says nothing about the next.
func TestUninstallHooks_KeepsATurnAfterTheCheckpoint(t *testing.T) {
	for name, attached := range map[string]bool{"commit": false, "attach": true} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.hook(HookNameUserPromptSubmit, "s1", "one")
			putChain(t, db, "s1", userMsg("u1", "one"), assistantMsg("a1", "FIRST"))
			if _, err := c.stop("s1"); err != nil {
				t.Fatal(err)
			}
			save := func() {
				c.checkpoint(ref)
				if attached { // Entire notes only the lines
					state := fmt.Appendf(nil, `{"checkpoint_transcript_start":%d}`, strings.Count(readString(t, ref), "\n"))
					if err := os.WriteFile(entireStatePath(ref), state, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			save()
			c.hook(HookNameUserPromptSubmit, "s1", "two")
			putChain(t, db, "s1", userMsg("u1", "one"), assistantMsg("a1", "FIRST"), userMsg("u2", "two"), assistantMsg("a2", "SECOND"))
			if _, err := c.stop("s1"); err != nil {
				t.Fatal(err)
			}
			if err := New().UninstallHooks(); err == nil {
				t.Error("an unsaved turn did not stop the removal")
			}
			if got := readString(t, ref); !strings.Contains(got, "SECOND") {
				t.Fatalf("transcript = %q", got)
			}
			save()
			if err := New().UninstallHooks(); err != nil {
				t.Errorf("after the turn was saved: %v", err)
			}
		})
	}
}

// Entire names its files after the ID, this agent after a changed one.
func TestSessionIDThatIsNoFileName_IsFoundElsewhere(t *testing.T) {
	const id = "amber kite"
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, id, "")
	ref := c.hook(HookNameUserPromptSubmit, id, "ask")
	putChain(t, db, id, userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
	if _, err := c.stop(id); err != nil {
		t.Fatal(err)
	}
	if stored, err := sessionIsStored(sessionIDFromRef(ref)); err != nil || !stored {
		t.Errorf("in Devin's store = %t, %v", stored, err)
	}
	if stored, err := sessionIsStored(safePathSessionID("another one")); err != nil || stored {
		t.Errorf("an unknown session: in Devin's store = %t, %v", stored, err)
	}

	info, err := os.Stat(ref)
	if err != nil {
		t.Fatal(err)
	}
	if savedByEntire(ref, info) {
		t.Error("saved before Entire had a copy")
	}
	if err := os.MkdirAll(entireStateDir(ref), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entireStatePath(ref), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(entireStatePath(ref), filepath.Join(entireStateDir(ref), id+".json")); err != nil {
		t.Fatal(err)
	}
	c.saveStoredCopy(id, "x")
	if !savedByEntire(ref, info) {
		t.Error("Entire's copy was not found")
	}
}

// A line that cannot be read may be anything, also something new.
func TestInIndex_DamagedLines(t *testing.T) {
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	data, err := encodeRecords([]record{{ID: "u1", Role: roleCleared}, record{}.clear()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling(ref, indexExt), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !inIndex(ref, []record{{ID: "u1", Role: roleUser}}) {
		t.Error("a message in the index is not found there")
	}
	if inIndex(ref, decodeRecords([]byte("{damaged\n"))) {
		t.Error("a damaged line counts as removed before")
	}
}

// entireState writes what Entire knows about a session of this worktree.
func (c *capture) entireState(sessionID, filesTouched string, start int) {
	c.t.Helper()
	path := filepath.Join(c.repo, ".git", "entire-sessions", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		c.t.Fatal(err)
	}
	state := fmt.Appendf(nil, `{"worktree_path":%q,"files_touched":%s,"checkpoint_transcript_start":%d}`, c.repo, filesTouched, start)
	if err := os.WriteFile(path, state, 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func TestUninstallHooks_RecoverOpenTurnFromStore(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "OUR-REPLY"), userMsg("u2", "unrelated"), assistantMsg("a2", "OTHER-REPLY"))
	if err := New().UninstallHooks(); err == nil || !strings.Contains(err.Error(), "(s1)") {
		t.Fatalf("error = %v, want a warning naming the interrupted session", err)
	}
	data, err := os.ReadFile(ref)
	if err != nil || !strings.Contains(string(data), "OUR-REPLY") || strings.Contains(string(data), "OTHER-REPLY") {
		t.Fatalf("expected only our interrupted turn: %s, %v", data, err)
	}
}

func TestWritesOutsideWorktree(t *testing.T) {
	root := newRepo(t).repo
	git(t, root, "commit", "-q", "--allow-empty", "-m", "initial")
	other := filepath.Join(t.TempDir(), "other worktree")
	git(t, root, "worktree", "add", "-q", other, "-b", "linked")
	relative, err := filepath.Rel(root, other)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"here.txt":                                false,
		filepath.Join(root, "nested", "file"):     false,
		filepath.Join(relative, "dirty"):          true,
		filepath.Join(other, "dirty"):             true,
		filepath.Join(other+"-two", "scratch.py"): false,
		filepath.Join(t.TempDir(), "notes.py"):    false,
	} {
		if got := wroteOutside(root, []record{{Files: []string{name}}}); got != want {
			t.Errorf("wroteOutside(%q, %q) = %t, want %t", root, name, got, want)
		}
	}
	for alias, dir := range map[string]string{"current": root, "linked": other} {
		path := filepath.Join(t.TempDir(), alias)
		if err := os.Symlink(dir, path); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		got := wroteOutside(root, []record{{Files: []string{filepath.Join(path, "removed", "file")}}})
		if got != (dir == other) {
			t.Errorf("write through %s symlink classified as linked = %t", alias, got)
		}
	}
}
