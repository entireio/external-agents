package devin

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// The order and the fields of these hooks are those seen in real cloud sessions.
// The conversations are made up.

const cloudID = "devin-0123456789abcdef0123456789abcdef"

func cloudRepo(t *testing.T) (ref string) {
	t.Helper()
	t.Setenv("ENTIRE_REPO_ROOT", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	return sessionRefForID(cloudID)
}

// send fires a hook and returns the type of event Entire is told of, or 0.
func send(t *testing.T, hookName, promptID, fields string) int {
	t.Helper()
	event := sendEvent(t, hookName, promptID, fields)
	if event == nil {
		return 0
	}
	return event.Type
}

func sendEvent(t *testing.T, hookName, promptID, fields string) *protocol.EventJSON {
	t.Helper()
	event, err := New().ParseHook(hookName, fmt.Appendf(nil, `{"session_id":%q,"prompt_id":%q%s}`, cloudID, promptID, fields))
	if err != nil {
		t.Errorf("%s: %v", hookName, err)
	}
	return event
}

func promptField(text string) string { return fmt.Sprintf(`,"prompt":%q`, text) }

func replyField(text string) string { return fmt.Sprintf(`,"last_assistant_message":%q`, text) }

func toolFields(name, input, output string) string {
	return fmt.Sprintf(`,"tool_name":%q,"tool_input":%s,"tool_response":{"success":true,"output":%q,"error":null}`, name, input, output)
}

// prepared returns the transcript as Entire reads it at a commit or a turn's end.
func prepared(t *testing.T, ref string) []record {
	t.Helper()
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	records, err := readRecords(ref)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

// texts lists what each record shows: a text, or the name of a tool.
func texts(records []record) []string {
	var all []string
	for _, r := range records {
		text := r.Text
		if len(r.ToolCalls) > 0 {
			text = r.ToolCalls[0].Name
		}
		all = append(all, text)
	}
	return all
}

func wantTexts(t *testing.T, records []record, want ...string) {
	t.Helper()
	if got := texts(records); !slices.Equal(got, want) {
		t.Errorf("transcript:\n%q\nwant:\n%q", got, want)
	}
}

func wantTypes(t *testing.T, got, want []int) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func position(t *testing.T, ref string) int {
	t.Helper()
	n, err := New().GetTranscriptPosition(ref)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

const noPrompt = "[Entire] Devin did not report the prompt when this turn started."

func TestCloud_Turns(t *testing.T) {
	ref := cloudRepo(t)
	event := sendEvent(t, HookNameUserPromptSubmit, "p1", promptField(testChatTag+"add a file"+chatTagClose))
	if event == nil || event.Type != eventTurnStart || event.Prompt != "add a file" || event.SessionRef != ref {
		t.Fatalf("prompt: %+v", event)
	}
	first := position(t, ref)
	send(t, HookNamePostToolUse, "p1", toolFields("write", `{"file_path":"/r/a.txt"}`, "written"))
	send(t, HookNamePostToolUse, "p1", `,"tool_name":"edit","tool_input":{"file_path":"/r/b.txt"},"tool_response":{"success":false,"output":"","error":"no such file"}`)
	atCommit := readString(t, ref)
	wantTypes(t, []int{send(t, HookNameStop, "p1", replyField("added"))}, []int{eventTurnEnd})

	send(t, HookNameUserPromptSubmit, "p2", promptField("thanks"))
	second := position(t, ref)
	send(t, HookNameStop, "p2", replyField("welcome"))

	records := prepared(t, ref)
	wantTexts(t, records, "add a file", "write", "written", "edit", "no such file", "added", "thanks", "welcome")
	if !strings.HasPrefix(readString(t, ref), atCommit) {
		t.Error("earlier lines changed")
	}
	wantTexts(t, records[first:second], "add a file", "write", "written", "edit", "no such file", "added")
	if files, _, err := New().ExtractModifiedFiles(ref, 0); err != nil || !slices.Equal(files, []string{"/r/a.txt"}) {
		t.Errorf("files = %v, %v", files, err)
	}
	if prompts, err := New().ExtractPrompts(ref, second); err != nil || !slices.Equal(prompts, []string{"thanks"}) {
		t.Errorf("prompts of the second turn = %v, %v", prompts, err)
	}
}

func TestCloud_SenderIsNotSaved(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField(testChatTag+"fix it"+chatTagClose))
	waiting := readString(t, waitingPath(ref))
	send(t, HookNameStop, "p1", replyField("done"))
	for _, saved := range []string{waiting, readString(t, ref)} {
		if !strings.Contains(saved, "fix it") || strings.Contains(strings.ToLower(saved), "ada") {
			t.Errorf("saved:\n%s", saved)
		}
	}
}

// Devin's website does not report the first prompt of a session. The turn then
// starts with the first tool, before it runs if the plugin reports that.
func TestCloud_PromptNotReported(t *testing.T) {
	for name, before := range map[string]bool{"before the tool": true, "after the tool": false} {
		t.Run(name, func(t *testing.T) {
			ref := cloudRepo(t)
			var got []int
			if before {
				got = append(got, send(t, HookNamePreToolUse, "p1", `,"tool_name":"exec","tool_input":{}`))
				wantTexts(t, prepared(t, ref), noPrompt) // the tool commits
			}
			got = append(got, send(t, HookNamePostToolUse, "p1", toolFields("exec", `{}`, "committed")), send(t, HookNameStop, "p1", replyField("done")))
			if want := []int{eventTurnStart, eventTurnEnd}; !slices.Equal(slices.DeleteFunc(got, func(e int) bool { return e == 0 }), want) {
				t.Errorf("events = %v, want %v", got, want)
			}
			wantTexts(t, prepared(t, ref), noPrompt, "exec", "committed", "done")
		})
	}
}

func TestCloud_NothingReportedButTheEnd(t *testing.T) {
	ref := cloudRepo(t)
	wantTypes(t, []int{send(t, HookNameStop, "p1", replyField("done"))}, []int{eventTurnEnd})
	wantTexts(t, prepared(t, ref), noPrompt, "done")
}

// The prompt's hook and the first tool's run at the same time.
func TestCloud_LatePrompt(t *testing.T) {
	ref := cloudRepo(t)
	wantTypes(t, []int{
		send(t, HookNamePostToolUse, "p1", toolFields("read", `{}`, "text")),
		send(t, HookNameUserPromptSubmit, "p1", promptField("ask")),
		send(t, HookNameStop, "p1", replyField("done")),
	}, []int{eventTurnStart, 0, eventTurnEnd})
	wantTexts(t, prepared(t, ref), noPrompt, "read", "text", "ask", "done")
}

// An interrupted turn has no end. Its prompt is not part of the next turn.
func TestCloud_InterruptedTurn(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("interrupted"))
	send(t, HookNameUserPromptSubmit, "p2", promptField("second"))
	from := position(t, ref)
	send(t, HookNameStop, "p2", replyField("done"))
	records := prepared(t, ref)
	wantTexts(t, records, "interrupted", "second", "done")
	wantTexts(t, records[from:], "second", "done")
}

// A tool that was started in the background reports its result in the next turn.
func TestCloud_ToolEndsInTheNextTurn(t *testing.T) {
	cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("first"))
	send(t, HookNameStop, "p1", replyField("started"))
	send(t, HookNameUserPromptSubmit, "p2", promptField("second"))
	wantTypes(t, []int{
		send(t, HookNamePostToolUse, "p1", toolFields("exec", `{}`, "finished")),
		send(t, HookNameStop, "p2", replyField("done")),
	}, []int{0, eventTurnEnd})
}

// A command that was started in the background can end after the reply. That is no work
// that a Stop will end, and it does not hide that the turn has ended.
func TestCloud_CommandEndsAfterTheReply(t *testing.T) {
	const again = "[Entire] Devin went on working after this reply."
	late := func(t *testing.T, promptID string) int {
		t.Helper()
		return send(t, HookNamePostToolUse, promptID, toolFields("exec", `{}`, "finished"))
	}
	for name, from := range map[string]string{"of this turn": "p2", "of the turn before": "p1"} {
		t.Run(name, func(t *testing.T) {
			ref := cloudRepo(t)
			send(t, HookNameUserPromptSubmit, "p1", promptField("first"))
			send(t, HookNameStop, "p1", replyField("started"))
			send(t, HookNameUserPromptSubmit, "p2", promptField("second"))
			wantTypes(t, []int{
				send(t, HookNameStop, "p2", replyField("done")),
				late(t, from),
				send(t, HookNameStop, "p2", replyField("done")), // a late copy
				send(t, HookNamePreToolUse, "p2", `,"tool_name":"exec"`),
				send(t, HookNameStop, "p2", replyField("more")),
			}, []int{eventTurnEnd, 0, 0, eventTurnStart, eventTurnEnd})
			wantTexts(t, prepared(t, ref), "first", "started", "second", "done", "exec", "finished", again, "more")
		})
		t.Run(name+", then only words", func(t *testing.T) {
			ref := cloudRepo(t)
			send(t, HookNameUserPromptSubmit, "p1", promptField("first"))
			send(t, HookNameStop, "p1", replyField("started"))
			send(t, HookNameUserPromptSubmit, "p2", promptField("second"))
			send(t, HookNameStop, "p2", replyField("done"))
			wantTypes(t, []int{late(t, from), send(t, HookNameStop, "p2", replyField("more"))}, []int{0, eventTurnEnd})
			wantTexts(t, prepared(t, ref), "first", "started", "second", "done", "exec", "finished", "more")
		})
	}
}

// Entire's hooks can be installed twice, by the plugin and in the repository.
func TestCloud_EveryHookTwice(t *testing.T) {
	ref := cloudRepo(t)
	twice := func(hookName, promptID, fields string) int {
		var got [2]int
		var wg sync.WaitGroup
		for i := range got {
			wg.Go(func() { got[i] = send(t, hookName, promptID, fields) })
		}
		wg.Wait()
		if got[0] != 0 && got[1] != 0 {
			t.Errorf("%s was reported twice", hookName)
		}
		return got[0] + got[1]
	}
	for _, p := range []string{"p1", "p2"} {
		wantTypes(t, []int{
			twice(HookNameUserPromptSubmit, p, promptField("ask "+p)),
			twice(HookNamePreToolUse, p, `,"tool_name":"exec"`),
			twice(HookNamePostToolUse, p, toolFields("exec", `{}`, "ran")),
			twice(HookNameStop, p, replyField("done "+p)),
		}, []int{eventTurnStart, 0, 0, eventTurnEnd})
	}
	wantTypes(t, []int{send(t, HookNameStop, "p1", replyField("done p1"))}, []int{0}) // a late copy
	wantTexts(t, prepared(t, ref), "ask p1", "exec", "ran", "done p1", "ask p2", "exec", "ran", "done p2")
}

// Another hook can send Devin back to work at the end of a turn.
func TestCloud_TurnEndsAgain(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("ask"))
	wantTypes(t, []int{
		send(t, HookNameStop, "p1", replyField("done")),
		send(t, HookNamePostToolUse, "p1", toolFields("read", `{}`, "more")),
		send(t, HookNameStop, "p1", replyField("done")),
		send(t, HookNamePostToolUse, "p1", toolFields("read", `{}`, "more")), // a late copy
		send(t, HookNameStop, "p1", replyField("done")),                      // and another
		send(t, HookNamePreToolUse, "p1", `,"tool_name":"exec"`),
		send(t, HookNamePostToolUse, "p1", toolFields("exec", `{}`, "even more")),
		send(t, HookNameStop, "p1", replyField("done")),
		send(t, HookNameStop, "p1", replyField("only words")),
	}, []int{eventTurnEnd, eventTurnStart, eventTurnEnd, 0, 0, eventTurnStart, 0, eventTurnEnd, eventTurnEnd})
	const again = "[Entire] Devin went on working after this reply."
	wantTexts(t, prepared(t, ref), "ask", "done", again, "read", "more", "done", again, "exec", "even more", "done", "only words")
}

// Entire takes the turn's position after the hook that starts it. By then another hook
// may have run, and what it recorded is still part of the turn.
func TestCloud_HookBeforeEntireTakesThePosition(t *testing.T) {
	for name, hook := range map[string][2]string{
		"same prompt again": {HookNameUserPromptSubmit, promptField("ask")},
		"first tool":        {HookNamePostToolUse, toolFields("exec", `{}`, "ran")},
	} {
		t.Run(name, func(t *testing.T) {
			ref := cloudRepo(t)
			send(t, HookNameUserPromptSubmit, "p1", promptField("ask"))
			send(t, hook[0], "p1", hook[1])
			from := position(t, ref)
			send(t, HookNameStop, "p1", replyField("done"))
			if turn := texts(prepared(t, ref)[from:]); turn[0] != "ask" {
				t.Errorf("the turn is %q", turn)
			}
		})
	}
}

func TestCloud_ToolsSideBySide(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("ask"))
	const tools = 20
	var wg sync.WaitGroup
	for i := range tools {
		wg.Go(func() {
			send(t, HookNamePostToolUse, "p1", toolFields("exec", `{}`, fmt.Sprintf("output %d.", i)))
		})
	}
	wg.Wait()
	all := strings.Join(texts(prepared(t, ref)), "\n")
	for i := range tools {
		if strings.Count(all, fmt.Sprintf("output %d.", i)) != 1 {
			t.Errorf("output %d is not there once", i)
		}
	}
}

// Entire refuses a transcript of more than 10 MB and then saves nothing.
func TestCloud_LongSessionStaysSmall(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("ask"))
	// Start just below the limit, as many long outputs would.
	full := newRecord("p0", "full", roleAssistant)
	full.Text = strings.Repeat("x", nearlyFull-maxCloudText)
	data, err := encodeRecords([]record{full})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref, data, 0o600); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a line\n", maxCloudText)
	for i := range 20 {
		send(t, HookNamePostToolUse, "p1", toolFields("write", fmt.Sprintf(`{"file_path":"/r/%d","content":%q}`, i, long), long))
	}
	// Even short calls add up, so near the limit only edits are kept.
	full.ID, full.Text = "more", strings.Repeat("x", full10MB-nearlyFull)
	if data, err = encodeRecords(append(prepared(t, ref), full)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref, data, 0o600); err != nil {
		t.Fatal(err)
	}
	send(t, HookNamePostToolUse, "p1", toolFields("exec", `{}`, "not kept"))
	send(t, HookNamePostToolUse, "p1", toolFields("write", `{"file_path":"/r/last"}`, "kept"))
	send(t, HookNameStop, "p1", replyField("short reply"))
	records := prepared(t, ref)
	if slices.Contains(texts(records), "not kept") {
		t.Error("the transcript still grows")
	}
	if info, err := os.Stat(ref); err != nil || info.Size() > 10_000_000 {
		t.Errorf("transcript: %+v, %v", info, err)
	}
	if files, _, err := New().ExtractModifiedFiles(ref, 0); err != nil || len(files) != 21 {
		t.Errorf("%d files, %v", len(files), err)
	}
	if last := records[len(records)-1]; last.Text != "short reply" {
		t.Errorf("last reply = %q", last.Text)
	}
}

// The first copy makes the transcript nearly full, so the second is cut shorter.
func TestCloud_ReplyTwiceWhenNearlyFull(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("ask"))
	full := newRecord("p0", "full", roleAssistant)
	full.Text = strings.Repeat("x", nearlyFull-1000)
	data, err := encodeRecords([]record{full})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reply := replyField(strings.Repeat("a line\n", 300))
	wantTypes(t, []int{send(t, HookNameStop, "p1", reply), send(t, HookNameStop, "p1", reply)}, []int{eventTurnEnd, 0})
}

func TestCloud_ShortenCutsAfterALine(t *testing.T) {
	t.Parallel()
	secret := strings.Repeat("s", 100)
	text := strings.Repeat("x", maxCloudText-50) + "\n" + secret + "\nend"
	got := (&cloudTranscript{}).shorten(text)
	if strings.Contains(got, "ss") || !strings.Contains(got, "104 more bytes were not saved") {
		t.Errorf("ends with %q", got[len(got)-120:])
	}
}

func TestCloud_ShortenLeavesOutHalfAKey(t *testing.T) {
	t.Parallel()
	key := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("KEY\n", 20) + "-----END PRIVATE KEY-----\n"
	line := strings.Repeat("x", 99) + "\n"
	text := key + strings.Repeat(line, maxCloudText/100-2) + key + strings.Repeat(line, 9)
	got := (&cloudTranscript{}).shorten(text)
	if !strings.HasPrefix(got, key) || strings.Count(got, "KEY\n") != 20 {
		t.Errorf("ends with %q", got[len(got)-200:])
	}
}

// Entire restores a checkpoint's transcript, which no hook has written.
func TestCloud_RestoredTranscriptIsLeftAlone(t *testing.T) {
	ref := cloudRepo(t)
	send(t, HookNameUserPromptSubmit, "p1", promptField("from before"))
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionRef: ref, NativeData: []byte("restored\n")}); err != nil {
		t.Fatal(err)
	}
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, ref); got != "restored\n" {
		t.Errorf("transcript = %q", got)
	}
}

// Only the plugin runs the tool hooks, also in local sessions, which do not need them.
func TestToolHooks_NothingInALocalSession(t *testing.T) {
	cloudRepo(t)
	for _, hookName := range []string{HookNamePreToolUse, HookNamePostToolUse} {
		event, err := New().ParseHook(hookName, []byte(`{"session_id":"snowy-efraasia","prompt_id":"p1","tool_name":"exec"}`))
		if event != nil || err != nil {
			t.Errorf("%s: %+v, %v", hookName, event, err)
		}
	}
	if _, err := os.Stat(protocol.DefaultSessionDir(protocol.RepoRoot())); !os.IsNotExist(err) {
		t.Errorf("files were written: %v", err)
	}
}
