package devin

import (
	"os"
	"path/filepath"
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
