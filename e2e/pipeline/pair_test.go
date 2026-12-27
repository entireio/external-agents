//go:build e2e

package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/entireio/external-agents/e2e/pipeline/simdevin"
)

// The plugin's hooks and the ones `entire enable` writes can both be there.
func TestPipeline_TwoCopiesOfEveryHook(t *testing.T) {
	t.Parallel()
	for _, cloud := range []bool{false, true} {
		for _, atOnce := range []bool{false, true} {
			for run := range 3 {
				t.Run(fmt.Sprintf("cloud=%t,atOnce=%t,%d", cloud, atOnce, run), func(t *testing.T) {
					t.Parallel()
					capture := func(copies int) (*world, []*captured) {
						w := newWorld(t)
						var s *simdevin.Session
						if cloud {
							s = w.cloud()
						} else {
							s = w.session(id)
						}
						s.AtOnce = atOnce
						s.Deliver = func(string) int { return copies }
						must(t, s.Start("startup"))
						var out []*captured
						for _, n := range []string{"ONE", "TWO"} {
							must(t, s.Prompt("ASK-"+n), s.Write(n+".txt", n), s.Exec("echo OUT-$((40+2))-"+n), s.Reply("REPLY-"+n), s.Stop())
							c := w.commit(n).session(t, id)
							out = append(out, &c)
						}
						return w, out
					}
					_, single := capture(1)
					w, double := capture(2)
					var sessions []struct {
						Turns int `json:"turns"`
					}
					if err := json.Unmarshal([]byte(w.entire("session", "list", "--json")), &sessions); err != nil || len(sessions) != 1 || sessions[0].Turns != 2 {
						t.Errorf("sessions = %+v, %v, want one with 2 turns\n%s", sessions, err, w.entire("session", "list", "--json"))
					}
					for i, n := range []string{"ONE", "TWO"} {
						c := double[i]
						if a, b := single[i].Meta.TokenUsage, c.Meta.TokenUsage; a != b {
							t.Errorf("%s: tokens %+v, with one copy %+v", n, b, a)
						}
						if got := strings.Count(c.Prompts, "ASK-"+n); got != 1 {
							t.Errorf("%s: prompt.txt has the prompt %d times:\n%s", n, got, c.Prompts)
						}
						part := c.scoped(t)
						for _, want := range []string{"ASK-" + n, "OUT-42-" + n, "REPLY-" + n} {
							if got := strings.Count(part, want); got != 1 {
								t.Errorf("%s: %s is there %d times", n, want, got)
							}
						}
						if i == 1 && strings.Contains(part, "ONE") {
							t.Errorf("the second checkpoint has the first turn")
						}
					}
				})
			}
		}
	}
}
