package devin

import (
	"os"
	"path/filepath"
	"testing"
)

// Without hooks nothing would ever remove what was captured, so uninstalling does.
func TestUninstallHooks_RemovesCapturedSessions(t *testing.T) {
	for name, installed := range map[string]bool{"with hooks": true, "without a hooks file": false} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			git(t, c.repo, "commit", "-q", "--allow-empty", "-m", "x")
			other := filepath.Join(t.TempDir(), "worktree")
			git(t, c.repo, "worktree", "add", "-q", other)
			c.prompt("s1", "p1", "SECRET")
			(&capture{t: t, repo: other}).enter().prompt("s2", "p1", "SECRET")
			c.enter()
			if installed {
				if _, err := New().InstallHooks(false, false); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := New().UninstallHooks(); err != nil {
					t.Fatal(err)
				}
				if left := c.copies("SECRET"); len(left) != 0 {
					t.Errorf("raw content is left in %v", left)
				}
			}
			if _, err := os.Lstat(filepath.Join(c.repo, ".git", transcriptSubdir)); !os.IsNotExist(err) {
				t.Errorf("the folder is still there: %v", err)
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
