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
