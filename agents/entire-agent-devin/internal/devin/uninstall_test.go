package devin

import (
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
				if err == nil || !strings.Contains(err.Error(), filepath.Dir(ref)) || !strings.Contains(err.Error(), "1 Devin session") {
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

// Devin's store still has these, or a checkpoint had them.
func TestUninstallHooks_RemovesWhatIsStoredElsewhere(t *testing.T) {
	t.Setenv(maxTranscriptEnv, "52428800")
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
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

// Entire 0.14.1 cannot get a session from Devin's store when attaching it.
func TestUninstallHooks_KeepsWhatOldEntireCannotFetch(t *testing.T) {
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
	metadata := filepath.Join(c.repo, ".entire", "metadata", "s1")
	if err := os.MkdirAll(metadata, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metadata, "full.jsonl"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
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
