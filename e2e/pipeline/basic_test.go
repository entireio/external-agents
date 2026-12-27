//go:build e2e

package pipeline

import "testing"

func TestPipeline_KnownSentenceReachesTheCheckpoint(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := w.session("amber-kite")
	must(t, s.Start("startup"), s.Prompt("PROMPT-SENTINEL please add hello"), s.Write("hello.txt", "hi\n"),
		s.Exec("echo OUTPUT-SENTINEL"), s.Reply("REPLY-SENTINEL done"), s.Stop())
	cp := w.commit("add hello")
	c := cp.session(t, "amber-kite")
	for name, got := range map[string]string{"full.jsonl": c.Full, "transcript.jsonl": c.Compact} {
		wantIn(t, name, got, "PROMPT-SENTINEL", "OUTPUT-SENTINEL", "REPLY-SENTINEL")
		wantNotIn(t, name, got, "SIM-SYSTEM-PROMPT", "[Entire]")
	}
	wantIn(t, "prompt.txt", c.Prompts, "PROMPT-SENTINEL please add hello")
}
