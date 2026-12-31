//go:build e2e

package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shape of a session in Devin's cloud, as a colleague saw it live on 2026-12-30
// and described it in entireio/cli#3482 and external-agents#129. We have no recording,
// and what DEVIN_PROJECT_DIR holds there is assumed.
const (
	cloudID     = "devin-0123456789abcdef0123456789abcdef"
	senderName  = "Sender Fullname"
	senderLogin = "sender-login"
	senderEmail = "sender@pipeline.example"
)

func fromSender(text string) string {
	return `<received_chat_message from="` + senderName + `" git_username="` + senderLogin + `" git_author_email="` + senderEmail +
		`" source="web" message_id="event-1" sent_at="Wednesday, 2026-12-30 17:31 UTC">` + text + `</received_chat_message>`
}

// Devin's cloud runs hooks in the folder above the repositories.
func TestPipeline_CloudHooksRunAboveTheRepository(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		id       string
		beside   func(w *world, dir string) // sets up a second repository
		recorded bool
	}{
		"only repository":               {cloudID, nil, true},
		"beside one without Entire":     {cloudID, func(*world, string) {}, true},
		"beside another with Entire":    {cloudID, func(w *world, dir string) { w.enableIn(dir) }, false},
		"session on a person's machine": {"snowy-efraasia", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			repos := []string{w.repo}
			if tc.beside != nil {
				other := filepath.Join(w.root, "other repo")
				must(t, os.MkdirAll(other, 0o755))
				if out, err := w.try(other, "git", "init", "-q", "-b", "main"); err != nil {
					t.Fatalf("git init: %v\n%s", err, out)
				}
				tc.beside(w, other)
				repos = append(repos, other)
			}
			s := w.cloud()
			s.ID, s.HookDir = tc.id, w.root
			must(t, s.Start("startup"), s.Prompt(fromSender("CLOUD-FIRST")), s.Write("a.txt", "a\n"), s.Reply("FIRST-REPLY"), s.Stop())
			w.git("add", "-A")
			w.git("commit", "-q", "-m", "first")
			must(t, s.Start("resume"), s.Prompt(fromSender("CLOUD-SECOND")), s.Write("b.txt", "b\n"),
				s.Exec("git add -A && git commit -qm second"), s.Reply("SECOND-REPLY"), s.Stop())

			if !tc.recorded {
				for _, rev := range []string{"HEAD~1", "HEAD"} {
					if id := w.trailer(rev); id != "" {
						t.Errorf("%s has checkpoint %s, but nothing says that the session is about this repository", rev, id)
					}
				}
				for _, repo := range repos {
					if left, _ := filepath.Glob(filepath.Join(repo, ".git", "entire-devin", "*")); len(left) > 0 {
						t.Errorf("the session left %v", left)
					}
				}
				return
			}
			first := w.checkpointOf("HEAD~1").session(t, tc.id)
			wantIn(t, "first checkpoint", first.Compact, "CLOUD-FIRST", "a.txt", "FIRST-REPLY")
			second := w.checkpointOf("HEAD").session(t, tc.id)
			wantIn(t, "second checkpoint", second.scoped(t), "CLOUD-SECOND", "b.txt", "SECOND-REPLY")
			wantNotIn(t, "second checkpoint", second.scoped(t), "CLOUD-FIRST")
			if got := strings.TrimSpace(second.Prompts); got != "CLOUD-SECOND" {
				t.Errorf("prompt.txt = %q, want only what the sender typed", got)
			}
			w.wantNoSender()
		})
	}
}

// The repository has Devin's hooks committed, but the setting that allows the agent
// is never committed. In a new cloud session someone turns it on after a prompt or two.
func TestPipeline_CloudAllowedDuringTheSession(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	local := filepath.Join(w.repo, ".entire", "settings.local.json")
	must(t, os.Remove(local))
	s := w.cloud()
	s.ID, s.HookDir = cloudID, w.root
	must(t, s.Start("startup"), s.Prompt(fromSender("BEFORE-ALLOWED")), s.Reply("OK"), s.Stop())
	w.enableExternalAgents()
	must(t, s.Prompt(fromSender("CLOUD-ALLOWED")), s.Write("a.txt", "a\n"),
		s.Exec("git add -A && git commit -qm allowed"), s.Reply("ALLOWED-REPLY"), s.Stop())
	c := w.checkpointOf("HEAD").session(t, cloudID)
	wantIn(t, "checkpoint", c.Compact, "CLOUD-ALLOWED", "a.txt", "ALLOWED-REPLY")
	w.wantNoSender()
}

// enableIn turns Entire on in another repository, as newWorld does in the first.
func (w *world) enableIn(dir string) {
	w.t.Helper()
	first := w.repo
	defer func() { w.repo = first }()
	w.repo = dir
	w.git("config", "user.name", "Pipeline")
	w.git("config", "user.email", "pipeline@test.local")
	w.entire("enable", "--agent", "devin", "--telemetry=false")
	w.enableExternalAgents()
}

// wantNoSender looks for the sender in every file, and in every object of git, which
// are compressed.
func (w *world) wantNoSender() {
	w.t.Helper()
	places := map[string]string{"git's objects": w.git("cat-file", "--batch-all-objects", "--batch")}
	must(w.t, filepath.WalkDir(w.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		places[path] = string(data)
		return err
	}))
	for place, text := range places {
		for _, detail := range []string{senderName, senderLogin, senderEmail} {
			if strings.Contains(text, detail) {
				w.t.Errorf("%s holds %q", place, detail)
			}
		}
	}
}
