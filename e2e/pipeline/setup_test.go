//go:build e2e

package pipeline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const userHooks = `{
  "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "echo mine && true", "timeout": 7}]}],
  "PreToolUse": [{"matcher": "exec", "hooks": [{"type": "command", "command": "./guard.sh <in >out"}]}]
}
`

func TestPipeline_UserHooksSurviveInstallAndUninstall(t *testing.T) {
	t.Parallel()
	w := newBareWorld(t)
	path := filepath.Join(w.repo, ".devin", "hooks.v1.json")
	must(t, os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(userHooks), 0o644))
	w.entire("enable", "--agent", "devin", "--telemetry=false")
	w.enableExternalAgents()
	installed, err := os.ReadFile(path)
	must(t, err)
	wantIn(t, "installed hooks", string(installed), "echo mine && true", `"timeout": 7`, "./guard.sh <in >out", "hooks devin stop")

	w.entire("agent", "remove", "devin")
	left, err := os.ReadFile(path)
	must(t, err)
	if canonical(t, left) != canonical(t, []byte(userHooks)) {
		t.Errorf("after uninstall the user's hooks changed:\n%s", left)
	}
}

func TestPipeline_UninstallLeavesNoHooks(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.entire("agent", "remove", "devin")
	data, err := os.ReadFile(filepath.Join(w.repo, ".devin", "hooks.v1.json"))
	if err == nil && strings.TrimSpace(string(data)) != "{}" {
		t.Errorf("hooks left behind:\n%s", data)
	}
}

func TestPipeline_MissingCLIDoesNotBreakDevin(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	for i, kv := range w.env {
		if strings.HasPrefix(kv, "PATH=") {
			s.Env = append(append([]string{}, w.env[:i]...), w.env[i+1:]...)
			s.Env = append(s.Env, "PATH=/usr/bin:/bin")
		}
	}
	must(t, s.Start("startup"))
	turn(t, s, "NO-CLI-PROMPT", "a.txt", "ok")
	if len(s.HookLog) == 0 {
		t.Fatal("no hook ran, so this test proves nothing")
	}
	for _, h := range s.HookLog {
		if h.Err != nil || h.Output != "" {
			t.Errorf("%s hook: err=%v output=%q, want silence", h.Event, h.Err, h.Output)
		}
	}
}

func TestPipeline_DisabledCapturesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.entire("disable")
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "DISABLED-PROMPT", "a.txt", "ok")
	w.git("add", "a.txt")
	w.git("commit", "-q", "-m", "while disabled")
	if got := w.trailer("HEAD"); got != "" {
		t.Errorf("captured checkpoint %s while disabled", got)
	}
	if out, _ := w.try(w.repo, "grep", "-rl", "DISABLED-PROMPT", ".entire", ".git"); out != "" {
		t.Errorf("the prompt was stored while disabled:\n%s", out)
	}
}

func canonical(t *testing.T, data []byte) string {
	t.Helper()
	var v any
	must(t, json.Unmarshal(data, &v))
	out, err := json.Marshal(v)
	must(t, err)
	return string(out)
}

// An Entire CLI that doesn't know Devin exits 1 or 2, and Devin reads exit 2 as
// "block this action".
func TestPipeline_CLIThatRejectsDevinDoesNotBlockIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	old, called := filepath.Join(w.root, "old"), filepath.Join(w.root, "called")
	script := "#!/bin/sh\necho x >>'" + called + "'\necho 'Unknown agent \"devin\"' >&2\nexit 2\n"
	must(t, os.Mkdir(old, 0o755), os.WriteFile(filepath.Join(old, "entire"), []byte(script), 0o755))
	s.Env = append(append([]string{}, w.env...), "PATH="+old+":/usr/bin:/bin")
	must(t, s.Start("startup"))
	turn(t, s, "OLD-CLI-PROMPT", "a.txt", "ok")
	if _, err := os.Stat(called); err != nil {
		t.Fatal("no hook reached the old CLI, so this test proves nothing")
	}
	for _, h := range s.HookLog {
		if h.Err != nil || h.Output != "" {
			t.Errorf("%s hook: err=%v output=%q, want silence", h.Event, h.Err, h.Output)
		}
	}
}

// Before 0.11.6 the CLI wrote external agents' transcripts as empty entries, so
// a checkpoint looked complete and held nothing. Turning capture on is the last
// moment to say so.
func TestPipeline_CLITooOldIsRefused(t *testing.T) {
	t.Parallel()
	w := newBareWorld(t)
	agent := filepath.Join(binDir, "entire-agent-devin")
	install := func(version string) (string, error) {
		return w.try(w.repo, "env", "ENTIRE_REPO_ROOT="+w.repo, "ENTIRE_CLI_VERSION="+version, agent, "install-hooks")
	}
	for _, version := range []string{"0.11.6", "0.14.1", "1.0.0", "dev"} {
		if out, err := install(version); err != nil {
			t.Errorf("CLI %s was refused: %v\n%s", version, err, out)
		}
	}
	must(t, os.RemoveAll(filepath.Join(w.repo, ".devin")))
	for _, version := range []string{"0.9.12", "0.11.5"} {
		out, err := install(version)
		if err == nil || !strings.Contains(out, "0.11.6") {
			t.Errorf("CLI %s: err=%v, want a refusal that names 0.11.6:\n%s", version, err, clip(out))
		}
	}
	if _, err := os.Stat(filepath.Join(w.repo, ".devin", "hooks.v1.json")); err == nil {
		t.Error("hooks were installed for a CLI that would store empty transcripts")
	}
}

// The home folder is below a regular file, so nothing can be written there, not
// even by root, whom permission bits don't stop.
func TestPipeline_UnwritableHomeStillCaptures(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	file := filepath.Join(w.root, "file")
	must(t, os.WriteFile(file, nil, 0o600))
	home := filepath.Join(file, "home")
	w.env = append(w.env, "HOME="+home, "XDG_CACHE_HOME="+filepath.Join(home, "cache"),
		"ENTIRE_CONFIG_DIR="+filepath.Join(home, "config"), "ENTIRE_DATA_DIR="+filepath.Join(home, "data"),
		"ENTIRE_TOKEN_STORE_PATH="+filepath.Join(home, "tokens.json"), "ENTIRE_TEST_AUTH_STORE_FILE="+filepath.Join(home, "auth.json"))
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("HOME-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("echo HOME-OUTPUT"), s.Reply("HOME-REPLY"), s.Stop())
	c := w.commit("no home").session(t, id)
	wantIn(t, "compact", c.Compact, "HOME-PROMPT", "HOME-OUTPUT", "HOME-REPLY")
}

func TestPipeline_WithoutBrainOrGraph(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.env = append(w.env, "PATH="+binDir+":/usr/bin:/bin")
	wantIn(t, "plugin list", w.entire("plugin", "list"), "No plugins installed")
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "NO-PLUGINS-PROMPT", "a.txt", "NO-PLUGINS-REPLY")
	c := w.commit("no plugins").session(t, id)
	wantIn(t, "compact", c.Compact, "NO-PLUGINS-PROMPT", "NO-PLUGINS-REPLY")
}
