//go:build e2e

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func silent(string) int { return 0 }

func (w *world) agentRemove() (string, error) {
	return w.try(w.repo, filepath.Join(binDir, "entire"), "agent", "remove", "devin")
}

// state is the CLI's own record of a session.
func (w *world) state(id string) map[string]any {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.repo, ".git", "entire-sessions", id+".json"))
	must(w.t, err)
	state := map[string]any{}
	must(w.t, json.Unmarshal(data, &state))
	return state
}

// The work of a session can be in another worktree than the one it runs in.
func TestPipeline_RemovalCountsLinkedWorktrees(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"a.txt", "../linked/a.txt"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			w.git("worktree", "add", "-q", "-b", "linked", filepath.Join(w.root, "linked"))
			s := w.session(id)
			must(t, s.Start("startup"))
			turn(t, s, "NOT-COMMITTED", path, "LAST-REPLY")
			must(t, s.End())
			if out, err := w.agentRemove(); err == nil || !strings.Contains(out, id) {
				t.Errorf("removal didn't stop and name the session (error: %v):\n%s", err, out)
			}
		})
	}
}

// Tools leave files that nobody commits. The conversation is saved all the same.
// A file that Devin made itself can be work that the user forgot to commit.
func TestPipeline_GeneratedFileDoesNotBlockRemoval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, command string
		ended, blocks bool
	}{
		{"generated", "sh build.sh", true, false},
		{"generated, session open", "sh build.sh", false, false},
		{"named in a command", "echo x > report.md", true, true},
		{"named, then deleted", "echo x > report.md && rm report.md", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			must(t, os.WriteFile(filepath.Join(w.repo, "build.sh"), []byte("mkdir __pycache__ && echo x > __pycache__/a.pyc\n"), 0o644))
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			must(t, s.Start("startup"), s.Prompt("SAVED-PROMPT"), s.Write("a.py", "a = 1\n"),
				s.Exec(tc.command), s.Reply("SAVED-REPLY"), s.Stop())
			if tc.ended {
				must(t, s.End())
			}
			w.git("add", "a.py")
			w.git("commit", "-q", "-m", "work")
			wantIn(t, "checkpoint", w.checkpointOf("HEAD").session(t, id).Compact, "SAVED-PROMPT", "SAVED-REPLY")
			out, err := w.agentRemove()
			if (err != nil) != tc.blocks {
				t.Errorf("removal stops: %t, want %t:\n%s", err != nil, tc.blocks, out)
			}
		})
	}
}

// Devin has had two stores. The newer copy of a session decides where it belongs.
func TestPipeline_ImportOfASessionInTwoStores(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	elsewhere := filepath.Join(w.root, "other")
	for _, copy := range []struct{ store, id, repo string }{
		{"cli-next", "moved-in", elsewhere}, {"cli-next", "moved-out", w.repo},
		{"cli", "moved-in", w.repo}, {"cli", "moved-out", elsewhere},
	} {
		if copy.store == "cli" && copy.id == "moved-in" {
			time.Sleep(1100 * time.Millisecond) // the stores have times in seconds
		}
		s := w.session(copy.id)
		s.Store, s.Repo, s.Deliver = copy.store, copy.repo, silent
		must(t, s.Start("startup"))
		turn(t, s, copy.id+"-PROMPT", filepath.Join("..", filepath.Base(w.repo), copy.id+".txt"), "REPLY")
	}
	w.entire("import", "devin")
	saved := w.saved()
	wantIn(t, "saved", saved, "moved-in-PROMPT")
	wantNotIn(t, "saved", saved, "moved-out-PROMPT")
}

// Importing again, by name or all, must not change what is there already.
func TestPipeline_RepeatedImportChangesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Deliver = silent
	must(t, s.Start("startup"))
	// Only a named import takes the first turn, which changed nothing.
	must(t, s.Prompt("TALK-PROMPT"), s.Reply("TALK-REPLY"), s.Stop())
	time.Sleep(1100 * time.Millisecond)
	turn(t, s, "WORK-PROMPT", "a.txt", "WORK-REPLY")
	w.entire("import", "devin")
	w.entire("import", "devin", "--session", id, "--force")
	summary := func() string {
		state := w.state(id)
		data, err := json.Marshal([]any{state["checkpoint_ids"], state["token_usage"]})
		must(t, err)
		return string(data)
	}
	first := summary()
	wantIn(t, "state", first, `"input_tokens":300`)
	for _, args := range [][]string{{}, {"--session", id, "--force"}} {
		w.entire(append([]string{"import", "devin"}, args...)...)
		if again := summary(); again != first {
			t.Errorf("import devin %v changed the session\nfrom %s\nto   %s", args, first, again)
		}
	}
}

// The store can be away when somebody commits after the session. That must not cost
// the turns captured before it.
func TestPipeline_CommitWithoutStoreAfterTheSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		how     string
		prepare bool // something else asks the agent for the transcript as well
		pending bool // the commit has a turn that is not in a checkpoint yet
	}{
		{"", true, false}, {"missing", false, false}, {"locked", false, false}, {"missing", true, false}, {"locked", true, false},
		{"", false, true}, {"missing", false, true}, {"locked", false, true},
	} {
		how := tc.how
		t.Run(fmt.Sprintf("store=%s,prepare=%t,pending=%t", how, tc.prepare, tc.pending), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := w.session(id)
			must(t, s.Start("startup"))
			turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
			w.commit("first")
			if tc.pending {
				turn(t, s, "PENDING-PROMPT", "a.txt", "PENDING-REPLY")
			}
			must(t, s.End())
			repair := func() {}
			if how != "" {
				repair = breakStore(t, s, how)
			}
			must(t, os.WriteFile(filepath.Join(w.repo, "a.txt"), []byte("by hand\n"), 0o600))
			w.git("commit", "-q", "-a", "-m", "by hand")
			agent := exec.Command(filepath.Join(binDir, "entire-agent-devin"), "prepare-transcript", "--session-ref", filepath.Join(w.repo, ".git", "entire-devin", id+".jsonl"))
			agent.Dir, agent.Env = w.repo, append(w.env[:len(w.env):len(w.env)], "ENTIRE_REPO_ROOT="+w.repo)
			if tc.prepare {
				_ = agent.Run() // it may fail, but not do damage
			}
			repair()
			must(t, s.Start("resume"))
			turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
			c := w.commit("second").session(t, id)
			wantIn(t, "transcript", c.Compact, "FIRST-PROMPT", "FIRST-REPLY", "SECOND-PROMPT", "SECOND-REPLY")
			wantNotIn(t, "transcript", c.Compact, "[Entire]")
			wantNotIn(t, "second", c.scoped(t), "FIRST-")
			if tc.pending {
				wantIn(t, "transcript", c.Compact, "PENDING-PROMPT", "PENDING-REPLY")
			}
			wantIn(t, "prompt.txt", c.Prompts, "SECOND-PROMPT")
			wantNotIn(t, "prompt.txt", c.Prompts, "FIRST-PROMPT")
		})
	}
}

// Only Claude Code's hooks are installed, and Devin runs them too. Saying no to an
// attach must not stop them from recording what comes later.
func TestPipeline_DeclinedAttachKeepsForwardedHooks(t *testing.T) {
	t.Parallel()
	for _, declined := range []bool{false, true} {
		t.Run(fmt.Sprintf("declined=%t", declined), func(t *testing.T) {
			t.Parallel()
			w := newBareWorld(t)
			w.entire("enable", "--agent", "claude-code", "--telemetry=false")
			w.enableExternalAgents()
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			s.Deliver = silent
			must(t, s.Start("startup"))
			turn(t, s, "EARLIER-PROMPT", "a.txt", "EARLIER-REPLY")
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "earlier")
			if declined {
				out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "session", "attach", id, "--agent", "devin")
				if err == nil {
					t.Fatalf("attached without a yes:\n%s", out)
				}
			}
			s.Deliver = nil
			turn(t, s, "LATER-PROMPT", "b.txt", "LATER-REPLY")
			w.git("add", "-A")
			if prompt := w.state(id)["last_prompt"]; prompt != "LATER-PROMPT" {
				t.Errorf("the last recorded prompt is %v", prompt)
			}
		})
	}
}

// Without a store, hooks are all there is. The CLI takes no more than 10 MB from one.
func TestPipeline_HugeHookPayloadLeavesATrace(t *testing.T) {
	t.Parallel()
	for _, mb := range []int{8, 11} {
		t.Run(fmt.Sprintf("%dMB", mb), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := w.cloud()
			must(t, s.Start("startup"), s.Prompt("HUGE-PROMPT"), s.Write("a.txt", "a\n"),
				s.ToolOutput("exec", strings.Repeat("0123456789abcde\n", mb<<16)), s.Reply("HUGE-REPLY"), s.Stop())
			c := w.commit("huge").session(t, id)
			wantIn(t, "checkpoint", c.Compact, "HUGE-PROMPT", "HUGE-REPLY")
			before, _, _ := strings.Cut(c.Compact, "HUGE-REPLY")
			if !strings.Contains(before, `"name":"exec"`) && !strings.Contains(c.Compact, "too l") && !strings.Contains(c.Compact, "one event here") {
				t.Errorf("a tool call is missing, and nothing says so:\n%s", clip(c.Compact))
			}
		})
	}
}

// The first of two Stop hooks dies in the CLI, after the agent has answered.
func TestPipeline_SecondStopEndsTheTurn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the killer is a shell script")
	}
	w := newWorld(t)
	arm, fired := w.killer()
	s := w.session(id)
	s.PluginHooks = pluginHooks(t)
	must(t, s.Start("startup"), s.Prompt("PROMPT"), s.Write("a.txt", "a\n"), s.Reply("REPLY"))
	arm("parse-hook", 1, "after")
	must(t, s.Stop())
	if !fired() {
		t.Fatal("nothing was killed, so this test proves nothing")
	}
	if phase := w.state(id)["phase"]; phase != "idle" {
		t.Errorf("the turn is over, but the session is %v", phase)
	}
}

// A hook that stood still for a while, as when a laptop sleeps, no longer has the
// lock. It must not take away the lock of the hook that got it since.
func TestPipeline_StalledHookLeavesTheLockOfTheNext(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs kill -STOP")
	}
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("PROMPT"), s.Write("a.txt", "a\n"))
	repair := breakStore(t, s, "locked") // a hook waits for the store while it has the lock
	lock := filepath.Join(w.repo, ".git", "entire-devin", id+".jsonl.lock")
	if found, _ := filepath.Glob(filepath.Join(filepath.Dir(lock), "*.lock")); len(found) > 0 {
		t.Fatalf("a lock is left over: %v", found)
	}
	start := func(tool string) *exec.Cmd {
		cmd := exec.Command(filepath.Join(binDir, "entire-agent-devin"), "parse-hook", "--hook", "stop")
		cmd.Dir, cmd.Env = w.repo, append(w.env[:len(w.env):len(w.env)], "ENTIRE_REPO_ROOT="+w.repo)
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":%q,"prompt_id":%q,"hook_event_name":"Stop","last_assistant_message":%q}`, id, id+"-prompt-1", tool))
		must(t, cmd.Start())
		return cmd
	}
	// has waits for a lock that is not the one in old.
	has := func(old os.FileInfo) os.FileInfo {
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			found, _ := filepath.Glob(filepath.Join(filepath.Dir(lock), "*.lock"))
			if len(found) != 1 {
				continue
			}
			lock = found[0]
			if info, err := os.Stat(lock); err == nil && (old == nil || time.Since(info.ModTime()) < 10*time.Second) {
				return info
			}
		}
		t.Fatal("no hook got the lock, so this test proves nothing")
		return nil
	}
	first := start("one")
	held := has(nil)
	must(t, exec.Command("kill", "-STOP", fmt.Sprint(first.Process.Pid)).Run())
	past := time.Now().Add(-time.Minute)
	must(t, os.Chtimes(lock, past, past))
	second := start("two")
	has(held)
	must(t, exec.Command("kill", "-STOP", fmt.Sprint(second.Process.Pid)).Run())
	repair()
	must(t, exec.Command("kill", "-CONT", fmt.Sprint(first.Process.Pid)).Run())
	_ = first.Wait()
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("the second hook still works on the session, but its lock is gone: %v", err)
	}
	must(t, exec.Command("kill", "-CONT", fmt.Sprint(second.Process.Pid)).Run())
	_ = second.Wait()
}

// With a service account, setup.sh stands in front of the CLI and signs in first. A
// slow sign-in must not cost the prompt. E2E_DEVIN_SETUP names the script, which is
// in entireio/skills.
func TestPipeline_SlowSignInKeepsThePrompt(t *testing.T) {
	t.Parallel()
	setup := os.Getenv("E2E_DEVIN_SETUP")
	if setup == "" {
		t.Skip("E2E_DEVIN_SETUP is not set")
	}
	script, err := os.ReadFile(setup)
	must(t, err)
	var plugin struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string
				Timeout int
			}
		}
	}
	data, err := os.ReadFile(pluginHooks(t))
	must(t, err, json.Unmarshal(data, &plugin))
	hook := plugin.Hooks["UserPromptSubmit"][0].Hooks[0]
	// It takes the request and never answers.
	over := make(chan bool)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-over }))
	defer server.Close()
	defer close(over)
	w := newWorld(t)
	prefix := filepath.Join(w.root, "prefix")
	lib := filepath.Join(prefix, "lib", "entire-devin")
	// The script keeps tokens and failures in a folder for each user ID. This one is
	// made up, so that the developer's own stays out of it.
	user := fmt.Sprintf("test-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = os.RemoveAll("/dev/shm/entire-devin-" + user) })
	must(t, os.MkdirAll(filepath.Join(lib, "bin"), 0o755), os.MkdirAll(filepath.Join(prefix, "bin"), 0o755),
		os.WriteFile(filepath.Join(lib, "bin", "entire-devin"), script, 0o755),
		os.Symlink(filepath.Join(lib, "bin", "entire-devin"), filepath.Join(prefix, "bin", "entire")),
		os.Symlink(filepath.Join(binDir, "entire"), filepath.Join(lib, "bin", "entire")),
		os.WriteFile(filepath.Join(lib, "sign-in"), []byte("service_account=svc_test\nauth_url="+server.URL+"\n"), 0o600),
		os.WriteFile(filepath.Join(prefix, "bin", "id"), []byte("#!/bin/sh\necho "+user+"\n"), 0o755),
		os.WriteFile(filepath.Join(prefix, "bin", "devin-oidc"), []byte("#!/bin/sh\ntouch '"+w.root+"/asked'\nsleep 13\necho made.up.token\n"), 0o755))
	ca := filepath.Join(w.root, "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(hook.Timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", hook.Command)
	cmd.Dir = w.repo
	cmd.Env = append(w.env[:len(w.env):len(w.env)], "PATH="+filepath.Join(prefix, "bin")+":"+binDir+":"+systemPath(), "DEVIN_PROJECT_DIR="+w.repo, "CURL_CA_BUNDLE="+ca)
	cmd.Stdin = strings.NewReader(`{"session_id":"` + id + `","prompt_id":"p1","hook_event_name":"UserPromptSubmit","prompt":"SLOW-PROMPT"}`)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &out, time.Second
	began := time.Now()
	err = cmd.Run()
	t.Logf("the hook took %s of its %d s: %v %s", time.Since(began).Round(time.Second), hook.Timeout, err, out.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Error("Devin ended the hook at its time limit")
	}
	// The set-up has to be one where Entire does sign in, whether or not a hook does.
	asked := func() bool { _, err := os.Stat(filepath.Join(w.root, "asked")); return err == nil }
	if !asked() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		other := exec.CommandContext(ctx, filepath.Join(prefix, "bin", "entire"), "auth", "status")
		other.Dir, other.Env, other.WaitDelay = w.repo, cmd.Env, time.Second
		_ = other.Run()
	}
	if !asked() {
		t.Error("nothing asked for a sign-in, so this test proves nothing")
	}
	if _, err := os.Stat(filepath.Join(w.repo, ".git", "entire-sessions", id+".json")); err != nil {
		t.Errorf("the prompt was not recorded: %v", err)
	}
}

// A session can go on in another worktree before the work in the first is committed.
// Each commit gets its own part, whichever comes first.
func TestPipeline_SessionMovesToAnotherWorktree(t *testing.T) {
	t.Parallel()
	for _, ended := range []bool{true, false} { // closed properly, or killed
		for _, plugin := range []bool{false, true} {
			for _, movedFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("ended=%t,plugin=%t,movedFirst=%t", ended, plugin, movedFirst), func(t *testing.T) {
					t.Parallel()
					w := newWorld(t)
					s := w.session(id)
					if plugin {
						must(t, os.Remove(filepath.Join(w.repo, ".devin", "hooks.v1.json")))
						s.PluginHooks = pluginHooks(t)
					}
					w.git("add", "-A")
					w.git("commit", "-q", "-m", "enable entire")
					linked := &world{t: t, root: w.root, repo: filepath.Join(w.root, "linked"), env: w.env}
					w.git("worktree", "add", "-q", "-b", "linked", linked.repo)
					linked.entire("enable", "--agent", "devin", "--telemetry=false")
					linked.enableExternalAgents()
					if plugin {
						_ = os.Remove(filepath.Join(linked.repo, ".devin", "hooks.v1.json"))
					}
					must(t, s.Start("startup"))
					turn(t, s, "MAIN-PROMPT", "a.txt", "MAIN-REPLY")
					if ended {
						must(t, s.End())
					}
					s.Repo = linked.repo
					must(t, s.Start("resume"))
					turn(t, s, "MOVED-PROMPT", "b.txt", "MOVED-REPLY")
					must(t, s.End())
					commits := map[string]func(){
						"MAIN": func() {
							wantIn(t, "main", w.commit("main").session(t, id).Compact, "MAIN-PROMPT", "MAIN-REPLY")
						},
						"MOVED": func() {
							wantIn(t, "linked", linked.commit("linked").session(t, id).Compact, "MOVED-PROMPT", "MOVED-REPLY")
						},
					}
					order := []string{"MAIN", "MOVED"}
					if movedFirst {
						order = []string{"MOVED", "MAIN"}
					}
					for _, name := range order {
						commits[name]()
					}
				})
			}
		}
	}
}

// Turns often end with the same words. The last reply can reach Devin's store after
// the hook that names it, and an earlier turn's must not be taken for it.
func TestPipeline_LateReplyWithTheWordsOfAnEarlierOne(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			must(t, s.Start("startup"))
			turn(t, s, "FIRST-PROMPT", "a.txt", "Done.")
			must(t, s.Prompt("SECOND-PROMPT"), s.Write("b.txt", "b\n"), s.Exec("echo SECOND-OUTPUT"))
			if late {
				must(t, s.Note("Done."), s.Stop())
			} else {
				must(t, s.Reply("Done."), s.Stop())
			}
			wantIn(t, "checkpoint", w.commit("work").session(t, id).Compact, "FIRST-PROMPT", "SECOND-PROMPT", "SECOND-OUTPUT")
		})
	}
}
