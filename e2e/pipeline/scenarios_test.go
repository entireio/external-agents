//go:build e2e

package pipeline

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/e2e/pipeline/simdevin"
)

const id = "amber-kite"

// turn runs one whole turn that writes path.
func turn(t *testing.T, s *simdevin.Session, prompt, path, reply string) {
	t.Helper()
	must(t, s.Prompt(prompt), s.Write(path, prompt+"\n"), s.Reply(reply), s.Stop())
}

func TestPipeline_SecondCheckpointHoldsOnlyItsOwnTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	first := w.commit("first").session(t, id)
	turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
	second := w.commit("second").session(t, id)

	wantIn(t, "first", first.scoped(t), "FIRST-PROMPT", "FIRST-REPLY")
	wantIn(t, "second", second.scoped(t), "SECOND-PROMPT", "SECOND-REPLY")
	wantNotIn(t, "second", second.scoped(t), "FIRST-PROMPT", "FIRST-REPLY")
	wantNotIn(t, "second prompt.txt", second.Prompts, "FIRST-PROMPT")
	if got := second.Meta.TokenUsage; got.Calls != 2 || got.Input != 200 || got.Output != 20 || got.CacheRead != 2000 {
		t.Errorf("second checkpoint must count only its own 2 model calls, got %+v", got)
	}
	if got := strings.Join(second.Meta.FilesTouched, ","); got != "b.txt" {
		t.Errorf("second files_touched = %q, want b.txt", got)
	}
	if second.Meta.Model != "sim-model" {
		t.Errorf("model = %q", second.Meta.Model)
	}
}

func TestPipeline_CommitsMidTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("MID-PROMPT"), s.Write("a.txt", "a\n"),
		s.Exec("git add -A && git commit -qm one"), s.Write("b.txt", "b\n"),
		s.Exec("git add -A && git commit -qm two"), s.Reply("AFTER-COMMITS"), s.Stop())
	one, two := w.checkpointOf("HEAD~1"), w.checkpointOf("HEAD")
	if one.ID == two.ID {
		t.Fatalf("two commits share checkpoint %s", one.ID)
	}
	wantIn(t, "one", one.session(t, id).Compact, "MID-PROMPT", "a.txt")
	wantIn(t, "two", two.session(t, id).Compact, "MID-PROMPT", "b.txt", "AFTER-COMMITS")
}

func TestPipeline_ResumeKeepsLinesAndScope(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "BEFORE-RESUME", "a.txt", "ok")
	must(t, s.End())
	w.commit("before")
	must(t, s.Start("resume"))
	turn(t, s, "AFTER-RESUME", "b.txt", "RESUMED-REPLY")
	c := w.commit("after").session(t, id)
	wantIn(t, "after", c.scoped(t), "AFTER-RESUME", "RESUMED-REPLY")
	wantNotIn(t, "after", c.scoped(t), "BEFORE-RESUME")
	wantNotIn(t, "after", c.Compact, "[Entire]")
	if n := strings.Count(c.Compact, "BEFORE-RESUME"); n == 0 {
		t.Error("the resumed session lost its earlier turn")
	}
}

func TestPipeline_InterruptedTurnIsNotLost(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	// No Stop: Devin does not fire it for an interrupted turn.
	must(t, s.Start("startup"), s.Prompt("INTERRUPTED-PROMPT"), s.Write("a.txt", "a\n"))
	turn(t, s, "NEXT-PROMPT", "b.txt", "ok")
	c := w.commit("both").session(t, id)
	wantIn(t, "checkpoint", c.Compact, "INTERRUPTED-PROMPT", "NEXT-PROMPT", "a.txt", "b.txt")
}

// Devin fires no Stop after Esc, and /exit ends the session. The commit that
// follows has to be linked to the work of that turn.
func TestPipeline_CommitAfterInterruptedAndClosedSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		noStore bool
		copies  int // of each hook, as with the plugin's and the repository's
		atOnce  bool
	}{
		{"store", false, 1, false},
		{"no store", true, 1, false},
		{"two sets of hooks", false, 2, false},
		{"two sets of hooks at once", false, 2, true},
		{"no store, two sets of hooks at once", true, 2, true},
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
			s.Deliver, s.AtOnce = func(string) int { return tc.copies }, tc.atOnce
			must(t, s.Start("startup"), s.Prompt("INTERRUPTED-PROMPT"), s.Write("a.txt", "INTERRUPTED-WORK\n"), s.End())
			c := w.commit("after the session").session(t, id)
			wantIn(t, "checkpoint", c.Compact, "INTERRUPTED-PROMPT", "a.txt")
		})
	}
}

func TestPipeline_CommitAfterInterruptedTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("INTERRUPTED-PROMPT"), s.Write("a.txt", "INTERRUPTED-WORK\n"))
	c := w.commit("without a stop").session(t, id)
	wantIn(t, "checkpoint", c.Compact, "INTERRUPTED-PROMPT", "a.txt")
}

func TestPipeline_CompactionKeepsEarlierMessages(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "BEFORE-COMPACTION", "a.txt", "ok")
	w.commit("before")
	must(t, s.Prompt("DURING-COMPACTION"), s.Compact("SUMMARY-TEXT"), s.Write("b.txt", "b\n"), s.Reply("AFTER-COMPACTION"), s.Stop())
	c := w.commit("after").session(t, id)
	wantIn(t, "whole transcript", c.Compact, "BEFORE-COMPACTION", "AFTER-COMPACTION")
	wantIn(t, "scoped", c.scoped(t), "AFTER-COMPACTION")
	wantNotIn(t, "scoped", c.scoped(t), "BEFORE-COMPACTION")
	wantNotIn(t, "prompt.txt", c.Prompts, "SUMMARY-TEXT")
}

// A long turn can be compacted before it ends, even more than once. Nothing has
// read its first part from the store by then.
func TestPipeline_CompactionInsideATurn(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("interrupted=%t,linked=%t", interrupted, linked), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				s := w.session(id)
				s.Unlinked = !linked
				must(t, s.Start("startup"))
				turn(t, s, "EARLIER-PROMPT", "z.txt", "EARLIER-REPLY")
				w.commit("earlier")
				must(t, s.Prompt("LONG-PROMPT"), s.Write("a.txt", "a\n"), s.Reply("PART-ONE"),
					s.Compact("SUMMARY-ONE"), s.Reply("PART-TWO"), s.Compact("SUMMARY-TWO"), s.Reply("PART-THREE"))
				if interrupted {
					turn(t, s, "NEXT-PROMPT", "b.txt", "NEXT-REPLY")
				} else {
					must(t, s.Stop())
				}
				got := w.commit("long turn").session(t, id).scoped(t)
				wantNotIn(t, "scoped", got, "EARLIER-REPLY", "SUMMARY-")
				if linked {
					wantIn(t, "scoped", got, "LONG-PROMPT", "PART-ONE", "PART-TWO", "PART-THREE")
					wantNotIn(t, "scoped", got, "not captured", "incomplete")
				} else if !strings.Contains(got, "PART-ONE") && !strings.Contains(got, "incomplete") && !strings.Contains(got, "not captured") {
					t.Errorf("the start of the turn is missing and nothing says so:\n%s", clip(got))
				}
				if interrupted {
					wantIn(t, "scoped", got, "NEXT-PROMPT", "NEXT-REPLY")
				}
			})
		}
	}
}

// Devin runs a subagent in the same session. Its steps, and those of the model that
// writes a compaction summary, are in Devin's store but are not the conversation.
func TestPipeline_SubagentThatEdits(t *testing.T) {
	t.Parallel()
	for _, lag := range []time.Duration{0, time.Second} {
		t.Run(fmt.Sprintf("lag=%s", lag), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := w.session(id)
			s.SubagentLag = lag
			must(t, s.Start("startup"), s.Prompt("ASK-FOR-HELP"),
				s.Subagent("SUB-TASK", "SUB-STEP", "sub.txt", "sub\n", "SUB-REPORT"), s.Reply("MAIN-REPLY"), s.Stop())
			c := w.commit("with help").session(t, id)
			wantIn(t, "compact", c.Compact, "ASK-FOR-HELP", "SUB-TASK", "SUB-REPORT", "MAIN-REPLY", "A subagent worked here")
			wantNotIn(t, "full", c.Full, "SUB-STEP", "SIM-SUBAGENT-SYSTEM", "SUBAGENT-MODEL")
			if n := strings.Count(c.Compact, "A subagent worked here"); n != 1 {
				t.Errorf("the subagent is mentioned %d times", n)
			}
			if !slices.Contains(c.Meta.FilesTouched, "sub.txt") {
				t.Errorf("files = %v, want the subagent's file", c.Meta.FilesTouched)
			}
			if got := c.Meta.TokenUsage.Calls; got != 2 {
				t.Errorf("%d model calls counted, want Devin's own 2", got)
			}
			must(t, s.Compact("SUMMARY-TEXT"))
			turn(t, s, "LATER-PROMPT", "b.txt", "LATER-REPLY")
			c = w.commit("after a compaction").session(t, id)
			wantIn(t, "compact", c.Compact, "MAIN-REPLY", "LATER-REPLY")
			wantNotIn(t, "full", c.Full, "SUMMARY-TEXT", "SIM-SUMMARIZER", "SUB-STEP")
		})
	}
}

// The transcript is removed when a session ends. By then Devin's store may no
// longer link to the messages from before a compaction.
func TestPipeline_ResumeAfterCompaction(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Unlinked = true
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	w.commit("before")
	must(t, s.Compact("SUMMARY-TEXT"))
	turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
	must(t, s.End(), s.Start("resume"))
	turn(t, s, "THIRD-PROMPT", "c.txt", "THIRD-REPLY")
	c := w.commit("after").session(t, id)
	wantIn(t, "compact", c.Compact, "FIRST-REPLY", "SECOND-REPLY", "THIRD-REPLY")
	wantIn(t, "scoped", c.scoped(t), "SECOND-REPLY", "THIRD-REPLY")
	wantNotIn(t, "scoped", c.scoped(t), "FIRST-REPLY")
}

func TestPipeline_CommitAfterAnInterruptedSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	must(t, s.Prompt("CUT-PROMPT"), s.Write("b.txt", "b\n"), s.Reply("CUT-REPLY"), s.End())
	wantIn(t, "compact", w.commit("after the session").session(t, id).Compact, "FIRST-REPLY", "CUT-PROMPT", "CUT-REPLY")
}

// Whether Devin stores a prompt exactly as hooks receive it is not known.
func TestPipeline_StoredPromptDiffersFromTheHook(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Stored = func(prompt string) string { return prompt + "\n" }
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
	c := w.commit("two turns").session(t, id)
	wantIn(t, "compact", c.Compact, `"text":"FIRST-PROMPT`, `"text":"SECOND-PROMPT`, "SECOND-REPLY")
	wantNotIn(t, "compact", c.Compact, "[Entire]")
}

func TestPipeline_TwoSessionsKeepTheirOwnContent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.session("amber-kite"), w.session("blue-heron")
	b.Store = "cli-next" // Devin Desktop's store
	must(t, a.Start("startup"), b.Start("startup"), a.Prompt("ALPHA-PROMPT"), b.Prompt("BRAVO-PROMPT"),
		a.Write("a.txt", "a\n"), b.Write("b.txt", "b\n"), a.Stop(), b.Stop())
	cp := w.commit("both")
	ca, cb := cp.session(t, "amber-kite"), cp.session(t, "blue-heron")
	wantIn(t, "a", ca.Compact, "ALPHA-PROMPT")
	wantNotIn(t, "a", ca.Compact, "BRAVO-PROMPT")
	wantIn(t, "b", cb.Compact, "BRAVO-PROMPT")
	wantNotIn(t, "b", cb.Compact, "ALPHA-PROMPT")
}

func TestPipeline_UnicodeSurvives(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	text := "修复登录 🚀 naïve <b>&amp;</b> \u2028 end"
	must(t, s.Start("startup"), s.Prompt(text), s.Write("a.txt", "a\n"), s.Reply("好的 ✅"), s.Stop())
	c := w.commit("unicode").session(t, id)
	wantIn(t, "prompt.txt", c.Prompts, "修复登录 🚀 naïve <b>&amp;</b>")
	wantIn(t, "compact", c.Compact, "修复登录 🚀 naïve", "好的 ✅")
}

func TestPipeline_LargeAndBinaryOutput(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("BIG-PROMPT"), s.Write("a.txt", "a\n"),
		s.ToolOutput("exec", strings.Repeat("filler line of output\n", 200_000)+"BIG-OUTPUT-END"),
		s.ToolOutput("exec", "BINARY-START\x00\x01\xff\xfeBINARY-END"),
		s.Reply("BIG-REPLY"), s.Stop())
	c := w.commit("big").session(t, id)
	for _, want := range []string{"BIG-PROMPT", "BIG-OUTPUT-END", "BINARY-START", "BINARY-END", "BIG-REPLY"} {
		if !strings.Contains(c.Compact, want) {
			t.Errorf("transcript.jsonl (%d bytes) lost %s", len(c.Compact), want)
		}
	}
}

func TestPipeline_SecretsAreRedacted(t *testing.T) {
	t.Parallel()
	for _, cloud := range []bool{false, true} {
		t.Run(fmt.Sprintf("cloud=%t", cloud), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := w.session(id)
			if cloud {
				s = w.cloud()
			}
			// Made-up values in real formats, split so that secret scanners skip this file.
			token := "ghp_" + "x7Kq2LmN9pRsT4vWyZ1aB3cD5eF6gH8jK0Lm"
			awsKey := "AKIA" + "Q3EGR7TVN5WXKM2J"
			must(t, s.Start("startup"), s.Prompt("SECRET-PROMPT use "+token), s.Write("a.txt", "a\n"),
				s.ToolOutput("exec", "AWS_ACCESS_KEY_ID="+awsKey+"\nGITHUB_TOKEN="+token), s.Reply("KEPT-REPLY "+token), s.Stop())
			cp := w.commit("secret")
			c := cp.session(t, id)
			wantIn(t, "compact", c.Compact, "SECRET-PROMPT", "KEPT-REPLY")
			for name, got := range map[string]string{"full": c.Full, "compact": c.Compact, "prompt.txt": c.Prompts, "metadata": c.RawMeta} {
				wantNotIn(t, name, got, token, awsKey)
			}
			if objects, err := w.try(w.repo, "sh", "-c", "git cat-file --batch-all-objects --batch | grep -acF '"+token+"'"); err == nil {
				t.Errorf("the token is in %s git objects", strings.TrimSpace(objects))
			}
		})
	}
}

// The plugin and the repository normally both bring hooks, so the end is reported twice.
// Real Devin commits during its turn and replies afterwards.
func TestPipeline_NoUnredactedCopyIsLeftBehind(t *testing.T) {
	t.Parallel()
	for _, commit := range []string{"during the turn", "after the turn", "never"} {
		for _, copies := range []int{1, 2} {
			for _, atOnce := range []bool{false, true} {
				t.Run(fmt.Sprintf("commit=%s,copies=%d,atOnce=%t", commit, copies, atOnce), func(t *testing.T) {
					t.Parallel()
					w := newWorld(t)
					s := w.session(id)
					s.AtOnce = atOnce
					s.Deliver = func(string) int { return copies }
					token := "ghp_" + "x7Kq2LmN9pRsT4vWyZ1aB3cD5eF6gH8jK0Lm"
					must(t, s.Start("startup"), s.Prompt("use "+token), s.Write("a.txt", "a\n"))
					if commit == "during the turn" {
						w.commit("secret")
					}
					must(t, s.Reply("done"), s.Stop())
					if commit == "after the turn" {
						w.commit("secret")
					}
					must(t, s.End())
					// Entire's own copy in .entire/metadata waits for a commit, and entire-sessions is
					// the CLI's state. This repository controls neither.
					out, _ := w.try(w.repo, "grep", "-rlaF", "--exclude-dir=metadata", "--exclude-dir=entire-sessions", token, ".entire", ".git")
					if out != "" {
						t.Errorf("an unredacted token is still on disk after the session ended:\n%s", out)
					}
					if commit == "never" {
						got := w.commit("after the session").session(t, id).scoped(t)
						wantIn(t, "a commit after the session", got, "use ", "done")
						wantNotIn(t, "a commit after the session", got, token)
					}
				})
			}
		}
	}
}

func TestPipeline_EnabledInTheMiddleOfASession(t *testing.T) {
	t.Parallel()
	w := newBareWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "OLD-PROMPT", "a.txt", "OLD-REPLY")
	w.entire("enable", "--agent", "devin", "--telemetry=false")
	w.enableExternalAgents()
	turn(t, s, "NEW-PROMPT", "b.txt", "NEW-REPLY")
	c := w.commit("both").session(t, id)
	wantIn(t, "compact", c.Compact, "NEW-PROMPT", "NEW-REPLY", "[Entire]")
	wantNotIn(t, "compact", c.Compact, "OLD-PROMPT", "OLD-REPLY")
}

func TestPipeline_LostHooksLoseNoTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	lost := ""
	s.Deliver = func(event string) int {
		if event == lost {
			return 0
		}
		return 1
	}
	must(t, s.Start("startup"))
	turn(t, s, "ONE", "a.txt", "ONE-REPLY")
	lost = "UserPromptSubmit"
	turn(t, s, "TWO", "b.txt", "TWO-REPLY")
	lost = "Stop"
	turn(t, s, "THREE", "c.txt", "THREE-REPLY")
	lost = ""
	turn(t, s, "FOUR", "d.txt", "FOUR-REPLY")
	c := w.commit("four turns").session(t, id)
	wantIn(t, "compact", c.Compact, "ONE-REPLY", "TWO-REPLY", "THREE-REPLY", "FOUR-REPLY")
}

func TestPipeline_ClaudeHooksAlsoInstalled(t *testing.T) {
	t.Parallel()
	// Devin doesn't document which hooks it runs first.
	for _, claudeFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("claudeFirst=%t", claudeFirst), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.entire("agent", "add", "claude-code")
			s := w.session(id)
			s.ClaudeFirst = claudeFirst
			must(t, s.Start("startup"))
			turn(t, s, "ONCE-PROMPT", "a.txt", "ONCE-REPLY")
			turn(t, s, "NEXT-PROMPT", "b.txt", "NEXT-REPLY")
			claude := false
			for _, h := range s.HookLog {
				claude = claude || h.Source == "claude"
			}
			if !claude {
				t.Fatal("no Claude Code hook ran, so this test proves nothing")
			}
			cp := w.commit("once")
			if len(cp.Sessions) != 1 {
				t.Errorf("one conversation became %d sessions", len(cp.Sessions))
			}
			c := cp.session(t, id)
			if c.Meta.Agent != "Devin" {
				t.Errorf("agent = %q, want Devin", c.Meta.Agent)
			}
			wantIn(t, "scoped", c.scoped(t), "ONCE-PROMPT", "ONCE-REPLY", "NEXT-PROMPT", "NEXT-REPLY")
			for _, prompt := range []string{"ONCE-PROMPT", "NEXT-PROMPT"} {
				if n := strings.Count(c.Prompts, prompt); n != 1 {
					t.Errorf("prompt.txt holds %s %d times, want 1:\n%s", prompt, n, c.Prompts)
				}
			}
		})
	}
}

func TestPipeline_UnreadableStoreIsNotShownAsCaptured(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	w.commit("first")
	must(t, s.Prompt("SECOND-PROMPT"), s.Write("b.txt", "b\n"))
	must(t, os.WriteFile(s.StorePath(), []byte("not a database, damaged on purpose"), 0o600))
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(s.StorePath() + suffix)
	}
	must(t, s.Stop())
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "second")
	if w.trailer("HEAD") == "" {
		return // honestly unlinked
	}
	out := strings.ToLower(w.entire("checkpoint", "explain", w.trailer("HEAD")))
	for _, honest := range []string{"unavailable", "not captured", "incomplete"} {
		if strings.Contains(out, honest) {
			return
		}
	}
	t.Errorf("the second turn was never read, but nothing says so:\n%s", clip(out))
}

func TestPipeline_WithoutALocalStore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"), s.Prompt("CLOUD-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("echo CLOUD-OUTPUT"), s.Reply("CLOUD-REPLY"), s.Stop())
	c := w.commit("cloud").session(t, id)
	wantIn(t, "compact", c.Compact, "CLOUD-PROMPT", "CLOUD-OUTPUT", "CLOUD-REPLY", "[Entire] This turn is incomplete")
	// The hook events hold everything unredacted, and a cloud machine may never
	// start another session that would clean up.
	left, err := filepath.Glob(filepath.Join(w.repo, ".git", "entire-devin", "*.events"))
	if err != nil || len(left) > 0 {
		t.Errorf("left after the turn: %v, %v", left, err)
	}
}

func TestPipeline_GitHistoryEdits(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(w *world){
		"amend": func(w *world) { w.git("commit", "-q", "--amend", "--no-edit", "--date=2001-01-01T00:00:00Z") },
		"rebase": func(w *world) {
			w.git("checkout", "-q", "-b", "other", "HEAD~1")
			w.git("commit", "-q", "--allow-empty", "-m", "other")
			w.git("rebase", "-q", "other", "main")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := w.session(id)
			must(t, s.Start("startup"))
			turn(t, s, "HISTORY-PROMPT", "a.txt", "ok")
			before, sha := w.commit("one"), w.git("rev-parse", "HEAD")
			edit(w)
			if w.git("rev-parse", "HEAD") == sha {
				t.Fatal("history did not change, so this test proves nothing")
			}
			after := w.checkpointOf("HEAD")
			if after.ID != before.ID {
				t.Errorf("checkpoint changed from %s to %s", before.ID, after.ID)
			}
			wantIn(t, "checkpoint", after.session(t, id).Compact, "HISTORY-PROMPT")
		})
	}
}

// Devin commits, and then amends that commit, before its turn is over.
func TestPipeline_AmendInTheSameTurn(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} { // whether it is the session's first turn
		t.Run(fmt.Sprintf("first=%t", first), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			s := w.session(id)
			must(t, s.Start("startup"))
			if !first {
				turn(t, s, "EARLIER-PROMPT", "earlier.txt", "EARLIER-REPLY")
				w.commit("earlier")
			}
			must(t, s.Prompt("AMEND-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("git add a.txt && git commit -q -m work"))
			sha := w.git("rev-parse", "HEAD")
			must(t, s.Write("b.txt", "b\n"), s.Exec("git add b.txt && git commit -q --amend --no-edit"), s.Reply("AMEND-REPLY"), s.Stop())
			if w.git("rev-parse", "HEAD") == sha {
				t.Fatal("nothing was amended, so this test proves nothing")
			}
			c := w.checkpointOf("HEAD").session(t, id)
			wantIn(t, "prompts", c.Prompts, "AMEND-PROMPT")
			wantIn(t, "transcript", c.Compact, "AMEND-PROMPT", "AMEND-REPLY")
			// Entire writes the checkpoint anew for the amended commit. For every agent,
			// its own part then starts after the first commit.
			wantIn(t, "this checkpoint's part", c.scoped(t), "AMEND-REPLY")
			wantNotIn(t, "this checkpoint's part", c.scoped(t), "EARLIER-PROMPT")
		})
	}
}

func TestPipeline_WorktreeAndDetachedHead(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"worktree": {"-b", "side"},
		"detached": {"--detach"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "enable entire")
			local, err := os.ReadFile(filepath.Join(w.repo, ".entire", "settings.local.json"))
			must(t, err)
			tree := filepath.Join(w.root, "side tree")
			w.git(append(append([]string{"worktree", "add", "-q"}, args...), tree)...)
			// The setting is untracked, so a new worktree starts without it.
			must(t, os.WriteFile(filepath.Join(tree, ".entire", "settings.local.json"), local, 0o600))
			w.repo = tree
			s := w.session(id)
			must(t, s.Start("startup"))
			turn(t, s, "TREE-PROMPT", "a.txt", "ok")
			wantIn(t, "checkpoint", w.commit("in tree").session(t, id).Compact, "TREE-PROMPT")
		})
	}
}

func TestPipeline_PushCarriesTheCheckpoint(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	remote := filepath.Join(w.root, "remote.git")
	w.git("init", "-q", "--bare", remote)
	w.git("remote", "add", "origin", remote)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "PUSHED-PROMPT", "a.txt", "ok")
	cp := w.commit("push me")
	out := w.git("push", "-u", "origin", "main")
	got, err := w.try(remote, "git", "show", cp.Ref+":0/transcript.jsonl")
	if err != nil {
		t.Fatalf("the remote has no %s: %v\npush said:\n%s", cp.Ref, err, out)
	}
	wantIn(t, "remote", got, "PUSHED-PROMPT")
}

func TestPipeline_RejectedPushKeepsTheCheckpoint(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.git("remote", "add", "origin", filepath.Join(w.root, "does-not-exist.git"))
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "REJECTED-PROMPT", "a.txt", "ok")
	w.commit("one")
	if _, err := w.try(w.repo, "git", "push", "origin", "main"); err == nil {
		t.Fatal("the push went through, so this test proves nothing")
	}
	wantIn(t, "checkpoint", w.checkpointOf("HEAD").session(t, id).Compact, "REJECTED-PROMPT")
}

func TestPipeline_NoPromptNoSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.End())
	must(t, os.WriteFile(filepath.Join(w.repo, "human.txt"), []byte("typed by a person\n"), 0o644))
	w.git("add", "human.txt")
	w.git("commit", "-q", "-m", "human work")
	if got := w.trailer("HEAD"); got != "" {
		t.Errorf("a commit Devin had no part in is linked to checkpoint %s", got)
	}
}

func TestPipeline_LongSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"), s.Prompt("LONG-PROMPT"), s.Write("a.txt", "a\n"))
	for i := range 400 {
		must(t, s.Note(fmt.Sprintf("STEP-%04d", i)))
	}
	must(t, s.Reply("LONG-END"), s.Stop())
	c := w.commit("long").session(t, id)
	for _, want := range []string{"LONG-PROMPT", "STEP-0000", "STEP-0399", "LONG-END"} {
		if !strings.Contains(c.Compact, want) {
			t.Errorf("a %d byte transcript lost %s", len(c.Compact), want)
		}
	}
}

func TestPipeline_SquashMergeKeepsTheLink(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "enable entire")
	w.git("checkout", "-q", "-b", "feature")
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "SQUASHED-PROMPT", "a.txt", "ok")
	cp := w.commit("feature work")
	w.git("checkout", "-q", "main")
	w.git("merge", "-q", "--squash", "feature")
	w.git("commit", "-q", "--no-edit")
	if body := w.git("log", "-1", "--format=%B"); !strings.Contains(body, cp.ID) {
		t.Errorf("the squash commit does not name checkpoint %s:\n%s", cp.ID, body)
	}
}

func TestPipeline_AttachAfterwards(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Deliver = func(string) int { return 0 } // no hook ever ran
	must(t, s.Start("startup"))
	turn(t, s, "MISSED-PROMPT", "a.txt", "MISSED-REPLY")
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "not captured")
	if got := w.trailer("HEAD"); got != "" {
		t.Fatalf("already linked to %s, so this test proves nothing", got)
	}
	// Nobody agreed to save it yet.
	out, _ := w.try(w.repo, filepath.Join(binDir, "entire"), "session", "attach", id, "--agent", "devin")
	wantIn(t, "question", out, "--force")
	if got := w.trailer("HEAD"); got != "" {
		t.Fatalf("saved without a yes: %s", got)
	}
	w.entire("session", "attach", id, "--agent", "devin", "--force")
	wantIn(t, "attached", w.checkpointOf("HEAD").session(t, id).Compact, "MISSED-PROMPT", "MISSED-REPLY")
	w.entire("agent", "remove", "devin") // the work is saved, so nothing holds this up
}

func TestPipeline_AttachDeclinedLeavesNoContent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Deliver = func(string) int { return 0 }
	must(t, s.Start("startup"))
	turn(t, s, "DECLINED-PROMPT", "a.txt", "DECLINED-REPLY")
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "not captured")
	if out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "session", "attach", id, "--agent", "devin"); err == nil || !strings.Contains(out, "--force") {
		t.Fatalf("attached, or failed without asking for a yes:\n%s", out)
	}
	// The session goes on, now with hooks. Only what is new may be saved.
	s.Deliver = nil
	must(t, s.Start("resume"))
	turn(t, s, "AGREED-PROMPT", "b.txt", "AGREED-REPLY")
	c := w.commit("captured").session(t, id)
	wantIn(t, "checkpoint", c.Compact, "AGREED-PROMPT", "AGREED-REPLY")
	wantNotIn(t, "checkpoint", c.Compact+c.Full+c.Prompts, "DECLINED-PROMPT", "DECLINED-REPLY")
	if left, err := w.try(w.repo, "grep", "-rlE", "DECLINED-(PROMPT|REPLY)", ".git", ".entire"); err == nil {
		t.Errorf("the declined content is still in:\n%s", left)
	}
}

func TestPipeline_AttachAgainAddsWhatIsNew(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.Deliver = func(string) int { return 0 }
	must(t, s.Start("startup"))
	for _, n := range []string{"ONE", "TWO"} {
		turn(t, s, n+"-PROMPT", n+".txt", n+"-REPLY")
		w.git("add", "-A")
		w.git("commit", "-q", "-m", n)
		w.entire("session", "attach", id, "--agent", "devin", "--force")
	}
	c := w.checkpointOf("HEAD").session(t, id)
	for _, text := range []string{"ONE-PROMPT", "ONE-REPLY", "TWO-PROMPT", "TWO-REPLY"} {
		if n := strings.Count(c.Compact, `"text":"`+text+`"}]}`); n != 1 {
			t.Errorf("%s is there %d times, want 1:\n%s", text, n, clip(c.Compact))
		}
	}
}

func TestPipeline_AttachRefusesWorkOfAnotherRepository(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	silent := func(string) int { return 0 }
	belongs, edited := w.session("belongs-elsewhere"), w.session("edited-elsewhere")
	belongs.Deliver, edited.Deliver = silent, silent
	belongs.Repo = filepath.Join(w.root, "other")
	must(t, belongs.Start("startup"), edited.Start("startup"))
	must(t, belongs.Prompt("OTHER-PROMPT"), belongs.Reply("OTHER-REPLY"), belongs.Stop())
	turn(t, edited, "OTHER-PROMPT", "a.txt", "OTHER-REPLY")
	must(t, edited.Prompt("OTHER-PROMPT"), edited.Write("../other/b.txt", "b\n"), edited.Reply("OTHER-REPLY"), edited.Stop())
	w.git("add", "-A")
	w.git("commit", "-q", "-m", "not captured")
	for _, s := range []*simdevin.Session{belongs, edited} {
		out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "session", "attach", s.ID, "--agent", "devin", "--force")
		if err == nil {
			t.Errorf("attached %s:\n%s", s.ID, out)
		}
		wantIn(t, "reason", out, "another folder")
	}
	if got := w.trailer("HEAD"); got != "" {
		t.Errorf("the commit is linked to %s", got)
	}
	if left, err := w.try(w.repo, "grep", "-rlE", "OTHER-(PROMPT|REPLY)", ".git", ".entire"); err == nil {
		t.Errorf("content of the refused sessions is in:\n%s", left)
	}
}

func TestPipeline_ImportTakesOnlyWorkDoneHere(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	stored := func(id string) *simdevin.Session {
		s := w.session(id)
		s.Deliver = func(string) int { return 0 }
		return s
	}
	secret := "ghp_" + "aB3dE6gH9jK2mN5pQ8sT1vW4xY7zA0cD3fG6"
	mixed, chat, other := stored("mixed"), stored("chat"), stored("other")
	other.Repo = filepath.Join(w.root, "other")
	must(t,
		mixed.Prompt("HERE-PROMPT "+secret), mixed.Write("a.txt", "a\n"), mixed.Reply("HERE-REPLY"), mixed.Stop(),
		mixed.Prompt("TALK-PROMPT"), mixed.Reply("TALK-REPLY"), mixed.Stop(),
		mixed.Prompt("AWAY-PROMPT"), mixed.Write("../other/b.txt", "b\n"), mixed.Reply("AWAY-REPLY"), mixed.Stop(),
		mixed.Prompt("LAST-PROMPT"), mixed.Write("c.txt", "c\n"), mixed.Reply("LAST-REPLY"), mixed.Stop(),
		chat.Prompt("CHAT-PROMPT"), chat.Reply("CHAT-REPLY"), chat.Stop(),
		other.Prompt("OTHER-PROMPT"), other.Write("../"+filepath.Base(w.repo)+"/d.txt", "d\n"), other.Reply("OTHER-REPLY"), other.Stop())
	hooked := w.session("hooked")
	must(t, hooked.Start("startup"))
	turn(t, hooked, "HOOKED-PROMPT", "h.txt", "HOOKED-REPLY")
	w.commit("captured")

	before := w.saved()
	wantIn(t, "dry run", w.entire("import", "devin", "--dry-run"), "Would import 2 turn(s) from 1 session(s)")
	if w.saved() != before {
		t.Error("a dry run saved something")
	}
	wantIn(t, "import", w.entire("import", "devin"), "Imported 2 turn(s) from 1 session(s)", "Left out 2 turns")
	after := w.saved()
	wantIn(t, "saved", after, "HERE-PROMPT", "HERE-REPLY", "LAST-PROMPT", "LAST-REPLY")
	wantNotIn(t, "saved", after, "TALK-", "AWAY-", "CHAT-", "OTHER-", secret)
	wantIn(t, "second import", w.entire("import", "devin"), "Imported 0 turn(s)")

	// By name a session comes whole, so it takes a yes.
	if out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "import", "devin", "--session", "chat"); err == nil || strings.Contains(w.saved(), "CHAT-") {
		t.Errorf("imported without a yes:\n%s", out)
	}
	for _, id := range []string{"mixed", "other", "hooked"} {
		if out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "import", "devin", "--session", id, "--force"); err == nil {
			t.Errorf("imported %s:\n%s", id, out)
		}
	}
	w.entire("import", "devin", "--session", "chat", "--force")
	wantIn(t, "saved by name", w.saved(), "CHAT-PROMPT", "CHAT-REPLY")
	wantNotIn(t, "saved by name", w.saved(), "TALK-", "AWAY-", "OTHER-", secret)
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "entire-import-*", "mixed*")); len(left) != 0 {
		t.Errorf("raw transcripts left behind: %v", left)
	}
}

// saved is the content of everything Entire keeps on its own refs.
func (w *world) saved() string {
	w.t.Helper()
	var b strings.Builder
	for _, ref := range strings.Fields(w.git("for-each-ref", "--format=%(refname)")) {
		if !strings.Contains(ref, "entire") {
			continue
		}
		for _, line := range strings.Split(w.git("ls-tree", "-r", ref), "\n") {
			if fields := strings.Fields(line); len(fields) > 3 && fields[1] == "blob" {
				b.WriteString(w.git("cat-file", "blob", fields[2]))
			}
		}
	}
	return b.String()
}

// Some model providers use the same call ID again. Each call keeps its own output.
func TestPipeline_ReusedCallIDs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	s.CallID = "call_0"
	must(t, s.Start("startup"), s.Prompt("REUSED-IDS"), s.Write("a.txt", "a\n"), s.Exec("echo OUT-$((1+1))"), s.Exec("echo OUT-$((1+2))"), s.Reply("ok"), s.Stop())
	got := w.commit("one").session(t, id)
	for _, out := range []string{"OUT-2", "OUT-3"} {
		if n := strings.Count(got.Compact, out); n != 1 {
			t.Errorf("%s is there %d times, want once:\n%s", out, n, clip(got.Compact))
		}
	}
	first, second := strings.Index(got.Compact, "1+1"), strings.Index(got.Compact, "1+2")
	if out := strings.Index(got.Compact, "OUT-2"); out < first || out > second {
		t.Errorf("the first output is not with its call:\n%s", clip(got.Compact))
	}
	if !slices.Contains(got.Meta.FilesTouched, "a.txt") {
		t.Errorf("files = %v", got.Meta.FilesTouched)
	}
}

// The agent changes some IDs for the transcript's file name, and Devin's store only
// knows the real one.
func TestPipeline_SessionIDThatIsNoFileName(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const odd = "amber kite+1"
	s := w.session(odd)
	must(t, s.Start("startup"))
	turn(t, s, "ODD-ID-PROMPT", "a.txt", "ODD-ID-REPLY")
	got := w.commit("one").session(t, odd)
	wantIn(t, "checkpoint", got.Compact, "ODD-ID-PROMPT", "ODD-ID-REPLY")
	if got.Meta.TokenUsage.Input == 0 {
		t.Error("no tokens, so the store was not read")
	}
}

func TestPipeline_ForgedSessionIDStaysInside(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// The agent finds a session by the file name in its path. A stored session
	// called "escaped" is what makes a path that climbs out get written.
	real := w.session("escaped")
	real.Deliver = func(string) int { return 0 }
	must(t, real.Prompt("REAL-PROMPT"))
	for up := 1; up <= 3; up++ {
		forged := w.session(strings.Repeat("../", up) + "escaped")
		forged.DataHome = ""
		must(t, forged.Start("startup"), forged.Prompt("FORGED-PROMPT"), forged.Stop())
		if len(forged.HookLog) == 0 {
			t.Fatal("no hook ran, so this test proves nothing")
		}
	}
	inside := filepath.Join(w.repo, ".git", "entire-devin") + string(filepath.Separator)
	must(t, filepath.WalkDir(w.root, func(path string, _ os.DirEntry, err error) error {
		if err == nil && strings.Contains(filepath.Base(path), "escaped") && !strings.HasPrefix(path, inside) {
			t.Errorf("a forged session ID wrote %s", path)
		}
		return err
	}))
}

// cloud is a session with hooks but no local store. The missing store is assumed.
// Devin's docs do say that cloud never fires SessionEnd and that every wake is a
// resume.
func (w *world) cloud() *simdevin.Session {
	w.noStore = true
	s := w.session(id)
	s.DataHome = ""   // cloud, as the plan expects it
	s.NoCallID = true // the harder case: only seen in Devin CLI, not documented
	return s
}

func TestPipeline_CloudSleepAndWake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"))
	turn(t, s, "BEFORE-SLEEP", "a.txt", "ok")
	w.commit("before")
	must(t, s.Start("resume")) // no SessionEnd in cloud
	turn(t, s, "AFTER-WAKE", "b.txt", "WAKE-REPLY")
	c := w.commit("after").session(t, id)
	wantIn(t, "scoped", c.scoped(t), "AFTER-WAKE", "WAKE-REPLY")
	wantNotIn(t, "scoped", c.scoped(t), "BEFORE-SLEEP")
	wantIn(t, "whole transcript", c.Compact, "BEFORE-SLEEP")
}

func TestPipeline_CloudRepeatedEventsAreNotDuplicated(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	s.Deliver = func(string) int { return 2 }
	must(t, s.Start("startup"), s.Prompt("TWICE-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("echo TWICE-OUTPUT"), s.Reply("TWICE-REPLY"), s.Stop())
	c := w.commit("twice").session(t, id)
	for what, got := range map[string]string{"prompt.txt": c.Prompts, "transcript.jsonl": c.Compact} {
		if n := strings.Count(got, "TWICE-PROMPT"); n != 1 {
			t.Errorf("%s holds the prompt %d times, want 1:\n%s", what, n, clip(got))
		}
	}
	if n := strings.Count(c.Compact, "TWICE-REPLY"); n != 1 {
		t.Errorf("transcript.jsonl holds the reply %d times, want 1", n)
	}
}

func TestPipeline_CloudCommitMidTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"), s.Prompt("CLOUD-MID"), s.Write("a.txt", "a\n"),
		s.Exec("git add -A && git commit -qm mid"), s.Reply("CLOUD-AFTER"), s.Stop())
	wantIn(t, "checkpoint", w.checkpointOf("HEAD").session(t, id).Compact, "CLOUD-MID", "a.txt", "CLOUD-AFTER")
}

// The session-handoff skill in entireio/skills reads the live transcript with
// `session info --transcript` and falls back to the checkpoint. Removing the
// agent's working copy after a commit must not leave it with neither.
func TestPipeline_AnotherAgentCanReadTheSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session(id)
	must(t, s.Start("startup"))
	turn(t, s, "HANDOFF-PROMPT", "a.txt", "HANDOFF-REPLY")
	wantIn(t, "session list", w.entire("session", "list", "--json"), id, "Devin")
	wantIn(t, "live transcript", w.entire("session", "info", id, "--transcript"), "HANDOFF-PROMPT", "HANDOFF-REPLY")
	cp := w.commit("done")
	wantIn(t, "stored transcript", w.entire("checkpoint", "explain", cp.ID, "--transcript"), "HANDOFF-PROMPT", "HANDOFF-REPLY")
	// The skill keeps only lines of these types.
	var kept strings.Builder
	for _, line := range strings.Split(cp.session(t, id).Full, "\n") {
		if strings.Contains(line, `"type":"user"`) || strings.Contains(line, `"type":"assistant"`) {
			kept.WriteString(line)
		}
	}
	wantIn(t, "what the skill keeps", kept.String(), "HANDOFF-PROMPT", "HANDOFF-REPLY")
	if out, err := w.try(w.repo, filepath.Join(binDir, "entire"), "session", "info", id, "--transcript"); err != nil {
		wantIn(t, "the error the skill falls back on", out, "has no transcript path recorded")
	} else {
		wantIn(t, "live transcript after the commit", out, "HANDOFF-PROMPT", "HANDOFF-REPLY")
	}
}

// The Devin plugin declares the same hooks that "entire enable" installs, so a
// repository can have either or both. testdata/plugin-hooks.json is a copy of
// devin/hooks/hooks.json in entireio/skills. E2E_DEVIN_PLUGIN_HOOKS names
// another one to test.
func TestPipeline_PluginHooks(t *testing.T) {
	t.Parallel()
	hooks := pluginHooks(t)
	for _, repoHooks := range []bool{false, true} {
		t.Run(fmt.Sprintf("repoHooks=%t", repoHooks), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			if !repoHooks {
				must(t, os.Remove(filepath.Join(w.repo, ".devin", "hooks.v1.json")))
			}
			s := w.session(id)
			s.PluginHooks = hooks
			must(t, s.Start("startup"))
			turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
			turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
			must(t, s.End())
			c := w.commit("two turns").session(t, id)
			for _, text := range []string{"FIRST-PROMPT", "FIRST-REPLY", "SECOND-PROMPT", "SECOND-REPLY"} {
				if n := strings.Count(c.Compact, `"text":"`+text); n != 1 {
					t.Errorf("the checkpoint holds %s %d times, want 1", text, n)
				}
			}
			for _, prompt := range []string{"FIRST-PROMPT", "SECOND-PROMPT"} {
				if n := strings.Count(c.Prompts, prompt); n != 1 {
					t.Errorf("prompt.txt holds %s %d times, want 1", prompt, n)
				}
			}
			for _, run := range s.HookLog {
				if run.Err != nil {
					t.Errorf("%s hook of %s: %v\n%s", run.Event, run.Source, run.Err, run.Output)
				}
			}
			var sessions []struct {
				Turns  int `json:"turns"`
				Tokens struct {
					Output int `json:"output"`
				} `json:"tokens"`
			}
			must(t, json.Unmarshal([]byte(w.entire("session", "list", "--json")), &sessions))
			if len(sessions) != 1 || sessions[0].Turns != 2 || sessions[0].Tokens.Output != 40 {
				t.Errorf("session list says %+v, want one session with 2 turns and 40 output tokens", sessions)
			}
		})
	}
}

func TestPipeline_CloudInterruptedTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"), s.Prompt("CUT-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("echo CUT-$((40+2))"))
	turn(t, s, "NEXT-PROMPT", "b.txt", "NEXT-REPLY")
	wantIn(t, "compact", w.commit("both").session(t, id).Compact, "CUT-PROMPT", "CUT-42", "NEXT-PROMPT", "NEXT-REPLY")
}

// Devin may run the same command again, a while later, with the same output.
func TestPipeline_CloudSameCommandAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"), s.Prompt("RUN-IT-TWICE"), s.Write("a.txt", "a\n"), s.Exec("echo AGAIN-$((40+2))"))
	time.Sleep(2500 * time.Millisecond)
	must(t, s.Exec("echo AGAIN-$((40+2))"), s.Reply("DONE"), s.Stop())
	if n := strings.Count(w.commit("twice").session(t, id).Compact, "AGAIN-42"); n != 2 {
		t.Errorf("the checkpoint holds the output %d times, want 2", n)
	}
}

// Other sessions clean up after abandoned ones when they start. A turn that is
// still running is not abandoned.
func TestPipeline_CloudSecondSessionDuringATurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	other := w.cloud()
	other.ID = "blue-heron"
	must(t, s.Start("startup"), s.Prompt("LONG-PROMPT"), s.Write("a.txt", "a\n"), s.Exec("echo EARLY-$((40+2))"))
	must(t, other.Start("startup"))
	turn(t, other, "OTHER-PROMPT", "b.txt", "OTHER-REPLY")
	must(t, s.Reply("LONG-REPLY"), s.Stop())
	c := w.commit("both")
	wantIn(t, "long", c.session(t, id).Compact, "LONG-PROMPT", "EARLY-42", "LONG-REPLY")
	wantNotIn(t, "long", c.session(t, id).Compact, "OTHER-")
	wantIn(t, "other", c.session(t, "blue-heron").Compact, "OTHER-PROMPT", "OTHER-REPLY")
	wantNotIn(t, "other", c.session(t, "blue-heron").Compact, "LONG-")
}

// A cloud session often sleeps, or ends, before anyone commits its first turn.
func TestPipeline_CloudCommitAfterResume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.cloud()
	must(t, s.Start("startup"))
	turn(t, s, "FIRST-PROMPT", "a.txt", "FIRST-REPLY")
	must(t, s.End(), s.Start("resume"))
	turn(t, s, "SECOND-PROMPT", "b.txt", "SECOND-REPLY")
	wantIn(t, "compact", w.commit("both").session(t, id).Compact, "FIRST-PROMPT", "FIRST-REPLY", "SECOND-PROMPT", "SECOND-REPLY")
}

// pluginHooks names the plugin's hooks file: a copy of the one in entireio/skills,
// or the one in E2E_DEVIN_PLUGIN_HOOKS.
func pluginHooks(t *testing.T) string {
	t.Helper()
	hooks := os.Getenv("E2E_DEVIN_PLUGIN_HOOKS")
	if hooks == "" {
		hooks = filepath.Join("testdata", "plugin-hooks.json")
	}
	if _, err := os.Stat(hooks); err != nil {
		t.Fatal(err)
	}
	return hooks
}
