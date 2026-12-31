//go:build e2e

package pipeline

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

// On macOS sh is bash 3.2, which reports a crashed command itself. Newer versions
// do that only when they are not called sh, so here sh is a script that starts bash.
func TestPipeline_CrashingCLIStaysSilent(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	must(t, err)
	w := newWorld(t)
	bin := filepath.Join(w.root, "crashing")
	must(t, os.Mkdir(bin, 0o755),
		os.WriteFile(filepath.Join(bin, "sh"), []byte("#!/usr/bin/env bash\nexec bash \"$@\"\n"), 0o755),
		os.WriteFile(filepath.Join(bin, "entire"), []byte("#!/bin/sh\nkill -SEGV $$\n"), 0o755))
	s := w.session(id)
	s.Env = append(append([]string{}, w.env...), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	s.Shell, s.PluginHooks = bash, pluginHooks(t)
	must(t, s.Start("startup"))
	turn(t, s, "CRASH-PROMPT", "a.txt", "ok")
	must(t, s.End())
	sources := map[string]bool{}
	for _, h := range s.HookLog {
		sources[h.Source] = true
		if h.Err != nil || h.Output != "" {
			t.Errorf("%s hook of %s: err=%v output=%q, want silence", h.Event, h.Source, h.Err, h.Output)
		}
	}
	if !sources["devin"] || !sources["plugin"] {
		t.Fatalf("hooks ran only from %v, so this test proves nothing", sources)
	}
}

// Removing Entire before committing is the wrong order. The guide says how to get
// the turn into a checkpoint after all.
func TestPipeline_WrongOrderRemovalCanBeRepaired(t *testing.T) {
	t.Parallel()
	for _, noStore := range []bool{false, true} {
		t.Run(fmt.Sprintf("noStore=%t", noStore), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.noStore = noStore
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			if noStore {
				s.DataHome = ""
			}
			must(t, s.Start("startup"))
			turn(t, s, "SAVED-ALREADY", "b.txt", "ok")
			w.commit("a saved turn, which must not vouch for the next one")
			turn(t, s, "WRONG-ORDER", "a.txt", "LAST-REPLY")
			out, _ := w.try(w.repo, filepath.Join(binDir, "entire"), "disable", "--uninstall", "--force")
			if _, err := os.Stat(filepath.Join(w.repo, ".entire")); err == nil {
				t.Fatalf("Entire is still set up, so this test proves nothing:\n%s", out)
			}

			w.entire("enable", "--agent", "devin", "--telemetry=false")
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "work")
			if got := w.trailer("HEAD"); got == "" { // the guide's last step
				w.entire("session", "attach", id, "--agent", "devin", "--force")
			}
			wantIn(t, "repaired", w.checkpointOf("HEAD").session(t, id).Compact, "WRONG-ORDER", "LAST-REPLY")

			// Now nothing is lost by removing Entire.
			w.entire("disable", "--uninstall", "--force")
			if left, _ := filepath.Glob(filepath.Join(w.repo, ".git", "entire-devin", "*.jsonl")); len(left) > 0 {
				t.Errorf("removal left %v", left)
			}
			hooks, err := os.ReadFile(filepath.Join(w.repo, ".devin", "hooks.v1.json"))
			if err == nil && strings.Contains(string(hooks), "entire") {
				t.Errorf("removal left hooks:\n%s", hooks)
			}
		})
	}
}

// The same after the session has ended, which is when most people remove a tool. The
// working copy is gone by then and only Entire's own copy has the turn, so removal
// stops and names the session, and the steps in its message save the turn.
func TestPipeline_RemovalNamesAnEndedSessionThatIsNotSaved(t *testing.T) {
	t.Parallel()
	disable, remove := []string{"disable", "--uninstall", "--force"}, []string{"agent", "remove", "devin"}
	for _, tc := range []struct {
		name    string
		command []string
		noStore bool
		stopped bool // with Esc, so that Devin reports no end of the turn
		plugin  bool // hooks come only from Devin's plugin
	}{
		{"disable", disable, false, false, false},
		{"disable without a store", disable, true, false, false},
		{"agent remove", remove, false, false, false},
		{"disable after Esc", disable, false, true, false},
		{"agent remove after Esc", remove, false, true, false},
		{"disable with the plugin's hooks", disable, false, false, true},
		{"agent remove with the plugin's hooks", remove, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.noStore = tc.noStore
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			if tc.noStore {
				s.DataHome = ""
			}
			if tc.plugin {
				must(t, os.Remove(filepath.Join(w.repo, ".devin", "hooks.v1.json")))
				s.PluginHooks = pluginHooks(t)
			}
			must(t, s.Start("startup"))
			if tc.stopped {
				must(t, s.Prompt("NOT-COMMITTED"), s.Write("a.txt", "a\n"), s.Reply("LAST-REPLY"))
			} else {
				turn(t, s, "NOT-COMMITTED", "a.txt", "LAST-REPLY")
			}
			must(t, s.End())
			out, err := w.try(w.repo, filepath.Join(binDir, "entire"), tc.command...)
			if err == nil || !strings.Contains(out, id) {
				t.Fatalf("removal didn't stop and name the session with an uncommitted turn (error: %v):\n%s", err, out)
			}

			if tc.command[0] == "disable" { // Entire's own state is gone, so the message has more steps.
				// The CLI says to run it again. That must not delete what the steps need.
				again, err := w.try(w.repo, filepath.Join(binDir, "entire"), tc.command...)
				t.Logf("second time (error: %v):\n%s", err, clip(again))
				w.entire("enable", "--agent", "devin", "--telemetry=false")
			}
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "work")
			if w.trailer("HEAD") == "" {
				w.entire("session", "attach", id, "--agent", "devin", "--force")
			}
			wantIn(t, "saved", w.checkpointOf("HEAD").session(t, id).Compact, "NOT-COMMITTED", "LAST-REPLY")

			// A session that is saved doesn't stop it.
			w.entire(tc.command...)
		})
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
	s.Env = append(append([]string{}, w.env...), "PATH="+old+string(os.PathListSeparator)+systemPath())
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
	w.env = append(w.env, "PATH="+binDir+string(os.PathListSeparator)+systemPath())
	wantIn(t, "plugin list", w.entire("plugin", "list"), "No plugins installed")
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "NO-PLUGINS-PROMPT", "a.txt", "NO-PLUGINS-REPLY")
	c := w.commit("no plugins").session(t, id)
	wantIn(t, "compact", c.Compact, "NO-PLUGINS-PROMPT", "NO-PLUGINS-REPLY")
}

// The guide's steps, where only Devin's plugin has the hooks.
func TestPipeline_GuideRemovesPluginOnlyRepository(t *testing.T) {
	t.Parallel()
	for _, saved := range []string{"commit", "attach", "attach after a killed turn", "attach after a killed turn that committed"} {
		t.Run(saved, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			must(t, os.Remove(filepath.Join(w.repo, ".devin", "hooks.v1.json")))
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			s.PluginHooks = pluginHooks(t)
			must(t, s.Start("startup"))
			if strings.HasSuffix(saved, "that committed") {
				must(t, s.Prompt("LAST-PROMPT"), s.Write("b.txt", "b\n"), s.Exec("git add b.txt && git commit -q -m first"),
					s.Write("a.txt", "a\n"), s.Reply("LAST-REPLY"))
			} else if strings.HasSuffix(saved, "killed turn") {
				turn(t, s, "FIRST-PROMPT", "b.txt", "FIRST-REPLY")
				w.git("add", "b.txt")
				w.git("commit", "-q", "-m", "first")
				must(t, s.Prompt("LAST-PROMPT"), s.Write("a.txt", "a\n"), s.Reply("LAST-REPLY"))
			} else {
				turn(t, s, "LAST-PROMPT", "a.txt", "LAST-REPLY")
				must(t, s.End())
			}

			enable := []string{"enable", "--agent", "devin", "--telemetry=false"}
			w.entire(enable...)
			if out, err := w.agentRemove(); err == nil || !strings.Contains(out, id) {
				t.Fatalf("removal didn't stop and name the session (error: %v):\n%s", err, out)
			}
			w.git("add", "a.txt")
			if saved == "commit" {
				w.git("commit", "-q", "-m", "work")
				w.entire(enable...)
			} else {
				w.git("commit", "-q", "-m", "work")
				w.git("commit", "-q", "--allow-empty", "-m", "Save Devin session")
				w.entire("session", "attach", id, "--agent", "devin", "--force")
				must(t, os.RemoveAll(filepath.Join(w.repo, ".git", "entire-devin")))
			}
			kept := ""
			for _, rev := range strings.Fields(w.git("log", "--format=%H", "-3")) {
				if w.trailer(rev) != "" {
					kept += w.checkpointOf(rev).session(t, id).Compact
				}
			}
			wantIn(t, "saved", kept, "LAST-PROMPT", "LAST-REPLY")
			if out, err := w.agentRemove(); err != nil {
				t.Fatalf("removal refused a saved session: %v\n%s", err, out)
			}
			w.entire("disable", "--uninstall", "--force")
			if _, err := os.Stat(filepath.Join(w.repo, ".git", "entire-devin")); err == nil {
				t.Error("working files are left")
			}
			t.Logf("left in the working tree:\n%s", w.git("status", "--short"))
		})
	}
}
