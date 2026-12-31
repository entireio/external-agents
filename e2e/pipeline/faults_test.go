//go:build e2e

package pipeline

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/external-agents/e2e/pipeline/simdevin"
)

// A fault breaks one thing at one moment. Everything works again after it, so
// nothing excuses a turn that is missing from the next checkpoint.
type fault struct {
	name  string
	event string // during the hooks of this event
	// store makes Devin's store unreadable: "missing" or "locked".
	store string
	// kill ends the CLI with SIGKILL at its call number call to the agent: "before"
	// the agent runs, "during" its work, or "after" it.
	kill string
	verb string // counts only calls with this command, or "any"
	call int
}

func (f fault) String() string {
	if f.kill != "" {
		return fmt.Sprintf("%s: killed %s %s call %d", f.event, f.kill, f.verb, f.call)
	}
	return f.event + ": store " + f.store
}

// breakStore makes the store unreadable until the function it returns is called.
func breakStore(t *testing.T, s *simdevin.Session, how string) (repair func()) {
	t.Helper()
	dir := filepath.Dir(s.StorePath())
	switch how {
	case "missing":
		must(t, os.Rename(dir, dir+"-gone"))
		return func() { must(t, os.Rename(dir+"-gone", dir)) }
	case "locked":
		db, err := sql.Open("sqlite", s.StorePath())
		must(t, err)
		db.SetMaxOpenConns(1)
		for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=DELETE", "BEGIN EXCLUSIVE"} {
			_, err := db.Exec(q)
			must(t, err)
		}
		return func() {
			_, err := db.Exec("ROLLBACK")
			must(t, err, db.Close())
		}
	}
	t.Fatalf("no way to break a store called %q", how)
	return nil
}

// killer puts a script in front of the agent that can kill the CLI which called it.
// The function it returns arms it for one call, counted from the next one.
func (w *world) killer() (arm func(verb string, call int, when string), fired func() bool) {
	w.t.Helper()
	bin := filepath.Join(w.root, "killer")
	order, calls := filepath.Join(bin, "order"), filepath.Join(bin, "calls")
	script := `#!/bin/sh
real='` + filepath.Join(binDir, "entire-agent-devin") + `'
if read -r verb call when 2>/dev/null <'` + order + `'; then
	case $verb in any | "$1") echo "$*" >>'` + calls + `' ;; *) exec "$real" "$@" ;; esac
	if [ "$(wc -l <'` + calls + `')" -eq "$call" ] && mv '` + order + `' '` + order + `.done' 2>/dev/null; then
		case $when in
		after) "$real" "$@" >/dev/null ;;
		during)
			exec 3<&0
			"$real" "$@" <&3 >/dev/null &
			for i in $(seq 200); do
				ls '` + filepath.Join(w.repo, ".git", "entire-devin") + `'/*.claim >/dev/null 2>&1 && break
				sleep 0.02
			done
			kill -9 $!
			;;
		esac
		kill -9 $PPID
		exit 137
	fi
fi
exec "$real" "$@"
`
	must(w.t, os.Mkdir(bin, 0o755), os.WriteFile(filepath.Join(bin, "entire-agent-devin"), []byte(script), 0o755))
	for i, v := range w.env {
		if strings.HasPrefix(v, "PATH=") {
			w.env[i] = "PATH=" + bin + ":" + strings.TrimPrefix(v, "PATH=")
		}
	}
	arm = func(verb string, call int, when string) {
		_ = os.Remove(calls)
		must(w.t, os.WriteFile(order, []byte(fmt.Sprintln(verb, call, when)), 0o600))
	}
	return arm, func() bool {
		_, err := os.Stat(order + ".done")
		_ = os.Remove(order)
		return err == nil
	}
}

func faults() []fault {
	var all []fault
	for _, event := range []string{"UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
		for _, store := range []string{"missing", "locked"} {
			all = append(all, fault{event: event, store: store})
		}
		if runtime.GOOS == "windows" { // the killer is a shell script
			continue
		}
		verb, last := "parse-hook", 1
		if os.Getenv("E2E_FAULTS") == "all" {
			verb, last = "any", 6
		}
		for call := 1; call <= last; call++ {
			for _, kill := range []string{"before", "after"} {
				all = append(all, fault{event: event, kill: kill, verb: verb, call: call})
			}
		}
		if event == "UserPromptSubmit" {
			all = append(all, fault{event: event, store: "locked", kill: "during", verb: "parse-hook", call: 1})
		}
	}
	return all
}

// Combines each fault with each place that hooks can come from, and with what
// people do next.
func TestPipeline_FaultsLoseNoTurn(t *testing.T) {
	t.Parallel()
	hooks := pluginHooks(t)
	for _, f := range faults() {
		for _, from := range []string{"repository", "plugin", "both"} {
			for _, next := range []string{"commit", "exit", "esc", "resume", "uninstall"} {
				if f.event == "SessionEnd" && next == "commit" || f.event == "Stop" && next == "esc" {
					continue // the event isn't part of it
				}
				t.Run(fmt.Sprintf("%s/%s/%s", f, from, next), func(t *testing.T) {
					t.Parallel()
					w := newWorld(t)
					arm, fired := func(string, int, string) {}, func() bool { return true }
					if f.kill != "" {
						arm, fired = w.killer()
					}
					if from == "plugin" {
						must(t, os.Remove(filepath.Join(w.repo, ".devin", "hooks.v1.json")))
					}
					w.git("add", "-A")
					w.git("commit", "-q", "-m", "enable entire")
					s := w.session(id)
					if from != "repository" {
						s.PluginHooks = hooks
					}
					must(t, s.Start("startup"))
					turn(t, s, "HEALTHY-PROMPT", "a.txt", "HEALTHY-REPLY")
					w.commit("healthy")

					hit, killed := false, f.kill == ""
					s.Before = func(event string) func() {
						if event != f.event || hit {
							return nil
						}
						hit = true
						repair := func() {}
						if f.store != "" {
							repair = breakStore(t, s, f.store)
						}
						if f.kill != "" {
							arm(f.verb, f.call, f.kill)
						}
						return func() {
							repair()
							killed = killed || fired()
						}
					}
					must(t, s.Prompt("FAULT-PROMPT"), s.Write("b.txt", "b\n"))
					want := []string{"FAULT-PROMPT"}
					if next != "esc" {
						must(t, s.Reply("FAULT-REPLY"), s.Stop())
						want = append(want, "FAULT-REPLY")
					}
					if next != "commit" {
						must(t, s.End())
					}
					if !hit {
						t.Fatal("the fault never happened, so this test proves nothing")
					}
					if !killed {
						t.Skipf("the CLI makes fewer than %d calls to the agent here", f.call)
					}
					remove := func() (string, error) {
						return w.try(w.repo, filepath.Join(binDir, "entire"), "agent", "remove", "devin")
					}
					switch next {
					case "resume":
						must(t, s.Start("resume"))
						turn(t, s, "NEXT-PROMPT", "c.txt", "NEXT-REPLY")
						want = append(want, "NEXT-PROMPT", "NEXT-REPLY")
					case "uninstall":
						if out, err := remove(); err == nil || !strings.Contains(out, id) {
							t.Errorf("LOST: removal didn't stop and name the session (error: %v):\n%s", err, clip(out))
							return
						}
					}

					w.git("add", "-A")
					w.git("commit", "-q", "-m", "after the fault")
					if w.trailer("HEAD") == "" {
						t.Fatal("LOST: the commit is not linked")
					}
					c := w.checkpointOf("HEAD").session(t, id)
					if next == "commit" && f.event == "Stop" && f.store != "" && strings.Contains(c.Compact, "[Entire] This turn is incomplete") {
						// The turn couldn't be read when it ended, and the checkpoint says so. It
						// has to be in the next one.
						turn(t, s, "NEXT-PROMPT", "c.txt", "NEXT-REPLY")
						c = w.commit("next").session(t, id)
						wantIn(t, "next checkpoint", c.scoped(t), append(want, "NEXT-PROMPT", "NEXT-REPLY")...)
						return
					}
					for _, text := range want {
						if n := strings.Count(c.Compact, `"text":"`+text+`"`); n != 1 {
							t.Errorf("%s: the checkpoint holds %s %d times, want 1. It has a notice: %t\n%s",
								map[bool]string{true: "DOUBLE", false: "LOST"}[n > 1], text, n, strings.Contains(c.Compact, "[Entire]"), clip(c.Compact))
						}
					}
					if n := strings.Count(c.Prompts, "FAULT-PROMPT"); n != 1 {
						t.Errorf("PROMPTS: prompt.txt holds the prompt %d times, want 1:\n%s", n, c.Prompts)
					}
					if n := strings.Count(c.scoped(t), "HEALTHY-"); n != 0 {
						t.Errorf("SCOPE: the earlier turn counts again:\n%s", clip(c.scoped(t)))
					}
					if next == "uninstall" {
						if out, err := remove(); err != nil {
							t.Errorf("REMOVE: removal still stops, with all work in checkpoints:\n%s", out)
						}
					}
				})
			}
		}
	}
}
