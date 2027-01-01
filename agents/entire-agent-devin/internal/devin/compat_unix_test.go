//go:build !windows

package devin

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReclaimProbeWritableForNFS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	probe, err := openLock(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.WriteAt([]byte("123"), 0); err != nil {
		t.Fatalf("exclusive NFS locks require a writable descriptor: %v", err)
	}
}

func TestWritesOutsideWithOlderGit(t *testing.T) {
	root := newRepo(t).repo
	git(t, root, "commit", "-q", "--allow-empty", "-m", "initial")
	other := filepath.Join(t.TempDir(), "other worktree")
	git(t, root, "worktree", "add", "-q", other, "-b", "linked")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := `#!/bin/sh
for arg do
    if [ "$arg" = "-z" ]; then exit 129; fi
done
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for dir, want := range map[string]bool{root: false, other: true, t.TempDir(): false} {
		file := filepath.Join(dir, "example.txt")
		if got := wroteOutside(root, []record{{Files: []string{file}}}); got != want {
			t.Errorf("wroteOutside(%q, %q) = %t, want %t", root, file, got, want)
		}
	}
}
