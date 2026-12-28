//go:build e2e

package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The commands that read or continue a session know Devin's, before and after a commit.
func TestPipeline_CommandsOnASession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "enable entire")
	before := w.saved()
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "COMMAND-PROMPT", "a.txt", "COMMAND-REPLY")
	must(t, s.End())

	wantIn(t, "session list", w.entire("session", "list"), "Devin", id, "COMMAND-PROMPT")
	wantIn(t, "what the next commit saves", w.entire("checkpoint", "list", "--pending", "--no-pager"), id, "a.txt")
	wantIn(t, "clean --dry-run", w.entire("clean", "--dry-run"), id, "not yet committed")
	if w.saved() != before {
		t.Error("a session without a commit was saved to a checkpoint")
	}

	cp := w.commit("one")
	for _, command := range [][]string{
		{"session", "info", id, "--json"}, {"session", "tokens", id, "--json"}, {"checkpoint", "tokens", cp.ID, "--json"},
		{"blame", "a.txt", "--json"}, {"why", "a.txt:1", "--json"},
	} {
		wantIn(t, command[0]+" "+command[1], w.entire(command...), `"agent": "Devin"`, id, "sim-model")
	}
	wantIn(t, "checkpoint explain", w.entire("checkpoint", "explain", cp.ID, "--no-pager"), id, "COMMAND-PROMPT", "a.txt", "COMMAND-REPLY")
	wantIn(t, "session resume", w.entire("session", "resume", "main", "--force"), "devin -r "+id)
	w.entire("session", "stop", id, "--force")
	wantIn(t, "stopped session", w.entire("session", "list"), "ended")
}

func TestPipeline_RefusedPushSendsTheCheckpointLater(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	remote := filepath.Join(w.root, "remote.git")
	w.git("init", "-q", "--bare", remote)
	w.git("remote", "add", "origin", remote)
	refuse := filepath.Join(remote, "hooks", "pre-receive")
	must(t, os.WriteFile(refuse, []byte("#!/bin/sh\ncat >/dev/null\nexit 1\n"), 0o755))
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "REFUSED-PROMPT", "a.txt", "ok")
	cp := w.commit("one")
	if out, err := w.try(w.repo, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("the push went through, so this test proves nothing:\n%s", out)
	}
	must(t, os.Remove(refuse))
	w.git("push", "origin", "main")
	got, err := w.try(remote, "git", "show", cp.Ref+":0/transcript.jsonl")
	must(t, err)
	wantIn(t, "remote", got, "REFUSED-PROMPT")
}

// A session can move to another worktree, and with the user's agreement to
// another repository. The next commit there has what was said before the move.
func TestPipeline_AdoptedSessionIsInTheNextCommit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "enable entire")
	at := func(dir string) *world {
		moved := *w
		moved.repo = filepath.Join(w.root, dir)
		return &moved
	}
	worktree, other := at("other worktree"), at("other repo")
	w.git("worktree", "add", "-q", "-b", "side", worktree.repo)
	must(t, os.Mkdir(other.repo, 0o755))
	other.git("init", "-q", "-b", "main")
	other.git("config", "user.name", "Pipeline")
	other.git("config", "user.email", "pipeline@test.local")
	other.git("commit", "-q", "--allow-empty", "-m", "initial commit")
	other.entire("enable", "--agent", "devin", "--telemetry=false")
	for _, target := range []*world{worktree, other} {
		must(t, os.MkdirAll(filepath.Join(target.repo, ".entire"), 0o755))
		target.enableExternalAgents()
	}
	for name, tc := range map[string]struct {
		target *world
		asks   bool
	}{"to-worktree": {worktree, false}, "to-repository": {other, true}} {
		s := w.session(name)
		must(t, s.Start("startup"))
		turn(t, s, "BEFORE-MOVING-"+name, name+".txt", "REPLY-"+name)
		must(t, os.WriteFile(filepath.Join(tc.target.repo, "moved.txt"), []byte(name), 0o600))
		before := tc.target.saved()
		adopt := []string{"session", "adopt", name, "--from", w.repo}
		out, err := w.try(tc.target.repo, filepath.Join(binDir, "entire"), adopt...)
		if err == nil {
			t.Errorf("%s: moved without a yes:\n%s", name, out)
		}
		wantIn(t, name, out, "--force")
		if strings.Contains(out, "whole conversation") != tc.asks {
			t.Errorf("%s: whether it says what goes along: want %t\n%s", name, tc.asks, out)
		}
		if tc.target.saved() != before {
			t.Errorf("%s: something was saved without a yes", name)
		}
		tc.target.entire(append(adopt, "--force")...)
		got := tc.target.commit("work").session(t, name)
		wantIn(t, name, got.Full, "BEFORE-MOVING-"+name, "REPLY-"+name)

		s.Repo = tc.target.repo
		turn(t, s, "AFTER-MOVING-"+name, name+"-2.txt", "ok")
		wantIn(t, name, tc.target.commit("more").session(t, name).Full, "AFTER-MOVING-"+name)
	}
}
