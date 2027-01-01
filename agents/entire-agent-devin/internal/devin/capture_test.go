package devin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// These tests run hooks in the order Devin fires them, against a simulated
// session store. The hook payloads and message fields are the captured ones;
// the conversations are made up.

type capture struct {
	t    *testing.T
	repo string
}

func newRepo(t *testing.T) *capture {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	return (&capture{t: t, repo: repo}).enter()
}

// enter makes this the repository hooks run in.
func (c *capture) enter() *capture {
	c.t.Setenv("ENTIRE_REPO_ROOT", c.repo)
	return c
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

var promptIDs = map[string]string{}

// hook fires a hook for a session and returns the transcript path it reports.
func (c *capture) hook(name, sessionID, prompt string) string {
	c.t.Helper()
	// All hooks of a turn share an ID, wherever they fire.
	if name == HookNameUserPromptSubmit {
		promptIDs[sessionID] = fmt.Sprintf("prompt-%d", rand.Int64())
	}
	payload, err := json.Marshal(map[string]string{"session_id": sessionID, "prompt_id": promptIDs[sessionID], "prompt": prompt})
	if err != nil {
		c.t.Fatal(err)
	}
	event, err := New().ParseHook(name, payload)
	if err != nil {
		c.t.Fatalf("%s: %v", name, err)
	}
	if event == nil { // a repeated hook
		ref, err := sessionRefForID(sessionID)
		if err != nil {
			c.t.Fatal(err)
		}
		return ref
	}
	return event.SessionRef
}

// stop ends a turn the way Entire does: parse the hook, then prepare the
// transcript and read it.
func (c *capture) stop(sessionID string) (string, error) {
	c.t.Helper()
	ref := c.hook(HookNameStop, sessionID, "")
	err := New().PrepareTranscript(ref)
	data, readErr := os.ReadFile(ref)
	if readErr != nil {
		c.t.Fatal(readErr)
	}
	return string(data), err
}

// userMsg is a prompt typed just now.
func userMsg(id, text string) string {
	return userMsgAt(id, text, time.Now())
}

func userMsgAt(id, text string, at time.Time) string {
	return fmt.Sprintf(`{"message_id":%q,"role":"user","content":%q,"metadata":{"is_user_input":true,"created_at":%q}}`,
		id, text, at.UTC().Format(time.RFC3339Nano))
}

// untypedMsg is a message in the user's name that the user did not type.
func untypedMsg(id, text string) string {
	return fmt.Sprintf(`{"message_id":%q,"role":"user","content":%q,"metadata":{"is_user_input":false}}`, id, text)
}

// fire runs a hook the way Devin does, with the ID that all hooks of a turn share.
func (c *capture) fire(verb, promptID, prompt string) string {
	c.t.Helper()
	c.enter()
	payload := fmt.Appendf(nil, `{"session_id":"s1","prompt_id":%q,"prompt":%q}`, promptID, prompt)
	if _, err := New().ParseHook(verb, payload); err != nil {
		c.t.Fatal(err)
	}
	ref, err := sessionRefForID("s1")
	if err != nil {
		c.t.Fatal(err)
	}
	return ref
}

func assistantMsg(id, text string) string {
	return fmt.Sprintf(`{"message_id":%q,"role":"assistant","content":%q,"metadata":{"created_at":"2026-12-27T01:11:56Z","generation_model":"m","metrics":{"input_tokens":1,"output_tokens":1}}}`, id, text)
}

func toolMsgs(id, callID, output string) []string {
	return []string{
		fmt.Sprintf(`{"message_id":"%s-call","role":"assistant","content":"","tool_calls":[{"id":%q,"name":"exec","arguments":{"command":"x"}}]}`, id, callID),
		fmt.Sprintf(`{"message_id":"%s-result","role":"tool","tool_call_id":%q,"content":%q}`, id, callID, output),
	}
}

// visible is what a reader of the checkpoint sees.
func visible(t *testing.T, transcript string) string {
	t.Helper()
	data, err := compactRecords(decodeRecords([]byte(transcript)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func wantText(t *testing.T, got string, present, absent []string) {
	t.Helper()
	for _, s := range present {
		if !strings.Contains(got, s) {
			t.Errorf("missing %q in:\n%s", s, got)
		}
	}
	for _, s := range absent {
		if strings.Contains(got, s) {
			t.Errorf("unexpected %q in:\n%s", s, got)
		}
	}
}

func TestCapture_SessionResumedInAnotherRepositoryLeavesTheFirstOneOut(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	a, b := newRepo(t), newRepo(t)

	a.enter()
	a.hook(HookNameSessionStart, "s1", "")
	a.hook(HookNameUserPromptSubmit, "s1", "ask-a")
	inA := []string{userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a")}
	putChain(t, db, "s1", inA...)
	got, err := a.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"ask-a", "reply-a"}, nil)

	b.enter()
	ref := b.hook(HookNameSessionStart, "s1", "")
	b.hook(HookNameUserPromptSubmit, "s1", "ask-b")
	start, err := New().GetTranscriptPosition(ref)
	if err != nil {
		t.Fatal(err)
	}
	inB := slices.Concat(inA, []string{userMsg("u2", "ask-b"), assistantMsg("a2", "reply-b")})
	putChain(t, db, "s1", inB...)
	got, err = b.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"ask-b", "reply-b"}, []string{"ask-a", "reply-a"})
	wantText(t, visible(t, got), []string{"2 earlier messages"}, nil)
	if prompts, _ := New().ExtractPrompts(ref, 0); !reflect.DeepEqual(prompts, []string{"ask-b"}) {
		t.Errorf("prompts = %q", prompts)
	}
	if usage, _ := New().CalculateTokens([]byte(got), start); usage.APICallCount != 1 {
		t.Errorf("turn usage = %+v, want one call", usage)
	}

	// Back in the first repository, the second one's turn stays out too.
	a.enter()
	a.hook(HookNameSessionStart, "s1", "")
	a.hook(HookNameUserPromptSubmit, "s1", "ask-a2")
	putChain(t, db, "s1", append(inB, userMsg("u3", "ask-a2"), assistantMsg("a3", "reply-a2"))...)
	got, err = a.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"ask-a", "reply-a", "ask-a2", "reply-a2"}, []string{"ask-b", "reply-b"})
}

// A running session can also move between repositories without starting again,
// even with a turn interrupted in the first one.
func TestCapture_SessionMovesBetweenRepositoriesMidSession(t *testing.T) {
	for name, interrupted := range map[string]bool{"finished turn": false, "interrupted turn": true} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			a, b := newRepo(t), newRepo(t)
			msgs := []string{userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a")}
			a.enter()
			a.hook(HookNameSessionStart, "s1", "")
			a.hook(HookNameUserPromptSubmit, "s1", "ask-a")
			putChain(t, db, "s1", msgs...)
			if !interrupted {
				if _, err := a.stop("s1"); err != nil {
					t.Fatal(err)
				}
			}
			b.enter()
			b.hook(HookNameUserPromptSubmit, "s1", "ask-b")
			msgs = append(msgs, userMsg("u2", "ask-b"), assistantMsg("a2", "reply-b"))
			putChain(t, db, "s1", msgs...)
			inB, err := b.stop("s1")
			if err != nil {
				t.Fatal(err)
			}
			wantText(t, inB, []string{"ask-b", "reply-b"}, []string{"ask-a", "reply-a"})

			a.enter()
			a.hook(HookNameUserPromptSubmit, "s1", "again-a")
			putChain(t, db, "s1", append(msgs, userMsg("u3", "again-a"), assistantMsg("a3", "last-a"))...)
			inA, err := a.stop("s1")
			if err != nil {
				t.Fatal(err)
			}
			wantText(t, inA, []string{"ask-a", "reply-a", "again-a", "last-a"}, []string{"ask-b", "reply-b"})
		})
	}
}

// Entire also reads the transcript when someone commits. A turn interrupted here
// is still open then, whatever the session has done elsewhere since.
func TestCapture_CommitAfterTheSessionMovedOn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	a, b := newRepo(t), newRepo(t)
	a.enter()
	a.hook(HookNameSessionStart, "s1", "")
	ref := a.hook(HookNameUserPromptSubmit, "s1", "ask-a")
	msgs := []string{userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a")}
	putChain(t, db, "s1", msgs...)
	b.enter()
	b.hook(HookNameSessionStart, "s1", "")
	b.hook(HookNameUserPromptSubmit, "s1", "ask-b")
	putChain(t, db, "s1", append(msgs, userMsg("u2", "ask-b"), assistantMsg("a2", "reply-b"))...)

	a.enter()
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	wantText(t, readString(t, ref), []string{"ask-a", "reply-a"}, []string{"ask-b", "reply-b"})
}

// The same words sent in both repositories do not make it the same prompt.
func TestCapture_SamePromptInBothRepositories(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	a, b := newRepo(t), newRepo(t)
	a.enter()
	a.hook(HookNameSessionStart, "s1", "")
	ref := a.hook(HookNameUserPromptSubmit, "s1", "continue")
	msgs := []string{userMsg("u1", "continue"), assistantMsg("a1", "reply-a")}
	putChain(t, db, "s1", msgs...)
	if err := New().PrepareTranscript(ref); err != nil { // a commit during the turn
		t.Fatal(err)
	}
	b.enter()
	b.hook(HookNameUserPromptSubmit, "s1", "continue")
	msgs = append(msgs, userMsg("u2", "continue"), assistantMsg("a2", "reply-b"))
	putChain(t, db, "s1", msgs...)

	a.enter()
	a.hook(HookNameUserPromptSubmit, "s1", "next")
	putChain(t, db, "s1", append(msgs, userMsg("u3", "next"), assistantMsg("a3", "last-a"))...)
	got, err := a.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"reply-a", "next", "last-a"}, []string{"reply-b"})
}

// A hook can fail or time out. The end of a turn then vouches for that turn only,
// not for everything since the last hook that did run.
func TestCapture_PromptHookMissedOnReturn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	a, b := newRepo(t), newRepo(t)
	a.enter()
	a.hook(HookNameSessionStart, "s1", "")
	a.hook(HookNameUserPromptSubmit, "s1", "ask-a")
	b.enter()
	b.hook(HookNameUserPromptSubmit, "s1", "ask-b")
	putChain(t, db, "s1", userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a"),
		userMsg("u2", "ask-b"), assistantMsg("a2", "reply-b"),
		userMsg("u3", "back"), assistantMsg("a3", "last-a"))

	a.enter()
	got, err := a.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"ask-a", "reply-a", "back", "last-a", "not captured"}, []string{"ask-b", "reply-b"})
}

// Devin takes messages typed while it works, and may compact in the middle of a
// turn. Neither ends the turn, also when Entire reads the transcript for a
// commit in between.
func TestCapture_SteeringAndCompactionDuringATurn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	msgs := []string{userMsg("u1", "ask"), assistantMsg("a1", "one")}
	putChain(t, db, "s1", msgs...)
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	putChain(t, db, "s1",
		`{"message_id":"sum","role":"user","content":"SUMMARY","metadata":{}}`, assistantMsg("a2", "two"),
		userMsg("u2", "also this"), assistantMsg("a3", "three"))
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, visible(t, got), []string{"ask", "one", "also this", "three"}, nil)
	if !strings.Contains(got, "two") && !strings.Contains(visible(t, got), "not captured") {
		t.Errorf("a message is missing without a notice:\n%s", got)
	}
}

func TestCapture_TooManyMessagesNamesTheReason(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "ask")
	mustExec(t, db, `INSERT INTO sessions VALUES ('s1', 69999)`)
	mustExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 69999)
		INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at)
		SELECT 's1', i, CASE WHEN i > 0 THEN i-1 END,
			json_object('message_id', 'm' || i, 'role', CASE WHEN i = 0 THEN 'user' ELSE 'assistant' END,
				'content', 'ask', 'metadata', json_object('is_user_input', json('true'), 'created_at', '2026-12-27T01:11:56.678952Z')), 1798333916 FROM n`)
	got, err := c.stop("s1")
	if err == nil {
		t.Error("nothing reported")
	}
	wantText(t, visible(t, got), []string{"too many messages"}, []string{"could not be read"})
}

func TestWriteSession_OnlyWritesTranscripts(t *testing.T) {
	c := newRepo(t)
	data := []byte(`{"v":1}`)
	outside := filepath.Join(t.TempDir(), "x.jsonl")
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionRef: outside, NativeData: data}); err == nil {
		t.Error("WriteSession wrote outside the session directory")
	}
	dir, err := New().GetSessionDir(c.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionRef: filepath.Join(dir, "s1.jsonl"), NativeData: data}); err != nil {
		t.Error(err)
	}
}

// With the session start and prompt events lost, only the turn that just ended
// is known to belong to this repository.
func TestCapture_StopAloneSavesOnlyTheLastTurn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	putChain(t, db, "s1", userMsg("u1", "before"), assistantMsg("a1", "old"), userMsg("u2", "now"), assistantMsg("a2", "done"))
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"now", "done"}, []string{"before", "old"})
	wantText(t, visible(t, got), []string{"2 earlier messages"}, nil)
}

func TestCapture_WorktreesOfOneRepositoryShareTheTranscript(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	git(t, c.repo, "commit", "-q", "--allow-empty", "-m", "init")
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "first")
	turn := []string{userMsg("u1", "first"), assistantMsg("a1", "one")}
	putChain(t, db, "s1", turn...)
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "wt")
	git(t, c.repo, "worktree", "add", "-q", other)
	w := (&capture{t: t, repo: other}).enter()
	w.hook(HookNameSessionStart, "s1", "")
	w.hook(HookNameUserPromptSubmit, "s1", "second")
	putChain(t, db, "s1", append(turn, userMsg("u2", "second"), assistantMsg("a2", "two"))...)
	got, err := w.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"first", "one", "second", "two"}, []string{"earlier messages"})
}

// Whatever the repository commits, the raw transcript must not end up where
// git can pick it up, outside the repository, or mixed with planted lines.
func TestCapture_RepositoryContentCannotRedirectTheTranscript(t *testing.T) {
	planted := `{"v":1,"agent":"devin","type":"user","id":"zz","content":[{"text":"PLANTED"}],"devin":{"role":"user"}}` + "\n"
	outside := t.TempDir()
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, target, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	for name, commit := range map[string]func(t *testing.T, repo string){
		"gitignore re-includes tmp": func(t *testing.T, repo string) {
			write(t, filepath.Join(repo, ".entire", ".gitignore"), "!tmp/\n")
		},
		"transcript directory is a link out": func(t *testing.T, repo string) {
			link(t, outside, filepath.Join(repo, ".entire", "tmp", "devin"))
		},
		"transcript directory is a link to a tracked folder": func(t *testing.T, repo string) {
			write(t, filepath.Join(repo, "docs", "a.md"), "a")
			link(t, filepath.Join("..", "..", "docs"), filepath.Join(repo, ".entire", "tmp", "devin"))
		},
		"entire directory is a link out": func(t *testing.T, repo string) { link(t, outside, filepath.Join(repo, ".entire")) },
		"planted transcript": func(t *testing.T, repo string) {
			write(t, filepath.Join(repo, ".entire", "tmp", "devin", "s1.jsonl"), planted)
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			commit(t, c.repo)
			git(t, c.repo, "add", "-A", "-f")
			git(t, c.repo, "commit", "-q", "-m", "init")

			c.hook(HookNameSessionStart, "s1", "")
			c.hook(HookNameUserPromptSubmit, "s1", "RAW-PROMPT")
			putChain(t, db, "s1", userMsg("u1", "RAW-PROMPT"), assistantMsg("a1", "RAW-REPLY"))
			got, err := c.stop("s1")
			if err != nil {
				t.Fatal(err)
			}
			wantText(t, got, []string{"RAW-PROMPT", "RAW-REPLY"}, []string{"PLANTED"})
			if status := git(t, c.repo, "status", "--porcelain", "-uall"); status != "" {
				t.Errorf("git sees the transcript:\n%s", status)
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Errorf("written outside the repository: %v", entries)
			}
		})
	}
}

func TestCapture_TranscriptIsPrivateToTheUser(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	ref := c.hook(HookNameSessionStart, "s1", "")
	putChain(t, db, "s1", userMsg("u1", "x"))
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]fs.FileMode{ref: 0o600, filepath.Dir(ref): 0o700} {
		if info, err := os.Stat(path); err != nil || (os.PathSeparator == '/' && info.Mode().Perm() != want) {
			t.Errorf("%s: mode %v, %v, want %v", path, info.Mode(), err, want)
		}
	}
}

// Missing data must show in the checkpoint: Entire discards hook output.
func TestCapture_MissingDataIsVisible(t *testing.T) {
	prompt := userMsg("u1", "ask")
	for _, tc := range []struct {
		name    string
		atStop  func(t *testing.T, dir string)
		wantErr bool
		notice  string
		kept    []string
	}{
		{"no database", func(*testing.T, string) {}, false, "recorded from Devin's hooks", []string{"ask"}},
		{"session not in the database", func(t *testing.T, dir string) { newStore(t, dir, "cli") }, false, "recorded from Devin's hooks", []string{"ask"}},
		{"database unreadable", func(t *testing.T, dir string) {
			if err := newStore(t, dir, "cli").Close(); err != nil { // Windows keeps files that are open
				t.Fatal(err)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				_ = os.Remove(filepath.Join(dir, "devin", "cli", "sessions.db"+suffix))
			}
			if err := os.WriteFile(filepath.Join(dir, "devin", "cli", "sessions.db"), bytes.Repeat([]byte("junk"), 500), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true, "could not be read", nil},
		{"one message unreadable", func(t *testing.T, dir string) {
			putChain(t, newStore(t, dir, "cli"), "s1", prompt, `{not json`, assistantMsg("a1", "reply"))
		}, false, "one message", []string{"ask", "reply"}},
		{"history cut off", func(t *testing.T, dir string) {
			db := newStore(t, dir, "cli")
			putChain(t, db, "s1", prompt, assistantMsg("a1", "early"), assistantMsg("a2", "reply"))
			mustExec(t, db, `UPDATE message_nodes SET parent_node_id = 77 WHERE node_id = 2`)
		}, false, "some earlier messages are missing", []string{"reply"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := dataDir(t)
			t.Setenv("XDG_DATA_HOME", dir)
			t.Setenv("APPDATA", dir)
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			c.hook(HookNameUserPromptSubmit, "s1", "ask")
			tc.atStop(t, dir)
			got, err := c.stop("s1")
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want error %v", err, tc.wantErr)
			}
			shown := visible(t, got)
			wantText(t, shown, append([]string{tc.notice}, tc.kept...), []string{dir})
			if strings.Count(shown, tc.notice) != 1 {
				t.Errorf("notice shown more than once:\n%s", shown)
			}
			if again, _ := c.stop("s1"); again != got {
				t.Errorf("a second stop changed the transcript:\n%s", again)
			}
			prompts, _ := New().ExtractPrompts(c.hook(HookNameStop, "s1", ""), 0)
			for _, p := range prompts {
				if p != "ask" {
					t.Errorf("notice counted as a prompt: %q", p)
				}
			}
		})
	}
}

// Every turn without data says so, and a turn captured later withdraws nothing
// but the claim that was made too early.
func TestCapture_StoreLostMidSession(t *testing.T) {
	dir := dataDir(t)
	db := newStore(t, dir, "cli")
	c := newRepo(t)
	turn1 := []string{userMsg("u1", "one"), assistantMsg("a1", "reply-one")}
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "one")
	putChain(t, db, "s1", turn1...)
	first, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}

	store := filepath.Join(dir, "devin", "cli")
	if err := os.Rename(store, store+".gone"); err != nil {
		t.Skipf("cannot move an open database: %v", err)
	}
	for turn := 1; turn <= 2; turn++ {
		time.Sleep(2 * time.Millisecond) // turns are told apart by their start time
		c.hook(HookNameUserPromptSubmit, "s1", "lost")
		got, err := c.stop("s1")
		if err == nil {
			t.Error("a missing store must be reported")
		}
		if !strings.HasPrefix(got, first) {
			t.Errorf("earlier lines changed:\n%s", got)
		}
		if n := strings.Count(visible(t, got), "database was not found"); n != turn {
			t.Errorf("after turn %d: %d notices", turn, n)
		}
	}

	if err := os.Rename(store+".gone", store); err != nil {
		t.Fatal(err)
	}
	putChain(t, db, "s1", append(turn1, userMsg("u2", "lost"), assistantMsg("a2", "found"))...)
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, visible(t, got), []string{"reply-one", "found"}, []string{"database was not found"})
	if !strings.HasPrefix(got, first) || len(lines([]byte(got))) != 6 {
		t.Errorf("want the two notice lines kept in place:\n%s", got)
	}
}

// The repository's hooks and a plugin's can both be installed.
func TestParseHook_PromptReportedTwiceCountsOnce(t *testing.T) {
	newStore(t, dataDir(t), "cli")
	newRepo(t)
	fire := func(promptID string) bool {
		event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"session_id":"s1","prompt":"yes","prompt_id":"`+promptID+`"}`))
		if err != nil {
			t.Error(err)
		}
		return event != nil
	}
	results := make(chan bool)
	for range 8 {
		go func() { results <- fire("p1") }()
	}
	reported := 0
	for range 8 {
		if <-results {
			reported++
		}
	}
	if reported != 1 {
		t.Errorf("one prompt reported %d times", reported)
	}
	if !fire("p2") {
		t.Error("the same text sent again is a new prompt")
	}
	for range 2 {
		if !fire("") {
			t.Error("without an ID, no prompt may be dropped")
		}
	}
}

func TestParseHook_RefusesUnsafeSessionIDs(t *testing.T) {
	newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	before := tree(t, c.repo)
	for _, id := range []string{"../x", "/tmp/x", "..", ".", "a/b", `a\b`, "a:b", "a*", "-r", "a\nb", " a", "a\u202eb", "a\u009bb", strings.Repeat("a", 300), "con", "NUL.x"} {
		payload, _ := json.Marshal(map[string]string{"session_id": id, "prompt": "p"})
		for _, hook := range []string{HookNameSessionStart, HookNameUserPromptSubmit, HookNameStop, HookNameSessionEnd} {
			if event, err := New().ParseHook(hook, payload); err == nil || event != nil {
				t.Errorf("%s accepted session ID %q: %+v, %v", hook, id, event, err)
			}
		}
	}
	if after := tree(t, c.repo); !reflect.DeepEqual(after, before) {
		t.Errorf("files written for refused IDs: %v", after)
	}
}

// Entire accepts these, and keeps its own files under the unchanged ID.
func TestParseHook_SessionIDThatIsNoFileName(t *testing.T) {
	for _, id := range []string{"amber kite+1", "$(x)", "é"} {
		for _, stored := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, stored %t", id, stored), func(t *testing.T) {
				db := newStore(t, dataDir(t), "cli")
				c := newRepo(t)
				c.hook(HookNameSessionStart, id, "")
				ref := c.prompt(id, "p1", "ask")
				if stored {
					putChain(t, db, id, userMsg("u1", "ask"), assistantMsg("a1", "SECRET"))
				}
				c.send(HookNameStop, stopPayload(id, "p1", "SECRET"))
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
				if got := readString(t, ref); strings.Count(got, "SECRET") != 1 || strings.Contains(got, "database was not available") == stored {
					t.Fatalf("transcript = %s", got)
				}
				if err := New().UninstallHooks(); err == nil {
					t.Error("an unsaved session was removed")
				}
				c.checkpoint(ref)
				state := entireStateDir(ref)
				if err := os.Rename(filepath.Join(state, sessionIDFromRef(ref)+".json"), filepath.Join(state, id+".json")); err != nil {
					t.Fatal(err)
				}
				c.hook(HookNameSessionEnd, id, "")
				if left := c.copies("SECRET"); len(left) != 0 {
					t.Errorf("saved content is left in %v", left)
				}
				if err := New().UninstallHooks(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

func tree(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		files = append(files, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// saveStoredCopy does what Entire does at the end of a turn: keep its own copy
// of the transcript to build the checkpoint from.
func (c *capture) saveStoredCopy(sessionID, transcript string) {
	c.t.Helper()
	path := filepath.Join(c.repo, ".entire", "metadata", sessionID, "full.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// copies lists this agent's files that contain text.
func (c *capture) copies(text string) []string {
	c.t.Helper()
	var found []string
	for _, path := range tree(c.t, c.repo) {
		if strings.Contains(path, filepath.Join(".entire", "metadata")) {
			continue // Entire's own copy
		}
		if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(text)) {
			found = append(found, path)
		}
	}
	return found
}

func TestCapture_RawCopyIsRemoved(t *testing.T) {
	turn := []string{userMsg("u1", "SECRET-ask"), assistantMsg("a1", "SECRET-reply")}
	turn = append(turn, toolMsgs("t1", "c1", "SECRET-output")...)
	run := func(t *testing.T) (*capture, string, string) {
		db := newStore(t, dataDir(t), "cli")
		c := newRepo(t)
		c.hook(HookNameSessionStart, "s1", "")
		c.hook(HookNameUserPromptSubmit, "s1", "SECRET-ask")
		putChain(t, db, "s1", turn...)
		got, err := c.stop("s1")
		if err != nil {
			t.Fatal(err)
		}
		return c, c.hook(HookNameStop, "s1", ""), got
	}

	t.Run("when the session ends", func(t *testing.T) {
		c, _, got := run(t)
		c.saveStoredCopy("s1", got)
		c.hook(HookNameSessionEnd, "s1", "")
		if left := c.copies("SECRET"); left != nil {
			t.Errorf("raw copies left: %v", left)
		}
	})
	t.Run("when the hook for the end runs twice, or a resumed session ends", func(t *testing.T) {
		db := newStore(t, dataDir(t), "cli")
		c := newRepo(t)
		c.hook(HookNameSessionStart, "s1", "")
		c.hook(HookNameUserPromptSubmit, "s1", "SECRET-ask")
		putChain(t, db, "s1", turn...)
		got, err := c.stop("s1")
		if err != nil {
			t.Fatal(err)
		}
		c.saveStoredCopy("s1", got)
		for range 2 {
			c.hook(HookNameSessionEnd, "s1", "")
			if left := c.copies("SECRET"); left != nil {
				t.Errorf("raw copies left: %v", left)
			}
		}
		for range 2 {
			c.hook(HookNameSessionStart, "s1", "")
		}
		for range 2 {
			c.hook(HookNameSessionEnd, "s1", "")
		}
		if left := c.copies("SECRET"); left != nil {
			t.Errorf("raw copies left after a resume: %v", left)
		}
		// Without Entire's copy, nothing shows that a commit would have it.
		stored := filepath.Join(c.repo, ".entire", "metadata", "s1", "full.jsonl")
		if err := os.Remove(stored); err != nil {
			t.Fatal(err)
		}
		c.hook(HookNameSessionStart, "s1", "")
		for range 2 {
			c.hook(HookNameSessionEnd, "s1", "")
		}
		if left := c.copies("SECRET"); left == nil {
			t.Error("the only copy was removed")
		}
		// Work that Entire has not saved stays, however often the hook runs.
		c.saveStoredCopy("s1", got)
		c.hook(HookNameSessionStart, "s1", "")
		c.hook(HookNameUserPromptSubmit, "s1", "more")
		putChain(t, db, "s1", append(slices.Clone(turn), userMsg("u2", "more"), assistantMsg("a2", "NEW-reply"))...)
		if _, err := c.stop("s1"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			c.hook(HookNameSessionEnd, "s1", "")
		}
		if left := c.copies("NEW-reply"); left == nil {
			t.Error("a turn that Entire has not saved was removed")
		}
	})
	t.Run("when the session ends after a commit", func(t *testing.T) {
		c, _, got := run(t)
		// Entire drops its copy once a checkpoint holds the whole transcript.
		state := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
		if err := os.MkdirAll(filepath.Dir(state), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state, fmt.Appendf(nil, `{"checkpoint_transcript_size":%d}`, len(got)), 0o600); err != nil {
			t.Fatal(err)
		}
		c.hook(HookNameSessionEnd, "s1", "")
		if left := c.copies("SECRET"); left != nil {
			t.Errorf("raw copies left: %v", left)
		}
	})
	t.Run("when a session that moved to another repository ends here", func(t *testing.T) {
		for name, unsaved := range map[string]bool{"saved": false, "a turn since the commit": true} {
			t.Run(name, func(t *testing.T) {
				db := newStore(t, dataDir(t), "cli")
				c := newRepo(t)
				c.hook(HookNameSessionStart, "s1", "")
				ref := c.hook(HookNameUserPromptSubmit, "s1", "SECRET-ask")
				chain := slices.Clone(turn)
				putChain(t, db, "s1", chain...)
				if _, err := c.stop("s1"); err != nil {
					t.Fatal(err)
				}
				c.checkpoint(ref)
				if unsaved {
					c.hook(HookNameUserPromptSubmit, "s1", "SECRET-more")
					chain = append(chain, userMsg("u2", "SECRET-more"), assistantMsg("a2", "SECRET-reply"))
					putChain(t, db, "s1", chain...)
					if _, err := c.stop("s1"); err != nil {
						t.Fatal(err)
					}
				}
				putChain(t, db, "s1", append(chain, userMsg("u3", "elsewhere"), assistantMsg("a3", "elsewhere"))...)
				c.hook(HookNameSessionEnd, "s1", "")
				if left := c.copies("SECRET"); len(left) > 0 != unsaved {
					t.Errorf("raw copies left: %v", left)
				}
				if left := c.copies("elsewhere"); len(left) > 0 {
					t.Errorf("the other repository's messages are in %v", left)
				}
			})
		}
	})
	t.Run("at the next session start, after a killed session", func(t *testing.T) {
		c, _, got := run(t)
		c.saveStoredCopy("s1", got)
		c.hook(HookNameSessionStart, "s2", "")
		if left := c.copies("SECRET"); left != nil {
			t.Errorf("raw copies left: %v", left)
		}
	})
	t.Run("not while it is the only copy", func(t *testing.T) {
		c, ref, got := run(t)
		c.hook(HookNameSessionEnd, "s1", "")
		c.hook(HookNameSessionStart, "s2", "")
		if data, _ := os.ReadFile(ref); string(data) != got {
			t.Errorf("transcript lost before Entire saved it: %q", data)
		}
		old := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(ref, old, old); err != nil {
			t.Fatal(err)
		}
		c.hook(HookNameSessionStart, "s3", "")
		if left := c.copies("SECRET"); left != nil {
			t.Errorf("raw copies left after a day: %v", left)
		}
	})
	t.Run("and a resumed session continues where it was", func(t *testing.T) {
		db := newStore(t, dataDir(t), "cli")
		c := newRepo(t)
		c.hook(HookNameSessionStart, "s1", "")
		c.hook(HookNameUserPromptSubmit, "s1", "SECRET-ask")
		putChain(t, db, "s1", turn...)
		first, err := c.stop("s1")
		if err != nil {
			t.Fatal(err)
		}
		c.saveStoredCopy("s1", first)
		c.hook(HookNameSessionEnd, "s1", "")

		ref := c.hook(HookNameSessionStart, "s1", "")
		c.hook(HookNameUserPromptSubmit, "s1", "more")
		if n, err := New().GetTranscriptPosition(ref); err != nil || n != len(lines([]byte(first))) {
			t.Errorf("turn starts at line %d, %v, want %d", n, err, len(lines([]byte(first))))
		}
		putChain(t, db, "s1", append(turn, userMsg("u2", "more"), assistantMsg("a2", "done"))...)
		got, err := c.stop("s1")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got, first) {
			t.Errorf("earlier lines changed after a resume:\n%s\nwant prefix\n%s", got, first)
		}
	})
}

// Entire refuses more than 10 MB from an agent and then saves nothing. Long
// sessions lose the middle of long tool output instead, marked where it was.
func TestCapture_LongSessionFitsAndSaysWhatWasShortened(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	msgs := []string{userMsg("u1", "ask")}
	for i := range 120 {
		id := fmt.Sprintf("t%d", i)
		msgs = append(msgs, toolMsgs(id, id, "HEAD"+strings.Repeat("lorem ip ", 11111)+"TAIL")...)
	}
	msgs = append(msgs, toolMsgs("big", "big", "BIGHEAD"+strings.Repeat("é", 10_000_000)+"BIGTAIL")...)
	putChain(t, db, "s1", append(msgs, assistantMsg("a1", "done"))...)
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 10*1024*1024 {
		t.Errorf("transcript is %d bytes", len(got))
	}
	shown := visible(t, got)
	for _, s := range []string{"ask", "done", "BIGHEAD", "BIGTAIL", "left out by Entire"} {
		if !strings.Contains(shown, s) {
			t.Errorf("transcript lost %q", s)
		}
	}
	if n, _ := New().GetTranscriptPosition(ref); n != 2*121+2 {
		t.Errorf("position = %d, want every line kept", n)
	}
	if again, err := c.stop("s1"); err != nil || again != got {
		t.Errorf("a second stop changed the transcript (%v)", err)
	}
}

// Even when messages alone exceed the limit, the newest are kept and every
// line stays in place.
func TestCapture_VeryManyMessagesFit(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
	msgs := []string{userMsg("u1", "ask")}
	for i := range 3000 {
		msgs = append(msgs, assistantMsg(fmt.Sprintf("a%d", i), strings.Repeat("word ", 1000)))
	}
	putChain(t, db, "s1", append(msgs, assistantMsg("end", "done"))...)
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 10*1024*1024 {
		t.Errorf("transcript is %d bytes", len(got))
	}
	wantText(t, visible(t, got)[len(visible(t, got))-500:], []string{"done"}, nil)
	if !strings.Contains(visible(t, got), "left out by Entire") {
		t.Error("nothing says that messages were left out")
	}
	if n, _ := New().GetTranscriptPosition(ref); n != 3002 {
		t.Errorf("position = %d, want 3002", n)
	}
}

func TestTranscript_RepeatedToolCallIDKeepsEachResult(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	putChain(t, db, "s1", append(append([]string{userMsg("u1", "x")}, toolMsgs("t1", "same", "FIRST")...), toolMsgs("t2", "same", "SECOND")...)...)
	got := string(prepare(t, ref))
	wantText(t, visible(t, got), []string{"FIRST", "SECOND"}, nil)
	again, err := encodeRecords(decodeRecords([]byte(got)))
	if err != nil || string(again) != got {
		t.Errorf("round trip changed the transcript (%v):\n%s\nwant\n%s", err, again, got)
	}
}

// addSubagent stores messages as Devin does for a subagent: with the session, on
// a chain of their own. The table layout is Devin 3000.18.13's; the rows are made
// up.
func addSubagent(t *testing.T, db *sql.DB, sessionID, agentID string, firstNode int, messages ...string) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE IF NOT EXISTS subagent_heads (session_id TEXT, agent_id TEXT, chain_node_id INTEGER, updated_at INTEGER)`)
	for i, m := range messages {
		var parent any
		if i > 0 {
			parent = firstNode + i - 1
		}
		mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at) VALUES (?, ?, ?, ?, 1798333916)`,
			sessionID, firstNode+i, parent, m)
	}
	mustExec(t, db, `INSERT INTO subagent_heads VALUES (?, ?, ?, 0)`, sessionID, agentID, firstNode+len(messages)-1)
}

// The session shows what a subagent was asked and what it reported, and says that
// its inner steps are missing.
func TestTranscript_SubagentStepsStayOut(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	putChain(t, db, "s1", append([]string{userMsg("u1", "ask")}, append(toolMsgs("t1", "c1", "REPORT"), assistantMsg("a1", "done"))...)...)
	addSubagent(t, db, "s1", "one", 100, userMsg("sub-u", "SUB-TASK"), assistantMsg("sub-a", "SUB-STEP"))
	addSubagent(t, db, "s1", "two", 200, userMsg("sub-u2", "SUB-TASK"))
	addSubagent(t, db, "another", "three", 300, userMsg("sub-u3", "SUB-TASK"))
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	got := string(prepare(t, ref))
	wantText(t, visible(t, got), []string{"ask", "REPORT", "done"}, []string{"SUB-TASK", "SUB-STEP"})
	if n := strings.Count(got, "A subagent worked here"); n != 2 {
		t.Errorf("%d notices for 2 subagents:\n%s", n, got)
	}
	if again := string(prepare(t, ref)); again != got {
		t.Errorf("a second look changed the transcript:\n%s\nwas\n%s", again, got)
	}
}

// Devin saves a subagent's result after the subagent's last message, and that may
// be in the next second.
func TestTranscript_SubagentResultStoredLater(t *testing.T) {
	result := func(call, agent string) string {
		return fmt.Sprintf(`{"message_id":"%s-result","role":"tool","tool_call_id":%q,"content":"REPORT-%s","metadata":{"extensions":{"subagent/agent_id":%q}}}`, call, call, agent, agent)
	}
	chain := []string{
		userMsg("u1", "ask"), toolMsgs("t1", "c1", "")[0], result("c1", "one"), assistantMsg("a1", "between"),
		toolMsgs("t2", "c2", "")[0], result("c2", "two"), result("c2b", "two"), assistantMsg("a2", "done"),
	}
	for name, listed := range map[string]bool{"listed": true, "not listed": false} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			putChain(t, db, "s1", chain...)
			if listed {
				addSubagent(t, db, "s1", "one", 100, assistantMsg("sub-a", "SUB-STEP"))
				addSubagent(t, db, "s1", "two", 200, assistantMsg("sub-b", "SUB-STEP"))
				mustExec(t, db, `UPDATE message_nodes SET created_at = created_at - 10 WHERE node_id >= 100`)
			}
			var got []string
			for _, r := range decodeRecords(prepare(t, filepath.Join(t.TempDir(), "s1.jsonl"))) {
				if r.Role == roleNotice {
					r.ID = "NOTE"
				}
				got = append(got, r.ID)
			}
			if want := "u1 t1-call c1-result NOTE a1 t2-call c2-result NOTE c2b-result a2"; strings.Join(got, " ") != want {
				t.Errorf("records = %v, want %s", got, want)
			}
		})
	}
}

func TestNoteSubagents_Place(t *testing.T) {
	records := []record{{ID: "gap", Role: roleNotice}, {ID: "u1", Role: roleUser}, {ID: "a1", Role: roleAssistant}, {ID: "u2", Role: roleUser}, {ID: "a2", Role: roleAssistant}, {ID: "u3", Role: roleUser}}
	times := []int64{10, 20, 30, 40, 50}
	for last, want := range map[int64]string{
		5:  "gap u1 a1 NOTE u2 a2 u3", // by a clock that is off
		20: "gap u1 a1 NOTE u2 a2 u3",
		35: "gap u1 a1 NOTE u2 a2 u3", // not between a prompt and its reply
		99: "gap u1 a1 u2 a2 NOTE u3", // not behind a prompt that waits
	} {
		var got []string
		for _, r := range noteSubagents(records, times, []subagent{{id: "one", last: last}}) {
			if r.Role == roleNotice && r.ID != "gap" {
				r.ID = "NOTE"
			}
			got = append(got, r.ID)
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("last message at %d: %s, want %s", last, s, want)
		}
	}
}

// Everything a repository has on file stays in its line, and a subagent that
// worked elsewhere is not mentioned with a turn of this one.
func TestCapture_SubagentNotices(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "one")
	chain := append([]string{userMsg("u1", "one")}, toolMsgs("t1", "c1", "OUT")...)
	putChain(t, db, "s1", chain...)
	addSubagent(t, db, "s1", "early", 100, assistantMsg("sub-a", "SUB-STEP"))
	first, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(first, "A subagent worked here") != 1 {
		t.Fatalf("transcript = %s", first)
	}
	c.hook(HookNameUserPromptSubmit, "s1", "two")
	mustExec(t, db, `DELETE FROM message_nodes WHERE node_id >= 100`)
	putChain(t, db, "s1", append(chain, userMsg("u2", "two"), assistantMsg("a2", "REPLY-TWO"))...)
	mustExec(t, db, `DELETE FROM subagent_heads`)
	addSubagent(t, db, "s1", "early", 100, assistantMsg("sub-a", "SUB-STEP"))
	addSubagent(t, db, "s1", "late", 200, assistantMsg("sub-b", "SUB-STEP"))
	second, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(second, first) {
		t.Errorf("lines moved:\n%s\nwas\n%s", second, first)
	}
	if !strings.Contains(second, "REPLY-TWO") || strings.Contains(second, "SUB-STEP") || strings.Count(second, "A subagent worked here") != 2 {
		t.Errorf("transcript = %s", second)
	}
}

// Devin Desktop and the CLI keep separate stores. If both hold an ID, the hook
// is about the one in use.
func TestLoadSession_SameIDInBothStoresUsesTheNewest(t *testing.T) {
	dir := dataDir(t)
	cli, desktop := newStore(t, dir, "cli"), newStore(t, dir, "cli-next")
	for _, newest := range []string{"cli", "desktop"} {
		putChain(t, cli, "s1", userMsg("c", "cli"))
		putChain(t, desktop, "s1", userMsg("d", "desktop"))
		db := map[string]any{"cli": cli, "desktop": desktop}[newest]
		if db == cli {
			mustExec(t, cli, `UPDATE message_nodes SET created_at = created_at + 5`)
		} else {
			mustExec(t, desktop, `UPDATE message_nodes SET created_at = created_at + 5`)
		}
		ref := filepath.Join(t.TempDir(), "s1.jsonl")
		if got := decodeRecords(prepare(t, ref)); len(got) != 1 || got[0].Text != newest {
			t.Errorf("records = %+v, want the %s session", got, newest)
		}
	}
}

// Devin 3000.18.13 creates $DEVIN_SESSIONS_DIR/cli/sessions.db (observed).
func TestLoadSession_HonoursSessionsDir(t *testing.T) {
	dir := dataDir(t)
	putChain(t, newStore(t, dir, "cli"), "s1", userMsg("u1", "moved"))
	t.Setenv("DEVIN_SESSIONS_DIR", filepath.Join(dir, "devin"))
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	got := prepare(t, filepath.Join(t.TempDir(), "s1.jsonl"))
	wantText(t, string(got), []string{"moved"}, nil)
}

func TestFormatResumeCommand_IDCannotBecomeAFlag(t *testing.T) {
	if got := New().FormatResumeCommand("-rf"); got != "devin --resume=-rf" {
		t.Errorf("FormatResumeCommand = %q", got)
	}
}

// Entire recognizes a secret by its shape. Half of one would be stored as it is.
func TestShortenText_KeepsNoPartOfAWord(t *testing.T) {
	token := "ghp_" + strings.Repeat("aB3", 12)
	for name, tc := range map[string]struct{ sep, unit string }{
		"lines":  {"\n", token},
		"spaces": {" ", token},
		"json":   {",", `"` + token + `"`},
		"blob":   {"", token},
	} {
		text := strings.Repeat(tc.unit+tc.sep, 200)
		for limit := 1000; limit < 1000+2*len(tc.unit); limit++ {
			short := shortenText(text, limit)
			if len(short) > limit+200 {
				t.Fatalf("%s: %d bytes left of a limit of %d", name, len(short), limit)
			}
			rest := strings.ReplaceAll(short, token, "")
			if strings.Contains(rest, "ghp_") || strings.Contains(rest, "aB3") {
				t.Fatalf("%s: part of a token is left at limit %d", name, limit)
			}
		}
	}
}

// addChain adds messages as a new chain after the rows already stored, which is
// how Devin compacts: the summary names the message it was made from.
func addChain(t *testing.T, db *sql.DB, sessionID string, linked bool, messages ...string) {
	t.Helper()
	var last int
	if err := db.QueryRow(`SELECT MAX(node_id) FROM message_nodes WHERE session_id = ?`, sessionID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	for i, m := range messages {
		var parent, metadata any
		if i > 0 {
			parent = last + i
		} else if linked {
			metadata = fmt.Sprintf(`{"summarized_from":%d}`, last)
		}
		mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES (?, ?, ?, ?, 1798333916, ?)`,
			sessionID, last+1+i, parent, m, metadata)
	}
	mustExec(t, db, `UPDATE sessions SET main_chain_id = ? WHERE id = ?`, last+len(messages), sessionID)
}

const summaryMsg = `{"message_id":"sum","role":"user","content":"SUMMARY","metadata":{}}`

func TestCapture_CompactionInsideATurn(t *testing.T) {
	for name, tc := range map[string]struct{ linked, commit, interrupted bool }{
		"stopped":                       {linked: true},
		"interrupted":                   {linked: true, interrupted: true},
		"stopped, no link":              {},
		"interrupted, no link":          {interrupted: true},
		"committed before, no link":     {commit: true},
		"committed before":              {linked: true, commit: true},
		"committed before, interrupted": {linked: true, commit: true, interrupted: true},
	} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.hook(HookNameUserPromptSubmit, "s1", "ask")
			putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "one"))
			if tc.commit {
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
			}
			putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "one"), assistantMsg("a2", "two"))
			addChain(t, db, "s1", tc.linked, summaryMsg, assistantMsg("a3", "three"))
			if tc.interrupted {
				c.hook(HookNameUserPromptSubmit, "s1", "next")
			} else if _, err := c.stop("s1"); err != nil {
				t.Fatal(err)
			}
			got := visible(t, readString(t, ref))
			switch {
			case tc.linked:
				wantText(t, got, []string{"ask", "one", "two", "three"}, []string{"not captured", "incomplete"})
			case tc.interrupted: // nothing shows whose the rest is
				wantText(t, got, []string{"not captured"}, []string{"three"})
			default:
				wantText(t, got, []string{"three", "incomplete"}, nil)
			}
		})
	}
}

// The rows Devin CLI 3000.18.13 adds when it compacts: a chain in which a model
// writes the summary, then the new chain, whose system messages include the
// summary. Both name the message that the summary was made from.
func TestCapture_CompactionAsTheCLIStoresIt(t *testing.T) {
	system := func(id, text string) string {
		return fmt.Sprintf(`{"message_id":%q,"role":"system","content":%q,"metadata":{}}`, id, text)
	}
	notTyped := func(id, text string) string {
		return fmt.Sprintf(`{"message_id":%q,"role":"user","content":%q,"metadata":{"is_user_input":null}}`, id, text)
	}
	type row struct {
		id, parent int // parent 0: none
		message    string
		from       int // 0: not a summary
	}
	rows := []row{
		{1, 0, system("sys", "DEVIN-PROMPT"), 0},
		{2, 1, userMsg("u1", "ask"), 0},
		{3, 2, assistantMsg("a1", "one"), 0},
		{4, 0, system("sys2", "SUMMARIZER"), 0},
		{5, 4, notTyped("m1", "CONVERSATION DEVIN-PROMPT ask one"), 0},
		{6, 5, notTyped("m2", "SUMMARIZE-NOW"), 0},
		{7, 6, assistantMsg("m3", "SUMMARY"), 3},
		{8, 1, system("skills", "SKILLS"), 0},
		{9, 8, system("sum", "CONTINUE SUMMARY"), 3},
		{10, 9, userMsg("u2", "next"), 0},
		{11, 10, assistantMsg("a2", "two"), 0},
	}
	devins := []string{"DEVIN-PROMPT", "SUMMARIZER", "CONVERSATION", "SUMMARIZE-NOW", "SUMMARY", "SKILLS", "incomplete", "not captured"}
	for head, want := range map[int][]string{
		3:  {"ask", "one"},
		7:  {"ask", "one"}, // should Devin ever name the model's chain
		9:  {"ask", "one", compactedText},
		11: {"ask", "one", compactedText, "next", "two"},
	} {
		t.Run(strconv.Itoa(head), func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			putChain(t, db, "s1", userMsg("u1", "ask"))
			mustExec(t, db, `DELETE FROM message_nodes`)
			for _, r := range rows {
				var parent, metadata any
				if r.parent != 0 {
					parent = r.parent
				}
				if r.from != 0 {
					metadata = fmt.Sprintf(`{"summarized_from":%d,"num_tokens_preceding":null,"is_system_prefix":null}`, r.from)
				}
				mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES ('s1', ?, ?, ?, 1798333916, ?)`,
					r.id, parent, r.message, metadata)
			}
			mustExec(t, db, `UPDATE sessions SET main_chain_id = ? WHERE id = 's1'`, head)
			ref := filepath.Join(t.TempDir(), "s1.jsonl")
			got := string(prepare(t, ref))
			wantText(t, got, want, devins)
			if n := strings.Count(got, compactedText); n != strings.Count(strings.Join(want, "\n"), compactedText) {
				t.Errorf("%d compaction markers", n)
			}
			if again := string(prepare(t, ref)); again != got {
				t.Errorf("a second look changed the transcript:\n%s\nwas\n%s", again, got)
			}
		})
	}
}

// Devin stores the conversation again on resume. Whether the copy of a summary
// keeps its link is not known.
func TestCapture_CompactedConversationStoredAgain(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "one"))
	addChain(t, db, "s1", true, summaryMsg, assistantMsg("a2", "two"))
	addChain(t, db, "s1", false, summaryMsg, assistantMsg("a2", "two"), assistantMsg("a3", "three"))
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, visible(t, got), []string{"ask", "one", "two", "three"}, []string{"not captured", "incomplete"})
	if n := strings.Count(got, `"two"`); n != 1 {
		t.Errorf("a message is stored %d times", n)
	}
}

// Compaction must not hide that the session was elsewhere in between.
func TestCapture_CompactionAfterWorkElsewhere(t *testing.T) {
	for i := range 4 {
		linked, committed := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("linked=%t,committed=%t", linked, committed), func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			a, b := newRepo(t), newRepo(t)
			a.enter()
			a.hook(HookNameSessionStart, "s1", "")
			ref := a.hook(HookNameUserPromptSubmit, "s1", "ask-a")
			if committed {
				putChain(t, db, "s1", userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a"))
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
			}
			b.enter()
			b.hook(HookNameUserPromptSubmit, "s1", "ask-b")
			putChain(t, db, "s1", userMsg("u1", "ask-a"), assistantMsg("a1", "reply-a"), userMsg("u2", "ask-b"), assistantMsg("a2", "reply-b"))
			addChain(t, db, "s1", linked, summaryMsg, assistantMsg("a3", "late-b"))
			a.enter()
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			wantText(t, readString(t, ref), []string{"[Entire]"}, []string{"ask-b", "reply-b", "SUMMARY", "late-b"})
			if linked || committed {
				wantText(t, readString(t, ref), []string{"ask-a", "reply-a"}, nil)
			}

			// Back here, the summary still tells of the other repository.
			a.hook(HookNameUserPromptSubmit, "s1", "back")
			addNode(t, db, "s1", userMsg("u3", "back"))
			addChain(t, db, "s1", linked, strings.ReplaceAll(summaryMsg, "sum", "sum2"), assistantMsg("a4", "last-a"))
			got, err := a.stop("s1")
			if err != nil {
				t.Fatal(err)
			}
			wantText(t, got, []string{"last-a"}, []string{"ask-b", "reply-b", "SUMMARY", "late-b"})
		})
	}
}

// addNode adds a message to the end of the session's current chain.
func addNode(t *testing.T, db *sql.DB, sessionID, message string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at)
		SELECT id, main_chain_id + 1, main_chain_id, ?, 1798333916 FROM sessions WHERE id = ?`, message, sessionID)
	mustExec(t, db, `UPDATE sessions SET main_chain_id = main_chain_id + 1 WHERE id = ?`, sessionID)
}

// Nobody has recorded that Devin stores a prompt exactly as its hooks report it.
func TestCapture_StoredPromptDiffersFromTheHook(t *testing.T) {
	for name, stored := range map[string]func(string) string{
		"newline": func(s string) string { return s + "\n" },
		"context": func(s string) string { return "<open file>\n" + s },
	} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			var msgs []string
			var got string
			for i, ask := range []string{"first", "second", "third"} {
				msgs = append(msgs, userMsg(fmt.Sprint("u", i), stored(ask)))
				putChain(t, db, "s1", msgs...) // Devin may store it before the hook runs
				c.hook(HookNameUserPromptSubmit, "s1", ask)
				msgs = append(msgs, assistantMsg(fmt.Sprint("a", i), "reply-"+ask))
				putChain(t, db, "s1", msgs...)
				var err error
				if got, err = c.stop("s1"); err != nil {
					t.Fatal(err)
				}
			}
			wantText(t, visible(t, got), []string{"first", "reply-first", "second", "reply-second", "third", "reply-third"}, []string{"[Entire]"})
		})
	}
}

// Without proof that a message was written here it is left out, whoever's it is.
func TestCapture_InterruptedHereThenWorkedElsewhere(t *testing.T) {
	const long = time.Hour
	for name, tc := range map[string]struct {
		here, elsewhere []string // messages stored in A, then in B
		want            []string
	}{
		"B starts with an untyped message": {
			[]string{userMsg("u1", "ASK-A"), assistantMsg("a1", "REPLY-A")},
			[]string{untypedMsg("x1", "UNTYPED-B"), assistantMsg("b1", "REPLY-B")},
			[]string{"ASK-A", "REPLY-A"},
		},
		"the same, while a tool runs in A": {
			append([]string{userMsg("u1", "ASK-A")}, toolMsgs("t", "call", "OUT-A")[:1]...),
			[]string{untypedMsg("x1", "UNTYPED-B"), assistantMsg("b1", "REPLY-B")},
			[]string{"ASK-A"},
		},
		"A's prompt never stored, the same words in B later": {
			nil,
			[]string{userMsgAt("u2", "ASK-A", time.Now().Add(long)), assistantMsg("b1", "REPLY-B")},
			nil,
		},
		"the same, with no time on it": {
			nil,
			[]string{`{"message_id":"u2","role":"user","content":"ASK-A","metadata":{"is_user_input":true}}`, assistantMsg("b1", "REPLY-B")},
			nil,
		},
		"A's prompt never stored, another one in B right away": {
			nil,
			[]string{userMsg("u2", "ASK-B"), assistantMsg("b1", "REPLY-B")},
			nil,
		},
		"A's prompt never stored, B starts untyped": {
			nil,
			[]string{untypedMsg("x1", "UNTYPED-B"), assistantMsg("b1", "REPLY-B")},
			nil,
		},
	} {
		for _, next := range []string{"commit", "session end", "next prompt", "next turn"} {
			t.Run(name+", "+next, func(t *testing.T) {
				db := newStore(t, dataDir(t), "cli")
				a, b := newRepo(t), newRepo(t)
				a.fire(HookNameSessionStart, "", "")
				ref := a.fire(HookNameUserPromptSubmit, "p1", "ASK-A")
				putChain(t, db, "s1", tc.here...)
				b.fire(HookNameSessionStart, "", "")
				all := append(slices.Clone(tc.here), tc.elsewhere...)
				putChain(t, db, "s1", all...)

				a.enter()
				switch next {
				case "commit":
				case "session end":
					// Devin's last prompt was sent in B.
					a.fire(HookNameSessionEnd, "p2", "")
				default:
					a.fire(HookNameUserPromptSubmit, "p3", "BACK-A")
					if next == "next turn" {
						putChain(t, db, "s1", append(all, userMsg("u3", "BACK-A"), assistantMsg("a3", "LAST-A"))...)
						a.fire(HookNameStop, "p3", "")
					}
				}
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
				got := readString(t, ref)
				wantText(t, got, append(tc.want, "[Entire]"), []string{"UNTYPED-B", "ASK-B", "REPLY-B"})
				if next == "next turn" {
					wantText(t, got, []string{"BACK-A", "LAST-A"}, nil)
				}
			})
		}
	}
}

// All hooks of a turn share an ID, so a turn that ends here with the ID it
// started with was here throughout. Nothing of it is left out. If the session ends
// first the turn was interrupted, and its window may have been closed much later.
func TestCapture_WholeTurnIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		ending        string
		kept, leftOut []string
	}{
		"stop":        {HookNameStop, []string{"ASK", "ONE", "TWO", "STEER", "THREE", "STEER-AGAIN", "FOUR"}, []string{"[Entire]"}},
		"session end": {HookNameSessionEnd, []string{"[Entire]"}, []string{"TWO", "STEER", "THREE", "FOUR"}},
	} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t, dataDir(t), "cli")
			c := newRepo(t)
			c.fire(HookNameSessionStart, "", "")
			ref := c.fire(HookNameUserPromptSubmit, "p1", "ASK")
			msgs := []string{
				untypedMsg("x0", "CONTEXT"), userMsgAt("u1", "ASK in other words", time.Now().Add(-time.Hour)), assistantMsg("a1", "ONE"),
				untypedMsg("x1", "REMINDER"), assistantMsg("a2", "TWO"),
				userMsg("u2", "STEER"), assistantMsg("a3", "THREE"),
				userMsg("u3", "STEER-AGAIN"), assistantMsg("a4", "FOUR"),
			}
			putChain(t, db, "s1", msgs[:3]...)
			if err := New().PrepareTranscript(ref); err != nil { // a commit
				t.Fatal(err)
			}
			putChain(t, db, "s1", msgs...)
			c.fire(tc.ending, "p1", "")
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			wantText(t, visible(t, readString(t, ref)), tc.kept, tc.leftOut)
		})
	}
}

// If the prompt's hook could not read the store, what came before it was not
// set apart, and the shared ID proves nothing about that.
func TestCapture_StoreBusyWhenTheTurnStarts(t *testing.T) {
	dir := dataDir(t)
	db := newStore(t, dir, "cli")
	a := newRepo(t)
	a.fire(HookNameSessionStart, "", "")
	msgs := []string{userMsg("u1", "ASK-B"), assistantMsg("b1", "REPLY-B")}
	putChain(t, db, "s1", msgs...)
	mustExec(t, db, `ALTER TABLE message_nodes RENAME TO away`)
	ref := a.fire(HookNameUserPromptSubmit, "p1", "ASK-A")
	mustExec(t, db, `ALTER TABLE away RENAME TO message_nodes`)
	putChain(t, db, "s1", append(msgs, userMsg("u2", "ASK-A"), assistantMsg("a1", "REPLY-A"))...)
	a.fire(HookNameStop, "p1", "")
	wantText(t, readString(t, ref), []string{"ASK-A", "REPLY-A", "not captured"}, []string{"ASK-B", "REPLY-B"})
}

// Saving can fail when the turn ends. A later try knows as much as the first, but
// nothing about what the session did in the meantime.
func TestCapture_TurnThatCouldNotBeSavedAtItsEnd(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	a := newRepo(t)
	a.fire(HookNameSessionStart, "", "")
	a.fire(HookNameUserPromptSubmit, "p1", "in other words")
	msgs := []string{userMsg("u1", "ASK-A"), assistantMsg("a1", "REPLY-A")}
	putChain(t, db, "s1", msgs...)
	mustExec(t, db, `ALTER TABLE message_nodes RENAME TO away`)
	ref := a.fire(HookNameStop, "p1", "")
	if err := New().PrepareTranscript(ref); err == nil {
		t.Error("the failure was not reported")
	}
	mustExec(t, db, `ALTER TABLE away RENAME TO message_nodes`)
	later := time.Now().Add(time.Hour)
	putChain(t, db, "s1", append(msgs, userMsgAt("u2", "ASK-B", later),
		strings.Replace(assistantMsg("b1", "REPLY-B"), "2026-12-27T01:11:56Z", later.UTC().Format(time.RFC3339), 1))...)
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	wantText(t, readString(t, ref), []string{"ASK-A", "REPLY-A"}, []string{"ASK-B", "REPLY-B"})
}

// A prompt interrupted before any reply is certain to be this repository's, and
// is not mistaken for the next one.
func TestCapture_PromptInterruptedBeforeAnyReply(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	c.fire(HookNameUserPromptSubmit, "p1", "FIRST")
	msgs := []string{userMsg("u1", "FIRST")}
	putChain(t, db, "s1", msgs...)
	ref := c.fire(HookNameUserPromptSubmit, "p2", "SECOND")
	putChain(t, db, "s1", append(msgs, userMsg("u2", "SECOND"), assistantMsg("a2", "REPLY"))...)
	c.fire(HookNameStop, "p2", "")
	wantText(t, readString(t, ref), []string{"FIRST", "SECOND", "REPLY"}, []string{"[Entire]"})
}

func TestCapture_CommitDuringATurnIgnoresSpacingInThePrompt(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	ref := c.fire(HookNameUserPromptSubmit, "p1", "fix  the bug")
	putChain(t, db, "s1", userMsg("u1", "fix the bug\n"), assistantMsg("a1", "REPLY"))
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	wantText(t, readString(t, ref), []string{"fix the bug", "REPLY"}, []string{"[Entire]"})
}

func TestCapture_MessagesKeptByCompactionAreSavedOnce(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	c.fire(HookNameUserPromptSubmit, "p1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "KEPT"))
	addChain(t, db, "s1", true, summaryMsg, assistantMsg("a1", "KEPT"), assistantMsg("a2", "AFTER"))
	ref := c.fire(HookNameStop, "p1", "")
	got := readString(t, ref)
	for _, text := range []string{"KEPT", "AFTER"} {
		if n := strings.Count(got, `"`+text+`"`); n != 1 {
			t.Errorf("%s is saved %d times", text, n)
		}
	}
}

func TestConversation_SummaryLinksInACircle(t *testing.T) {
	node := messageNode{NodeID: 1, ChatMessage: summaryMsg}
	done := make(chan int, 1)
	go func() {
		messages, _ := conversation([]messageNode{node}, sql.NullInt64{Int64: 1, Valid: true}, map[string]int64{"sum": 1})
		done <- len(messages)
	}()
	select {
	case n := <-done:
		if n != 1 {
			t.Errorf("%d messages, want 1", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("does not end")
	}
}

// The transcript may only be removed when Entire has all of it.
func TestSavedByEntire(t *testing.T) {
	c := newRepo(t)
	ref := c.fire(HookNameSessionStart, "", "")
	const transcript = "0123456789"
	if err := os.WriteFile(ref, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ref)
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o750); err != nil {
		t.Fatal(err)
	}
	for size, want := range map[int]bool{len(transcript): true, len(transcript) - 1: false} {
		if err := os.WriteFile(state, fmt.Appendf(nil, `{"checkpoint_transcript_size":%d}`, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := savedByEntire(ref, info); got != want {
			t.Errorf("checkpoint of %d bytes: saved = %t, want %t", size, got, want)
		}
	}
	c.saveStoredCopy("s1", transcript)
	stored := filepath.Join(c.repo, ".entire", "metadata", "s1", "full.jsonl")
	for age, want := range map[time.Duration]bool{time.Minute: true, -time.Minute: false} {
		at := info.ModTime().Add(age)
		if err := os.Chtimes(stored, at, at); err != nil {
			t.Fatal(err)
		}
		if got := savedByEntire(ref, info); got != want {
			t.Errorf("copy made %v after the transcript: saved = %t, want %t", age, got, want)
		}
	}
}

func TestCapture_RefusesToWriteThroughLinks(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	ref := c.fire(HookNameSessionStart, "", "")
	putChain(t, db, "s1", userMsg("u1", "ASK"), assistantMsg("a1", "REPLY"))
	outside := t.TempDir()
	if err := os.RemoveAll(filepath.Dir(ref)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Dir(ref)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	c.enter()
	for _, verb := range []string{HookNameUserPromptSubmit, HookNameStop} {
		_, _ = New().ParseHook(verb, []byte(`{"session_id":"s1","prompt_id":"p1","prompt":"ASK"}`))
	}
	if err := New().PrepareTranscript(ref); err == nil {
		t.Error("the link was not reported")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written through the link: %v", entries)
	}
}

// A prompt sent elsewhere may be the last message when a turn starts here.
func TestCapture_UnansweredPromptFromElsewhere(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	msgs := []string{userMsg("u1", "ASK-B")}
	putChain(t, db, "s1", msgs...)
	c.fire(HookNameUserPromptSubmit, "p2", "ASK-A")
	putChain(t, db, "s1", append(msgs, userMsg("u2", "ASK-A"), assistantMsg("a2", "REPLY-A"))...)
	ref := c.fire(HookNameStop, "p2", "")
	wantText(t, readString(t, ref), []string{"ASK-A", "REPLY-A", "[Entire] 1 earlier message"}, []string{"ASK-B"})
}

// If the store could not be read when the turn started, the same words may have
// been sent elsewhere just before.
func TestCapture_CommitAfterTheStoreWasBusyAtTheStart(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	putChain(t, db, "s1", userMsg("u0", "older"), assistantMsg("a0", "answer"))
	c.fire(HookNameSessionStart, "", "")
	mustExec(t, db, `ALTER TABLE message_nodes RENAME TO away`)
	ref := c.fire(HookNameUserPromptSubmit, "p1", "go on")
	mustExec(t, db, `ALTER TABLE away RENAME TO message_nodes`)
	putChain(t, db, "s1", userMsg("u0", "older"), assistantMsg("a0", "answer"), userMsg("u1", "go on"), assistantMsg("b1", "REPLY-B"),
		userMsg("u2", "go on"), assistantMsg("a1", "REPLY-A"))
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	wantText(t, readString(t, ref), []string{"[Entire]"}, []string{"REPLY-B"})
}

// Two hooks without an ID are not known to belong to the same turn.
func TestCapture_HooksWithoutPromptIDs(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	c.fire(HookNameUserPromptSubmit, "", "ASK-A")
	putChain(t, db, "s1", userMsg("u1", "ASK-A"), assistantMsg("a1", "REPLY-A"),
		userMsg("u2", "ASK-B"), assistantMsg("a2", "REPLY-B"),
		userMsg("u3", "BACK"), assistantMsg("a3", "LAST-A"))
	ref := c.fire(HookNameStop, "", "")
	wantText(t, readString(t, ref), []string{"ASK-A", "REPLY-A", "BACK", "LAST-A"}, []string{"ASK-B", "REPLY-B"})
}

// If the start of a turn was missed, a message that nobody typed may have started it.
func TestCapture_MissedStartOfATurnNobodyTyped(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	putChain(t, db, "s1", userMsg("u1", "ASK-B"), assistantMsg("a1", "REPLY-B"), untypedMsg("u2", "AUTO"), assistantMsg("a2", "LAST"))
	ref := c.fire(HookNameStop, "p9", "")
	wantText(t, readString(t, ref), []string{"LAST"}, []string{"ASK-B", "REPLY-B"})
}

// What stands before the turn's prompt is not part of it.
func TestCapture_CommitWithOlderMessagesBeforeThePrompt(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.fire(HookNameSessionStart, "", "")
	msgs := []string{userMsg("u1", "ASK-B")}
	putChain(t, db, "s1", msgs...)
	ref := c.fire(HookNameUserPromptSubmit, "p1", "ASK-A")
	putChain(t, db, "s1", append(msgs, assistantMsg("a1", "REPLY-B"), userMsg("u2", "ASK-A"), assistantMsg("a2", "REPLY-A"))...)
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	wantText(t, readString(t, ref), []string{"[Entire]"}, []string{"ASK-B", "REPLY-B"})
}

// Devin stores a prompt that names a file or a command expanded, and may add
// messages of its own to it, all before the hook runs.
func TestCapture_PromptStoredExpanded(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.hook(HookNameUserPromptSubmit, "s1", "first")
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "PARTIAL")) // interrupted
	reminder := `{"message_id":"r1","role":"user","content":"reminder"}`
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "PARTIAL"), userMsg("u2", "<file>x</file> second"), reminder)
	c.hook(HookNameUserPromptSubmit, "s1", "@x second")
	offset, err := New().GetTranscriptPosition(ref)
	if err != nil {
		t.Fatal(err)
	}
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "PARTIAL"), userMsg("u2", "<file>x</file> second"), reminder, assistantMsg("a2", "DONE"))
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	after, _ := compactRecords(recordsFrom(decodeRecords([]byte(got)), offset))
	wantText(t, string(after), []string{"second", "DONE"}, []string{"first", "PARTIAL"})
	wantText(t, got, []string{"first", "PARTIAL"}, []string{"not captured"})
}

// The same, but the stored prompt is an older one that was never answered, from
// another repository. Neither it nor what Devin added to it is saved.
func TestCapture_OlderPromptWithReminderIsLeftOut(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	c.hook(HookNameUserPromptSubmit, "s1", "first")
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "HERE"))
	if _, err := c.stop("s1"); err != nil {
		t.Fatal(err)
	}
	reminder := `{"message_id":"r1","role":"user","content":"ELSEWHERE reminder"}`
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "HERE"), userMsg("u2", "ELSEWHERE prompt"), reminder)
	c.hook(HookNameUserPromptSubmit, "s1", "third")
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "HERE"), userMsg("u2", "ELSEWHERE prompt"), reminder, userMsg("u3", "third"), assistantMsg("a3", "DONE"))
	got, err := c.stop("s1")
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, []string{"HERE", "third", "DONE", "2 earlier messages"}, []string{"ELSEWHERE"})
}

func TestLeaveForLater(t *testing.T) {
	user := func(id, text string) record { return record{ID: id, Role: roleUser, Text: text} }
	summary := record{ID: "c", Role: roleUser, Text: compactedText, Synthetic: true}
	for name, tc := range map[string]struct {
		current []record
		want    int
	}{
		"the prompt":              {[]record{user("u1", "ask")}, 0},
		"a prompt on file":        {[]record{user("old", "other"), user("u1", "ask")}, 1},
		"the same prompt on file": {[]record{user("old", "ask")}, 1},
		"before a compaction":     {[]record{user("u1", "ask"), summary}, 2},
	} {
		if got := (*turn)(nil).leaveForLater(tc.current, map[string]bool{"old": true}, "ask"); got != tc.want {
			t.Errorf("%s: got %d, want %d", name, got, tc.want)
		}
	}
}

func TestCapture_FirstToolKeepsOnlyThisInterruptedTurn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	putChain(t, db, "s1", userMsg("u1", "ask"))
	ref := c.prompt("s1", "p1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "REPLY-HERE"), userMsg("u2", "another"), assistantMsg("a2", "REPLY-ELSEWHERE"))
	c.send(HookNamePostToolUse, toolPayload("s1", "other", "write", "{}", "{}"))
	wantText(t, readString(t, ref), nil, []string{"REPLY-HERE", "REPLY-ELSEWHERE"})
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "write", "{}", "{}"))
	wantText(t, readString(t, ref), []string{"REPLY-HERE"}, []string{"REPLY-ELSEWHERE"})
}
