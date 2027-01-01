package devin

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Sessions without a local store, as in Devin's cloud. The payload fields are
// those in Devin's documentation. None of this was recorded from a cloud session.

func (c *capture) send(verb, payload string) {
	c.t.Helper()
	if _, err := New().ParseHook(verb, []byte(payload)); err != nil {
		c.t.Fatalf("%s: %v", verb, err)
	}
}

func (c *capture) prompt(id, promptID, text string) string {
	c.t.Helper()
	event, err := New().ParseHook(HookNameUserPromptSubmit, fmt.Appendf(nil, `{"session_id":%q,"prompt_id":%q,"prompt":%q}`, id, promptID, text))
	if err != nil || event == nil {
		c.t.Fatalf("prompt: %+v, %v", event, err)
	}
	return event.SessionRef
}

func toolPayload(id, promptID, tool, input, response string) string {
	return fmt.Sprintf(`{"session_id":%q,"prompt_id":%q,"tool_name":%q,"tool_input":%s,"tool_response":%s}`, id, promptID, tool, input, response)
}

func stopPayload(id, promptID, reply string) string {
	return fmt.Sprintf(`{"session_id":%q,"prompt_id":%q,"stop_hook_active":false,"last_assistant_message":%q}`, id, promptID, reply)
}

func TestHookCapture_Turn(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "write", `{"file_path":"/r/a.txt","content":"x"}`, `{"success":true,"output":"wrote it","error":null}`))
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "edit", `{"file_path":"/r/no.txt"}`, `{"success":false,"output":"","error":"no such file"}`))
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "read", `{"file_path":"/r/read.txt"}`, `"plain text"`))

	// A commit during the turn.
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	during := readString(t, ref)
	wantText(t, visible(t, during), []string{"ask", "[Entire]", "wrote it", "no such file", "plain text"}, nil)

	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	after := readString(t, ref)
	if !strings.HasPrefix(after, during) {
		t.Errorf("earlier lines changed:\n%s\n---\n%s", during, after)
	}
	got := visible(t, after)
	wantText(t, got, []string{"done"}, nil)
	for _, s := range []string{`"ask"`, `"done"`, "[Entire]"} {
		if n := strings.Count(got, s); n != 1 {
			t.Errorf("%s is there %d times", s, n)
		}
	}
	files, _, err := New().ExtractModifiedFiles(ref, 0)
	if err != nil || len(files) != 1 || files[0] != "/r/a.txt" {
		t.Errorf("files = %v, %v", files, err)
	}
}

// Every turn says that it is partial, since a checkpoint may hold only that turn.
func TestHookCapture_EachTurnIsMarked(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	var ref string
	var offset int
	for _, p := range []string{"p1", "p2"} {
		ref = c.prompt("s1", p, "ask-"+p)
		var err error
		if offset, err = New().GetTranscriptPosition(ref); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		c.send(HookNameStop, stopPayload("s1", p, "Done."))
		c.hook(HookNameSessionStart, "s1", "") // asleep and awake again
	}
	records := decodeRecords([]byte(readString(t, ref)))
	data, err := compactRecords(recordsFrom(records, offset))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, string(data), []string{"ask-p2", "[Entire]", "Done."}, []string{"ask-p1"})
	wantText(t, visible(t, readString(t, ref)), []string{"ask-p1"}, nil)
}

func TestHookCapture_RepeatedAndRepeatingEvents(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	twice := func(verb, payload string) {
		c.send(verb, payload)
		c.send(verb, payload)
	}
	twice(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p1","prompt":"ask"}`)
	status := toolPayload("s1", "p1", "exec", `{"command":"git status"}`, `{"success":true,"output":"CLEAN"}`)
	twice(HookNamePostToolUse, status)
	age(t, ref, -time.Minute) // later, Devin really runs it again
	twice(HookNamePostToolUse, status)
	twice(HookNameStop, stopPayload("s1", "p1", "done"))
	got := visible(t, readString(t, ref))
	for s, want := range map[string]int{`"ask"`: 1, "CLEAN": 2, `"done"`: 1} {
		if n := strings.Count(got, s); n != want {
			t.Errorf("%s is there %d times, want %d:\n%s", s, n, want, got)
		}
	}
}

// Devin names each tool call, in fields its documentation leaves out.
func TestHookCapture_ToolCallsWithIDs(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	call := func(id string) string {
		return strings.Replace(toolPayload("s1", "p1", "exec", `{"command":"git status"}`, `{"success":true,"output":"CLEAN"}`), "{", `{"tool_use_id":"`+id+`",`, 1)
	}
	for _, id := range []string{"call-1", "call-2", "call-1"} { // two runs at once, one reported twice
		c.send(HookNamePostToolUse, call(id))
	}
	age(t, ref, -time.Minute)
	c.send(HookNamePostToolUse, call("call-2")) // by a slow second copy of the hook
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.send(HookNamePostToolUse, call("call-1")) // and by one slower than the turn
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if n := strings.Count(visible(t, readString(t, ref)), "CLEAN"); n != 2 {
		t.Errorf("2 tool calls are there %d times", n)
	}
}

// Nothing says that an ID is unique for every model.
func TestHookCapture_ToolCallIDUsedAgain(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	call := func(turn, output string) string {
		return strings.Replace(toolPayload("s1", turn, "exec", `{"command":"echo"}`, `{"success":true,"output":"`+output+`"}`), "{", `{"tool_use_id":"call-0",`, 1)
	}
	var ref string
	for turn, outputs := range [][]string{{"ONE", "TWO"}, {"THREE"}, {"ONE"}} {
		id := fmt.Sprintf("p%d", turn)
		ref = c.prompt("s1", id, "ask "+id)
		for _, output := range outputs {
			for range 2 { // two copies of the hook
				c.send(HookNamePostToolUse, call(id, output))
			}
		}
		c.send(HookNameStop, stopPayload("s1", id, "done "+id))
	}
	got := visible(t, readString(t, ref))
	for output, want := range map[string]int{"ONE": 2, "TWO": 1, "THREE": 1} {
		if n := strings.Count(got, output); n != want {
			t.Errorf("%s is there %d times, want %d", output, n, want)
		}
	}
}

// backdate moves everything recorded of a session into the past.
func backdate(t *testing.T, ref string, by time.Duration) {
	t.Helper()
	records, err := readRecords(ref)
	if err != nil {
		t.Fatal(err)
	}
	for i := range records {
		if at, err := time.Parse(time.RFC3339Nano, records[i].Timestamp); err == nil {
			records[i].Timestamp = at.Add(-by).Format(time.RFC3339Nano)
		}
	}
	if len(records) > 0 {
		if err := writeRecords(ref, records); err != nil {
			t.Fatal(err)
		}
	}
	if hasEvents(ref) {
		age(t, ref, -by)
	}
	for _, ext := range []string{transcriptExt, eventsExt} {
		if info, err := os.Stat(sibling(ref, ext)); err == nil {
			at := info.ModTime().Add(-by)
			if err := os.Chtimes(sibling(ref, ext), at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// age moves the events noted so far into the past.
func age(t *testing.T, ref string, by time.Duration) {
	t.Helper()
	path := sibling(ref, eventsExt)
	events, err := readEvents(ref)
	if err != nil || len(events) == 0 {
		t.Fatalf("events = %v, %v", events, err)
	}
	var buf bytes.Buffer
	for _, e := range events {
		e.Time = e.Time.Add(by)
		line, err := marshalJSON(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(append(line, '\n'))
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// With the plugin's hooks and the repository's, every event comes twice, and the
// two copies run at the same moment.
func TestHookCapture_TwoCopiesOfEveryHookAtOnce(t *testing.T) {
	dataDir(t)
	newRepo(t)
	var ref string
	both := func(verb, payload string) (events int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range 2 {
			wg.Go(func() {
				event, err := New().ParseHook(verb, []byte(payload))
				if err != nil {
					t.Error(err)
				}
				if event != nil {
					mu.Lock()
					defer mu.Unlock()
					events++
					ref = event.SessionRef
				}
			})
		}
		wg.Wait()
		return events
	}
	const turns, tools = 15, 3
	for i := range turns {
		p := fmt.Sprint("p", i)
		if n := both(HookNameUserPromptSubmit, fmt.Sprintf(`{"session_id":"s1","prompt_id":%q,"prompt":"ASK"}`, p)); n != 1 {
			t.Errorf("the prompt was reported %d times", n)
		}
		for j := range tools {
			both(HookNamePostToolUse, toolPayload("s1", p, "exec", fmt.Sprintf(`{"command":"%d"}`, j), `{"success":true,"output":"OUT"}`))
		}
		both(HookNameStop, stopPayload("s1", p, "REPLY"))
	}
	got := visible(t, readString(t, ref))
	for s, want := range map[string]int{`"ASK"`: turns, "OUT": turns * tools, `"REPLY"`: turns, "[Entire]": turns} {
		if n := strings.Count(got, s); n != want {
			t.Errorf("%s is there %d times, want %d", s, n, want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(ref), "*.lock")); len(left) != 0 {
		t.Errorf("locks left behind: %v", left)
	}
}

// The end of a turn can be reported again, by a second copy of the hook or
// because another hook sent Devin back to work.
func TestHookCapture_TurnEndsTwice(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	status := toolPayload("s1", "p1", "exec", `{"command":"git status"}`, `{"success":true,"output":"CLEAN"}`)
	c.send(HookNamePostToolUse, status)
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if hasEvents(ref) {
		t.Error("there are two raw copies of the turn")
	}
	first := readString(t, ref)
	c.send(HookNameStop, stopPayload("s1", "p1", "done")) // a late second copy
	if got := readString(t, ref); got != first {
		t.Errorf("a repeated stop changed the transcript:\n%s", got)
	}

	// Later, Devin runs the same command again.
	backdate(t, ref, time.Minute)
	c.send(HookNamePostToolUse, status)
	c.send(HookNameStop, stopPayload("s1", "p1", "really done"))
	got := visible(t, readString(t, ref))
	wantText(t, got, []string{`"done"`, "really done"}, nil)
	if n := strings.Count(got, "CLEAN"); n != 2 {
		t.Errorf("the command is there %d times, want 2", n)
	}
}

func TestHookCapture_TurnsWithoutPromptIDs(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	var ref string
	for range 2 {
		ref = c.prompt("s1", "", "continue")
		c.send(HookNameStop, stopPayload("s1", "", "Done."))
		time.Sleep(2 * time.Millisecond)
	}
	got := visible(t, readString(t, ref))
	for _, s := range []string{`"continue"`, `"Done."`} {
		if n := strings.Count(got, s); n != 2 {
			t.Errorf("%s is there %d times, want 2", s, n)
		}
	}
}

func TestLockSession_StaleLockIsTaken(t *testing.T) {
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	path := sibling(ref, lockExt)
	if err := os.WriteFile(path, nil, 0o600); err != nil { // its owner was killed
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	unlock, _ := lockSession(ref, lockWait)
	unlock()
	if took := time.Since(start); took > time.Second {
		t.Errorf("waited %s for a dead process", took)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("lock left behind: %v", err)
	}
}

func TestLockSession_StalledOwnerLeavesTheNextLockAlone(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("Windows does not allow replacing a lock held open by another hook")
	}
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	release, ok := lockSession(ref, 0)
	if !ok {
		t.Fatal("first hook did not acquire the lock")
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(sibling(ref, lockExt), old, old); err != nil {
		release()
		t.Fatal(err)
	}
	next, ok := lockSession(ref, time.Second)
	release()
	if !ok {
		t.Fatal("second hook did not reclaim the stale lock")
	}
	defer next()
	if third, acquired := lockSession(ref, 0); acquired {
		third()
		t.Fatal("first hook removed the second hook's lock")
	}
}

func TestHookCapture_RetryStopWhileEntireIsActive(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	stop := stopPayload("s1", "p1", "done")
	c.send(HookNameStop, stop)
	if err := os.MkdirAll(entireStateDir(ref), 0o750); err != nil {
		t.Fatal(err)
	}
	retry := func(phase string, wantEnd bool) {
		t.Helper()
		if err := os.WriteFile(entireStatePath(ref), fmt.Appendf(nil, `{"phase":%q}`, phase), 0o600); err != nil {
			t.Fatal(err)
		}
		event, err := New().ParseHook(HookNameStop, []byte(stop))
		if err != nil || (event != nil) != wantEnd || event != nil && event.Type != eventTurnEnd {
			t.Fatalf("phase %s: event = %+v, %v, want turn end = %t", phase, event, err, wantEnd)
		}
	}
	retry("active", false) // The first caller is still delivering the event.
	caller := exec.Command("git", "--version")
	if err := caller.Run(); err != nil {
		t.Fatal(err)
	}
	previous := readTurn(ref)
	previous.StopPID = caller.Process.Pid
	if err := writeTurn(ref, *previous); err != nil {
		t.Fatal(err)
	}
	retry("active", true)
	retry("idle", false)
	c.prompt("s1", "p2", "next")
	retry("active", false)
	if n := strings.Count(visible(t, readString(t, ref)), "done"); n != 1 {
		t.Errorf("the reply is there %d times", n)
	}
}

func TestHookCapture_InterruptedTurn(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"x"}`, `{"success":true,"output":"PARTIAL"}`))
	c.prompt("s1", "p2", "second")
	offset, err := New().GetTranscriptPosition(ref)
	if err != nil {
		t.Fatal(err)
	}
	c.send(HookNameStop, stopPayload("s1", "p2", "done"))
	records := decodeRecords([]byte(readString(t, ref)))
	before, _ := compactRecords(records[:offset])
	after, _ := compactRecords(records[offset:])
	wantText(t, string(before), []string{"first", "PARTIAL"}, []string{"second"})
	wantText(t, string(after), []string{"second", "done"}, []string{"first", "PARTIAL"})
}

// On a machine with a store, the first prompt can come before Devin has stored
// the session. The store has more, so it wins, and nothing is kept twice.
func TestHookCapture_StoreWins(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.prompt("s1", "p1", "ask")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "between"), assistantMsg("a2", "done"))
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"x"}`, `{"success":true,"output":"HOOK"}`))
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	got := visible(t, readString(t, ref))
	wantText(t, got, []string{"ask", "between"}, []string{"[Entire]", "HOOK"})
	if n := strings.Count(got, `"done"`); n != 1 {
		t.Errorf("the reply is there %d times", n)
	}
	if _, err := os.Stat(sibling(ref, eventsExt)); !os.IsNotExist(err) {
		t.Errorf("hook events are still on disk: %v", err)
	}
}

func TestHookCapture_LongOutputAndBrokenEvents(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	big := strings.Repeat("a line of output\\n", 400_000)
	for range 3 {
		c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"x"}`, `{"success":true,"output":"BIGHEAD\n`+big+`BIGTAIL"}`))
	}
	if info, err := os.Stat(sibling(ref, eventsExt)); err != nil || info.Size() > 4<<20 || os.PathSeparator == '/' && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("events file: %+v, %v", info, err)
	}
	f, err := os.OpenFile(sibling(ref, eventsExt), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"tool","te` + "\n"); err != nil { // the machine died while writing
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	wantText(t, visible(t, readString(t, ref)), []string{"ask", "BIGHEAD", "BIGTAIL", "left out by Entire", "done", "could not be read"}, nil)
}

func TestHookCapture_ResumeAfterRemoval(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	n := len(decodeRecords([]byte(readString(t, ref))))
	if err := removeTranscript(ref); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sibling(ref, eventsExt)); !os.IsNotExist(err) {
		t.Errorf("hook events outlive the transcript: %v", err)
	}
	c.prompt("s1", "p2", "second")
	c.send(HookNameStop, stopPayload("s1", "p2", "done"))
	got := readString(t, ref)
	wantText(t, visible(t, got), []string{"second", "earlier checkpoints"}, []string{"first", "missing here"})
	if len(decodeRecords([]byte(got))) <= n {
		t.Error("lines moved")
	}
}

// A plugin's hooks and the repository's both report the end of a turn. Another
// hook may also send Devin back to work, and then the turn ends twice.
func TestParseHook_StopReportedTwiceCountsOnce(t *testing.T) {
	stop := func(t *testing.T, reply string) bool {
		t.Helper()
		event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p1", reply)))
		if err != nil {
			t.Fatal(err)
		}
		return event != nil
	}
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprintf("stored=%t", stored), func(t *testing.T) {
			c := newRepo(t)
			dir := dataDir(t)
			work := func(string) {}
			if stored {
				db := newStore(t, dir, "cli")
				msgs := []string{userMsg("u1", "ask")}
				work = func(text string) {
					msgs = append(msgs, assistantMsg(text, text))
					putChain(t, db, "s1", msgs...)
				}
			}
			c.prompt("s1", "p1", "ask")
			work("one")
			if !stop(t, "one") {
				t.Error("the end of the turn was not reported")
			}
			if stop(t, "one") {
				t.Error("the second copy was reported")
			}
			work("two")
			if !stop(t, "two") {
				t.Error("more work in the same turn was not reported")
			}
			c.prompt("s1", "p2", "ask")
			if event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p2", "two"))); err != nil || event == nil {
				t.Errorf("the next turn was not reported: %v", err)
			}
		})
	}
}

// Another session starting in the repository cleans up after ended ones. It must
// not take a running turn for one: hooks cannot report it again.
func TestHookCapture_SecondSessionDuringATurn(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprintf("commit during the turn=%v", commit), func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.prompt("s1", "p1", "ask")
			c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"one"}`, `{"output":"STEP1"}`))
			if commit {
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
				c.saveStoredCopy("s1", readString(t, ref))
				c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"two"}`, `{"output":"STEP2"}`))
			}
			c.hook(HookNameSessionStart, "s2", "")
			c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"three"}`, `{"output":"STEP3"}`))
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			want := []string{"ask", "STEP1", "STEP3", "done"}
			if commit {
				want = append(want, "STEP2")
			}
			wantText(t, visible(t, readString(t, ref)), want, []string{"earlier checkpoints", "missing here"})
		})
	}
}

// A turn that never ended is given up after a day, and the session says so.
func TestHookCapture_AbandonedTurnIsRemovedAfterADay(t *testing.T) {
	for _, withTranscript := range []bool{true, false} {
		t.Run(fmt.Sprintf("transcript=%v", withTranscript), func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "LOST")
			c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"one"}`, `{"output":"STEP1"}`))
			if withTranscript {
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
			}
			backdate(t, ref, 23*time.Hour)
			c.hook(HookNameSessionStart, "s2", "")
			if left := c.copies("STEP1"); len(left) == 0 {
				t.Fatal("removed within a day")
			}
			backdate(t, ref, 2*time.Hour)
			c.prompt("s2", "q1", "other")
			if left := c.copies("STEP1"); len(left) != 0 {
				t.Errorf("raw content is left in %v", left)
			}
			c.prompt("s1", "p2", "second")
			c.send(HookNameStop, stopPayload("s1", "p2", "done"))
			wantText(t, visible(t, readString(t, ref)), []string{"missing here", "second"}, []string{"LOST"})
		})
	}
}

// An interrupted turn fires no Stop.
func TestHookCapture_SessionEndDuringATurn(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"one"}`, `{"output":"STEP1"}`))
	c.hook(HookNameSessionEnd, "s1", "")
	wantText(t, visible(t, readString(t, ref)), []string{"ask", "STEP1"}, nil)
}

func TestHookCapture_ImagesAreLeftOut(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	image := strings.Repeat("iVBORw0KGgo5", 2000)
	ref := c.prompt("s1", "p1", "ask")
	for i, response := range []string{
		`{"success":true,"output":[{"type":"image","data":"` + image + `"},{"type":"text","text":"CAPTION"}]}`,
		`{"success":true,"output":"before data:image/png;base64,` + image + ` AFTER"}`,
		`"` + image + `"`,
		`{"success":true,"output":"sha ` + strings.Repeat("ab12", 16) + `"}`,
	} {
		c.send(HookNamePostToolUse, toolPayload("s1", "p1", fmt.Sprintf("tool%d", i), `{}`, response))
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	got := visible(t, readString(t, ref))
	wantText(t, got, []string{"CAPTION", "before data:image/png;base64,[", "AFTER", strings.Repeat("ab12", 16)}, []string{"iVBORw0KGgo5"})
	if n := strings.Count(got, "image or file data left out by Entire"); n != 3 {
		t.Errorf("%d notes, want 3", n)
	}
}

func TestReadEvents_RefusesALink(t *testing.T) {
	dataDir(t)
	ref := newRepo(t).prompt("s1", "p1", "ask")
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeIfPresent(sibling(ref, eventsExt)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, sibling(ref, eventsExt)); err != nil {
		t.Skip(err)
	}
	if events, err := readEvents(ref); err == nil {
		t.Errorf("read %v through a link", events)
	}
}

// checkpoint does what Entire does at a commit: its checkpoint has the transcript
// as it is, and it drops its copy.
func (c *capture) checkpoint(ref string) {
	c.t.Helper()
	path := filepath.Join(c.repo, ".git", "entire-sessions", sessionIDFromRef(ref)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		c.t.Fatal(err)
	}
	transcript := readString(c.t, ref)
	state := fmt.Appendf(nil, `{"checkpoint_transcript_size":%d,"checkpoint_transcript_start":%d}`, len(transcript), strings.Count(transcript, "\n"))
	if err := os.WriteFile(path, state, 0o600); err != nil {
		c.t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(c.repo, ".entire", "metadata", sessionIDFromRef(ref))); err != nil {
		c.t.Fatal(err)
	}
}

// Entire's copy of a finished turn is replaced at the end of the next one, so only
// a checkpoint makes it safe to remove the turn here.
func TestHookCapture_FinishedTurnStaysUntilItIsInACheckpoint(t *testing.T) {
	for name, clean := range map[string]func(*capture){
		"another session starts": func(c *capture) { c.hook(HookNameSessionStart, "s2", "") },
		"the session ends":       func(c *capture) { c.hook(HookNameSessionEnd, "s1", "") },
	} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "ONE")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			c.saveStoredCopy("s1", readString(t, ref))
			clean(c)
			c.prompt("s1", "p2", "TWO")
			c.send(HookNameStop, stopPayload("s1", "p2", "done"))
			got := readString(t, ref)
			wantText(t, visible(t, got), []string{"ONE", "TWO"}, []string{"earlier checkpoints", "missing here"})

			c.checkpoint(ref)
			clean(c)
			if left := slices.Concat(c.copies("ONE"), c.copies("TWO")); len(left) != 0 {
				t.Errorf("raw content is left in %v", left)
			}
			c.prompt("s1", "p3", "THREE")
			c.send(HookNameStop, stopPayload("s1", "p3", "done"))
			after := readString(t, ref)
			wantText(t, visible(t, after), []string{"earlier checkpoints", "THREE"}, []string{"ONE", "TWO", "missing here"})
			before, now := decodeRecords([]byte(got)), decodeRecords([]byte(after))
			for i, r := range before {
				if now[i].ID != r.ID {
					t.Fatalf("line %d moved", i)
				}
			}
		})
	}
}

// Raw text of a turn is kept for a day at most, also in a session that goes on.
func TestHookCapture_OldTurnsOfARunningSessionExpire(t *testing.T) {
	for name, committed := range map[string]bool{"committed": true, "not committed": false} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "OLD")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			if committed {
				c.checkpoint(ref)
			}
			backdate(t, ref, 13*time.Hour)
			c.prompt("s1", "p2", "YOUNGER")
			c.send(HookNameStop, stopPayload("s1", "p2", "done"))
			if len(c.copies("OLD")) == 0 {
				t.Fatal("removed within a day")
			}
			backdate(t, ref, 12*time.Hour)
			before := decodeRecords([]byte(readString(t, ref)))
			c.prompt("s1", "p3", "NEW")
			if left := c.copies("OLD"); len(left) != 0 {
				t.Errorf("raw content is left in %v", left)
			}
			c.send(HookNameStop, stopPayload("s1", "p3", "done"))
			got := readString(t, ref)
			said, not := "missing here", "earlier checkpoints"
			if committed {
				said, not = not, said
			}
			wantText(t, visible(t, got), []string{"YOUNGER", "NEW", said}, []string{"OLD", not})
			for i, r := range decodeRecords([]byte(got))[:len(before)] {
				if before[i].ID != r.ID {
					t.Fatalf("line %d moved", i)
				}
			}
		})
	}
}

// Entire adds the end of a turn to the checkpoints made during it by writing the
// whole transcript to them again, so nothing may be cleared just before.
func TestHookCapture_NothingExpiresBeforeCheckpointsAreFinished(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "OLD")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	backdate(t, ref, 23*time.Hour)
	c.prompt("s1", "p2", "NEW")
	path := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"turn_checkpoint_ids":["a"],"checkpoint_transcript_start":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backdate(t, ref, 2*time.Hour)
	c.send(HookNameStop, stopPayload("s1", "p2", "done"))
	c.hook(HookNameSessionStart, "s2", "")
	wantText(t, visible(t, readString(t, ref)), []string{"OLD", "NEW"}, []string{"missing here"})
	backdate(t, ref, 6*24*time.Hour) // the turn goes on after a long pause
	c.prompt("s2", "q1", "other")
	wantText(t, visible(t, readString(t, ref)), []string{"OLD", "NEW"}, []string{"missing here"})
	backdate(t, ref, 24*time.Hour)
	c.prompt("s2", "q2", "other")
	if left := c.copies("OLD"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// A session whose hooks are running is not cleaned up by another one.
func TestSweepSession_LeavesALockedSession(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	unlock, ok := lockSession(ref, 0)
	if !ok {
		t.Fatal("not locked")
	}
	c.hook(HookNameSessionStart, "s2", "")
	if len(c.copies("ONE")) == 0 {
		t.Error("removed under a lock")
	}
	unlock()
	c.hook(HookNameSessionStart, "s2", "")
	if left := c.copies("ONE"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// Every hook, and Entire's own reading of the transcript, waits for a hook that is
// still changing the session.
func TestHooksWaitForTheLock(t *testing.T) {
	for name, run := range map[string]func(c *capture, ref string) error{
		"hook": func(c *capture, _ string) error {
			_, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p1", "exec", `{}`, `"OUT"`)))
			return err
		},
		"prepare": func(_ *capture, ref string) error { return New().PrepareTranscript(ref) },
		"restore": func(_ *capture, ref string) error {
			return New().WriteSession(protocol.AgentSessionJSON{SessionID: "s1", SessionRef: ref, NativeData: []byte("{}\n")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "ONE")
			unlock, ok := lockSession(ref, 0)
			if !ok {
				t.Fatal("not locked")
			}
			done := make(chan error, 1)
			go func() { done <- run(c, ref) }()
			select {
			case err := <-done:
				t.Fatalf("did not wait: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			unlock()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

// With a store there is nothing to note: it would only be another raw copy.
func TestHookCapture_NothingIsNotedWithAStore(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	putChain(t, db, "s1", userMsg("u1", "ask"))
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"OUT"`))
	if hasEvents(ref) {
		t.Error("hook events were noted")
	}
}

// A store that cannot be read may have the session, so hooks do not replace it.
func TestHookCapture_UnreadableStoreIsNotReplaced(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	if _, err := db.Exec("ALTER TABLE sessions RENAME TO other"); err != nil {
		t.Fatal(err)
	}
	ref := c.prompt("s1", "p1", "ask")
	if _, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p1", "exec", `{}`, `"OUT"`))); err == nil {
		t.Error("the unreadable store was not reported")
	}
	if hasEvents(ref) {
		t.Error("hook events were noted")
	}
}

// Once a transcript is made from hooks it stays so. A store that turns up later
// names its messages differently, and everything would be there twice.
func TestHookCapture_LateStoreIsNotMixedIn(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	db := newStore(t, dir, "cli")
	putChain(t, db, "s1", userMsg("u1", "ONE"), assistantMsg("a1", "done"), userMsg("u2", "TWO"), assistantMsg("a2", "STORED"))
	ref := c.prompt("s1", "p2", "TWO")
	c.send(HookNameStop, stopPayload("s1", "p2", "STORED"))
	got := visible(t, readString(t, ref))
	for _, s := range []string{`"ONE"`, `"TWO"`, `"STORED"`} {
		if n := strings.Count(got, s); n != 1 {
			t.Errorf("%s is there %d times", s, n)
		}
	}
}

func TestNoteEvent_RefusesALink(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.hook(HookNameSessionStart, "s1", "")
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, sibling(ref, eventsExt)); err != nil {
		t.Skip(err)
	}
	c.prompt("s1", "p1", "ask")
	_, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p1", "exec", `{}`, `"OUT"`)))
	if data := readString(t, other); err == nil || data != "" {
		t.Errorf("wrote %q through a link: %v", data, err)
	}
}

// A crash can cut a line short. The event after it must not be lost with it.
func TestHookCapture_EventAfterACutLine(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	f, err := os.OpenFile(sibling(ref, eventsExt), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"tool","te`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"NEXT"`))
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	wantText(t, visible(t, readString(t, ref)), []string{"NEXT", "could not be read"}, nil)
}

// Restoring a checkpoint must not cost what was reported since.
func TestWriteSession_KeepsWhatHooksReported(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	saved := readString(t, ref)
	c.prompt("s1", "p2", "TWO")
	c.send(HookNameStop, stopPayload("s1", "p2", "done"))
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionID: "s1", SessionRef: ref, NativeData: []byte(saved)}); err != nil {
		t.Fatal(err)
	}
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	got := visible(t, readString(t, ref))
	for _, s := range []string{`"ONE"`, `"TWO"`} {
		if n := strings.Count(got, s); n != 1 {
			t.Errorf("%s is there %d times", s, n)
		}
	}
}

func TestNoteEvent_ShortensInput(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "write", `{"file_path":"/r/a.txt","content":"`+strings.Repeat("a line\\n", 200_000)+`"}`, `"ok"`))
	if info, err := os.Stat(sibling(ref, eventsExt)); err != nil || info.Size() > 2*maxEventText {
		t.Errorf("events file: %+v, %v", info, err)
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if files, _, err := New().ExtractModifiedFiles(ref, 0); err != nil || !slices.Equal(files, []string{"/r/a.txt"}) {
		t.Errorf("files = %v, %v", files, err)
	}
}

// Events can turn up after their transcript was removed. Giving them up must not
// cost the session its line numbers.
func TestHookCapture_LateEventExpiresNextToAnIndex(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	c.hook(HookNameSessionStart, "s2", "")
	before, _, err := knownRecords(ref)
	if err != nil || len(before) == 0 || hasContent(before) {
		t.Fatalf("index = %v, %v", before, err)
	}
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"LATE"`))
	backdate(t, ref, 25*time.Hour)
	c.hook(HookNameSessionStart, "s3", "")
	if left := c.copies("LATE"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
	after, _, err := knownRecords(ref)
	if err != nil || len(after) <= len(before) {
		t.Fatalf("index = %v, %v", after, err)
	}
	for i, r := range before {
		if after[i].ID != r.ID {
			t.Fatalf("line %d moved", i)
		}
	}
}

// While a turn is open, a second copy of a hook may still report what a commit
// has already taken in.
func TestHookCapture_OpenTurnIsNotRemoved(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	step := toolPayload("s1", "p1", "exec", `{}`, `"STEP"`)
	c.send(HookNamePostToolUse, step)
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	c.checkpoint(ref)
	c.hook(HookNameSessionStart, "s2", "")
	c.send(HookNamePostToolUse, step)
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	got := visible(t, readString(t, ref))
	if n := strings.Count(got, "STEP"); n != 1 {
		t.Errorf("the tool call is there %d times:\n%s", n, got)
	}
	wantText(t, got, []string{"ask"}, []string{"earlier checkpoints"})
}

// Without prompt IDs a second copy of the prompt's hook looks like another turn.
func TestHookCapture_PromptWithoutIDReportedTwice(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.prompt("s1", "", "first")
	c.send(HookNameStop, stopPayload("s1", "", "one"))
	c.prompt("s1", "", "again")
	ref := c.prompt("s1", "", "again")
	c.send(HookNameStop, stopPayload("s1", "", "two"))
	got := visible(t, readString(t, ref))
	if n := strings.Count(got, `"again"`); n != 1 {
		t.Errorf("the prompt is there %d times:\n%s", n, got)
	}
}

// The next prompt starts another turn, so nothing is added to the last one's
// checkpoints any more.
func TestHookCapture_UnfinishedCheckpointsDoNotOutliveTheTurn(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "OLD")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	path := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
	if err := os.WriteFile(path, []byte(`{"turn_checkpoint_ids":["a"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backdate(t, ref, 25*time.Hour)
	c.prompt("s1", "p2", "NEW")
	if left := c.copies("OLD"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

func TestEndSession_RemovesNothingWithoutTheLock(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	endSession(ref, false)
	if len(c.copies("ONE")) == 0 {
		t.Error("removed while another hook may be writing")
	}
	endSession(ref, true)
	if left := c.copies("ONE"); len(left) != 0 {
		t.Errorf("raw content is left in %v", left)
	}
}

// A lone prompt does not settle that there is no store: Devin may only be late.
func TestHookCapture_LonePromptWaitsForTheStore(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	c.prompt("s1", "p1", "ask")
	c.hook(HookNameSessionStart, "s1", "") // the session is resumed before Devin answers
	putChain(t, newStore(t, dir, "cli"), "s1", userMsg("u1", "ask"), assistantMsg("a1", "between"), assistantMsg("a2", "done"))
	ref := c.prompt("s1", "p2", "more")
	c.send(HookNameStop, stopPayload("s1", "p2", "done"))
	wantText(t, readString(t, ref), nil, []string{hookRecordPrefix})
}

func TestHookCapture_DuplicatePromptWaitsForTheStore(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	// A second submit timed out while the first still held the start lock.
	release, ok := lockStart(ref, "p1")
	if !ok {
		t.Fatal("lock start")
	}
	raw := hookPayload{SessionID: "s1", PromptID: "p1", Prompt: "ask"}
	event, err := handleTurnHook(&protocol.EventJSON{SessionRef: ref}, HookNameUserPromptSubmit, raw, []byte("duplicate"), readTurn(ref), false)
	release()
	if err != nil || event != nil {
		t.Fatalf("duplicate submit: %+v, %v", event, err)
	}
	c.hook(HookNameSessionStart, "s1", "")
	putChain(t, newStore(t, dir, "cli"), "s1", userMsg("u1", "ask"), assistantMsg("a1", "store-only reply"))
	c.prompt("s1", "p2", "more")
	wantText(t, readString(t, ref), []string{"store-only reply"}, []string{hookRecordPrefix})
}

// Old events of a session that Devin's store has after all are only dropped.
func TestHookCapture_OldEventsOfAStoredSession(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	backdate(t, ref, 25*time.Hour)
	putChain(t, newStore(t, dir, "cli"), "s1", userMsg("u1", "ask"), assistantMsg("a1", "done"))
	c.hook(HookNameSessionStart, "s2", "")
	if hasEvents(ref) {
		t.Error("the events are still there")
	}
	records, _, err := knownRecords(ref)
	if err != nil || slices.ContainsFunc(records, isHookRecord) || slices.ContainsFunc(records, func(r record) bool { return r.Role == roleNotice }) {
		t.Errorf("records = %+v, %v", records, err)
	}
}

// Whichever hook comes first after a day removes the old turn, in its own session
// and in others.
func TestHookCapture_EveryHookChecksForOldTurns(t *testing.T) {
	stop := func(c *capture, id string) { c.send(HookNameStop, stopPayload(id, "now", "done")) }
	for name, hook := range map[string]func(c *capture, id string){
		"start":  func(c *capture, id string) { c.hook(HookNameSessionStart, id, "") },
		"prompt": func(c *capture, id string) { c.prompt(id, "p9", "x") },
		"stop":   stop,
		"end":    func(c *capture, id string) { c.hook(HookNameSessionEnd, id, "") },
	} {
		for _, id := range []string{"s1", "s2"} {
			if name == "end" && id == "s2" {
				continue // ends only itself
			}
			t.Run(name+" of "+id, func(t *testing.T) {
				dataDir(t)
				c := newRepo(t)
				ref := c.prompt("s1", "p1", "OLD")
				c.send(HookNameStop, stopPayload("s1", "p1", "done"))
				backdate(t, ref, 23*time.Hour)
				c.prompt(id, "now", "NEW") // running when the old turn's day is over
				if len(c.copies("OLD")) == 0 {
					t.Fatal("removed within a day")
				}
				backdate(t, ref, 2*time.Hour)
				hook(c, id)
				if left := c.copies("OLD"); len(left) != 0 {
					t.Errorf("raw content is left in %v", left)
				}
			})
		}
	}
}

// Sessions run side by side. Another one's prompt does not mean that this one is
// over, and its next checkpoint should have all of it.
func TestHookCapture_OtherSessionsPromptRemovesNothingRecent(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.checkpoint(ref)
	c.prompt("s2", "q1", "other")
	c.send(HookNameStop, stopPayload("s2", "q1", "done"))
	wantText(t, visible(t, readString(t, ref)), []string{"ONE"}, nil)
}

func TestReadEvents_RepeatedReplyCountsOnce(t *testing.T) {
	dataDir(t)
	ref := newRepo(t).prompt("s1", "p1", "ask")
	reply := hookPayload{SessionID: "s1", PromptID: "p1", LastAssistantMessage: "done"}
	for range 2 {
		if err := noteEvent(ref, eventReply, reply, []byte("same")); err != nil {
			t.Fatal(err)
		}
		age(t, ref, -time.Minute)
	}
	events, err := readEvents(ref)
	if err != nil || len(events) != 2 { // the prompt and the reply
		t.Errorf("events = %+v, %v", events, err)
	}
}

// A hook that stopped waiting for the lock can add an event while another one
// writes the transcript.
func TestDropEvents_KeepsWhatTheTranscriptLacks(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"ONE"`))
	events, err := readEvents(ref)
	if err != nil {
		t.Fatal(err)
	}
	records := newRecords(nil, events)
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"LATE"`))
	if err := dropEvents(ref, records); err != nil || !hasEvents(ref) {
		t.Fatalf("the late event was dropped: %v", err)
	}
	if events, err = readEvents(ref); err != nil {
		t.Fatal(err)
	}
	if err := dropEvents(ref, newRecords(nil, events)); err != nil || hasEvents(ref) {
		t.Errorf("events that are in the transcript were kept: %v", err)
	}
}

// If nothing but the notices of an earlier removal is missing, a checkpoint is
// restored as it was.
func TestWriteSession_RestoresACheckpointAsItWas(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	saved := readString(t, ref)
	c.checkpoint(ref)
	c.hook(HookNameSessionStart, "s2", "")
	if err := New().WriteSession(protocol.AgentSessionJSON{SessionID: "s1", SessionRef: ref, NativeData: []byte(saved)}); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, ref); got != saved {
		t.Errorf("restored:\n%s\nwant:\n%s", got, saved)
	}
}

// A clock that was wrong must not keep raw text for years.
func TestHookCapture_EventsFromTheFutureExpire(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		dataDir(t)
		c := newRepo(t)
		ref := c.prompt("s1", "p1", "LATER")
		if stopped {
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
		}
		backdate(t, ref, -1000*time.Hour)
		c.hook(HookNameSessionStart, "s2", "")
		if left := c.copies("LATER"); len(left) != 0 {
			t.Errorf("stopped=%t: raw content is left in %v", stopped, left)
		}
	}
}

// A prompt noted just now is kept, to recognize a second copy of its hook. One
// from the future was noted before the clock was set back.
func TestDropEvents_KeepsAPromptFromJustNow(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	for by, want := range map[time.Duration]bool{0: true, time.Minute: false, -time.Minute: false} {
		id := fmt.Sprintf("s%d", by)
		ref := c.prompt(id, "", "ask")
		age(t, ref, by)
		events, err := readEvents(ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := dropEvents(ref, recordsFromEvents(events, nil)); err != nil {
			t.Fatal(err)
		}
		if hasEvents(ref) != want {
			t.Errorf("events of a prompt %v ago are kept: %t", by, !want)
		}
	}
}

func TestHookCapture_FirstCloudExecStartsBeforeCommit(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	const id = "devin-0123456789abcdef0123456789abcdef"
	ref := c.hook(HookNameSessionStart, id, "")
	pre := func(session, prompt, tool string) *protocol.EventJSON {
		t.Helper()
		input := fmt.Appendf(nil, `{"session_id":%q,"prompt_id":%q,"tool_name":%q,"tool_input":{"command":"proposed-command"}}`, session, prompt, tool)
		event, err := New().ParseHook(HookNamePreToolUse, input)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	if pre("local-session", "p1", "exec") != nil || pre(id, "", "exec") != nil || pre(id, "p1", "read") != nil {
		t.Fatal("unexpected turn start outside a cloud exec with a prompt ID")
	}
	release, ok := lockStart(ref, "p1")
	if !ok {
		t.Fatal("could not simulate a concurrent turn start")
	}
	early := pre(id, "p1", "exec")
	release()
	if early != nil || hasEvents(ref) {
		t.Fatal("a contending pre-hook started a turn or recorded a proposed command")
	}
	event := pre(id, "p1", "exec")
	wantStartAvailable(t, ref, "p1")
	if event == nil || event.Type != eventTurnStart || event.Prompt != "" {
		t.Fatalf("expected a turn before execution, got %+v", event)
	}
	if pre(id, "p1", "exec") != nil {
		t.Fatal("duplicate pre-hook started a second turn")
	}
	if copies := c.copies("proposed-command"); len(copies) != 0 {
		t.Fatalf("recorded a command before execution in %v", copies)
	}
	c.send(HookNameUserPromptSubmit, fmt.Sprintf(`{"session_id":%q,"prompt_id":"p1","prompt":"late request"}`, id))
	c.send(HookNamePostToolUse, toolPayload(id, "p1", "exec", `{"command":"actual-command"}`, `{"success":true,"output":"actual-result"}`))
	c.send(HookNameStop, stopPayload(id, "p1", "complete"))
	if err := New().PrepareTranscript(event.SessionRef); err != nil {
		t.Fatal(err)
	}
	got := readString(t, event.SessionRef)
	for _, want := range []string{"late request", "actual-command", "actual-result"} {
		if strings.Count(got, want) != 1 {
			t.Errorf("expected %q once in transcript:\n%s", want, got)
		}
	}
	if pre(id, "p1", "exec") != nil {
		t.Fatal("delayed pre-hook reopened a completed turn")
	}
}

// Seen in a cloud session: the hook for a prompt did not arrive, the ones after it did.
func TestHookCapture_PromptNeverReported(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done one"))

	tool := func(promptID, text string) *protocol.EventJSON {
		t.Helper()
		event, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", promptID, "exec", `{"command":"`+text+`"}`, `{"success":true,"output":"`+text+`"}`)))
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	if event := tool("p1", "late"); event != nil {
		t.Errorf("a late tool call of a finished turn gave %+v", event)
	}
	event := tool("p2", "one")
	if event == nil || event.Type != eventTurnStart || event.SessionID != "s1" || event.SessionRef != ref || event.Prompt != "" {
		t.Fatalf("event = %+v, want a turn start", event)
	}
	if event := tool("p2", "two"); event != nil {
		t.Errorf("the turn was started again: %+v", event)
	}
	stop, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p2", "done two")))
	if err != nil || stop == nil || stop.Type != eventTurnEnd {
		t.Fatalf("stop = %+v, %v", stop, err)
	}
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	got := visible(t, readString(t, ref))
	wantText(t, got, []string{"first", "done one", "late", "one", "two", "done two"}, nil)
	if n := strings.Count(got, "prompt was not reported when it started"); n != 1 {
		t.Errorf("the missing prompt is noted %d times:\n%s", n, got)
	}
}

// The hook for a prompt can also come after the tool call that started its turn.
func TestHookCapture_PromptReportedLate(t *testing.T) {
	for name, midTurn := range map[string]bool{"before the transcript is written": false, "after": true} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done one"))
			c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{"command":"x"}`, `{"success":true,"output":"ran"}`))
			offset, err := New().GetTranscriptPosition(ref)
			if err != nil {
				t.Fatal(err)
			}
			if midTurn {
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // both copies of the hook
				event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"session_id":"s1","prompt_id":"p2","prompt":"LATE"}`))
				if err != nil || event != nil {
					t.Fatalf("event = %+v, %v; the turn has started already", event, err)
				}
			}
			c.send(HookNameStop, stopPayload("s1", "p2", "done two"))
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			if prompts, err := New().ExtractPrompts(ref, offset); err != nil || !slices.Equal(prompts, []string{"LATE"}) {
				t.Errorf("current turn: %v, %v", prompts, err)
			}
			got := visible(t, readString(t, ref))
			if n := strings.Count(got, "LATE"); n != 1 {
				t.Errorf("the prompt is there %d times:\n%s", n, got)
			}
			if n := strings.Count(got, "prompt was not reported when it started"); n != 1 {
				t.Errorf("the start of the turn is marked %d times:\n%s", n, got)
			}
		})
	}
}

// A turn whose prompt was not reported when it started must not keep
// the one before it from expiring, whether or not the prompt came later.
func TestHookCapture_TurnBeforeAnUnpromptedOneExpires(t *testing.T) {
	tool := func(c *capture) {
		c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{"command":"x"}`, `{"success":true,"output":"ran"}`))
	}
	for name, start := range map[string]func(c *capture){
		"no tools":       func(*capture) {},
		"never reported": tool,
		"reported late": func(c *capture) {
			tool(c)
			c.send(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p2","prompt":"LATE"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "OLD")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			backdate(t, ref, 13*time.Hour)
			start(c)
			c.send(HookNameStop, stopPayload("s1", "p2", "YOUNGER"))
			backdate(t, ref, 12*time.Hour)
			c.prompt("s1", "p3", "NEW")
			if left := c.copies("OLD"); len(left) != 0 {
				t.Errorf("raw content is left in %v", left)
			}
			wantText(t, visible(t, readString(t, ref)), []string{"YOUNGER"}, []string{"OLD"})
		})
	}
}

// A session recorded from hooks stays so when Devin's store has it later. A
// prompt that is not reported then must not cost its turn either.
func TestHookCapture_PromptNeverReportedWithALateStore(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	c.prompt("s1", "p1", "ONE")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	db := newStore(t, dir, "cli")
	putChain(t, db, "s1", userMsg("u1", "ONE"), assistantMsg("a1", "done"))
	putChain(t, db, "s2", userMsg("u1", "other"))
	for id, want := range map[string]bool{"s1": true, "s2": false} {
		event, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload(id, "p2", "exec", `{"command":"x"}`, `{"success":true,"output":"ran"}`)))
		if err != nil {
			t.Fatal(err)
		}
		if started := event != nil && event.Type == eventTurnStart; started != want {
			t.Errorf("%s: turn started: %t, want %t", id, started, want)
		}
		if want && event != nil && event.Model != "m" { // the one assistantMsg names
			t.Errorf("model = %q", event.Model)
		}
	}
}

// A store that has the session only after such a turn started must not cost the
// turn its tool calls: nothing tells which of the messages are the turn's.
func TestHookCapture_StoreAppearsDuringAnUnpromptedTurn(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"x"}`, `{"success":true,"output":"RAN"}`))
	db := newStore(t, dir, "cli")
	putChain(t, db, "s1", userMsg("u1", "ask"), assistantMsg("a1", "STORED"))
	ref, err := sessionRefForID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := New().PrepareTranscript(ref); err != nil { // a commit during the turn
		t.Fatal(err)
	}
	wantText(t, visible(t, readString(t, ref)), []string{"RAN"}, []string{"STORED"})
}

// Such a turn can end without a tool call. A late prompt adds the missing
// text without reopening the ended turn.
func TestHookCapture_LatePromptAfterATurnWithoutTools(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done one"))
	for i, hook := range []struct {
		name, payload string
		want          int // the event's type, or 0 for none
	}{
		{HookNameStop, stopPayload("s1", "p2", "done two"), eventTurnEnd},
		{HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p2","prompt":"LATE"}`, 0},
		{HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{"command":"x"}`, `{"success":true,"output":"ran"}`), 0},
		{HookNameStop, stopPayload("s1", "p2", "done three"), eventTurnEnd},
	} {
		event, err := New().ParseHook(hook.name, []byte(hook.payload))
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		if event != nil {
			got = event.Type
		}
		if got != hook.want {
			t.Errorf("hook %d (%s): event type %d, want %d", i, hook.name, got, hook.want)
		}
	}
	got := visible(t, readString(t, ref))
	wantText(t, got, []string{"done two", "LATE", "ran", "done three"}, []string{"prompt was not reported"})
}

// Entire takes what is in the transcript when a turn starts for older. The tool
// call that starts a turn is part of it, and so is the file it changed.
func TestHookCapture_FirstCallOfAnUnpromptedTurnComesAfterItsStart(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	event, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p1", "write", `{"file_path":"new.txt","content":"x"}`, `{"success":true,"output":"ok"}`)))
	if err != nil || event == nil || event.Type != eventTurnStart {
		t.Fatalf("event = %+v, %v", event, err)
	}
	start, err := New().GetTranscriptPosition(event.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	files, _, err := New().ExtractModifiedFiles(event.SessionRef, start)
	if err != nil || len(files) != 1 || files[0] != "new.txt" {
		t.Errorf("files changed in the turn = %v, %v", files, err)
	}
}

// Entire's hooks can be installed twice, and the second copy of one can be late.
// It must not close the turn that started since: Entire links commits only
// during a turn.
func TestHookCapture_LateCopyOfAStopLeavesTheNextTurnOpen(t *testing.T) {
	for name, start := range map[string]func(c *capture){
		"prompted": func(c *capture) { c.prompt("s1", "p2", "next") },
		"unprompted": func(c *capture) {
			c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{"command":"x"}`, `"OUT"`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done one"))
			start(c)
			event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p1", "done one")))
			if err != nil || event != nil {
				t.Errorf("late copy: event = %+v, %v", event, err)
			}
			if turn := readTurn(ref); turn == nil || !turn.Open || turn.PromptID != "p2" {
				t.Errorf("turn = %+v", turn)
			}
			event, err = New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p2", "done two")))
			if err != nil || event == nil || event.Type != eventTurnEnd {
				t.Errorf("end of the turn: event = %+v, %v", event, err)
			}
			if n := strings.Count(visible(t, readString(t, ref)), "done one"); n != 1 {
				t.Errorf("the reply is there %d times", n)
			}
		})
	}
}

// A killed hook may leave the start lock without ever opening the turn.
// A Stop must still close that turn.
func TestHookCapture_StopOfATurnThatWasNotWritten(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done one"))
	release, ok := lockStart(ref, "p2")
	if !ok {
		t.Fatal("reserve start")
	}
	defer release()
	event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p2", "done two")))
	if err != nil || event == nil || event.Type != eventTurnEnd {
		t.Errorf("event = %+v, %v", event, err)
	}
	wantText(t, visible(t, readString(t, ref)), []string{"done one", "done two"}, nil)
}

// A turn known only from its end is not reported as started. So Entire next
// finishes the checkpoints of the turn before, which must still have its content.
func TestHookCapture_TurnWithoutToolsKeepsUnfinishedCheckpoints(t *testing.T) {
	for _, reply := range []string{"NEW", ""} {
		t.Run("reply="+reply, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "OLD")
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(c.repo, ".git", "entire-sessions", "s1.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(`{"turn_checkpoint_ids":["a"],"checkpoint_transcript_start":4}`), 0o600); err != nil {
				t.Fatal(err)
			}
			backdate(t, ref, 25*time.Hour)
			c.send(HookNameStop, stopPayload("s1", "p2", reply))
			wantText(t, visible(t, readString(t, ref)), []string{"OLD", reply}, []string{"missing here"})
		})
	}
}

// A hook that cannot note its event must not cost the turn or the prompt.
func TestHookCapture_UnpromptedTurnWhoseEventsCannotBeNoted(t *testing.T) {
	dataDir(t)
	newRepo(t)
	ref, err := sessionRefForID("s1")
	if err != nil {
		t.Fatal(err)
	}
	events := sibling(ref, eventsExt)
	if err := os.MkdirAll(events, 0o700); err != nil { // in the way of the file
		t.Fatal(err)
	}
	event, err := New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p1", "exec", `{"command":"x"}`, `"OUT"`)))
	if err != nil || event == nil || event.Type != eventTurnStart {
		t.Fatalf("event = %+v, %v; Entire is told only without an error", event, err)
	}
	if problem := readString(t, filepath.Join(filepath.Dir(ref), problemFile)); !strings.Contains(problem, "tool call") {
		t.Errorf("problem = %s", problem)
	}

	late := []byte(`{"session_id":"s1","prompt_id":"p1","prompt":"LATE"}`)
	if _, err := New().ParseHook(HookNameUserPromptSubmit, late); err == nil {
		t.Error("the prompt is lost without an error")
	}
	if err := os.Remove(events); err != nil {
		t.Fatal(err)
	}
	if _, err := New().ParseHook(HookNameUserPromptSubmit, late); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, events); !strings.Contains(got, "LATE") {
		t.Errorf("the second copy did not recover the prompt: %s", got)
	}
}

// A session missing from the store can come back. Its next prompt must
// still be able to start the turn, even if a tool hook arrived first.
func TestHookCapture_StoreLosesSession(t *testing.T) {
	for _, source := range []string{"transcript", "index"} {
		t.Run(source, func(t *testing.T) {
			dir := dataDir(t)
			c := newRepo(t)
			db := newStore(t, dir, "cli")
			c.hook(HookNameSessionStart, "s1", "")
			ref := c.prompt("s1", "p1", "first")
			putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "done"))
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			if source == "index" {
				if err := removeTranscript(ref); err != nil {
					t.Fatal(err)
				}
			}
			mustExec(t, db, "DELETE FROM sessions WHERE id = 's1'")
			payload := toolPayload("s1", "p2", "exec", `{"command":"x"}`, `"OUT"`)
			event, err := New().ParseHook(HookNamePostToolUse, []byte(payload))
			if err != nil || event != nil {
				t.Fatalf("tool hook started a store-backed turn: event = %+v, err = %v", event, err)
			}
			putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "done"))
			c.prompt("s1", "p2", "next")
		})
	}
}

func TestHookCapture_DelayedHooksAfterSessionEnd(t *testing.T) {
	for _, tc := range []struct{ hook, reply string }{
		{HookNameStop, "done"},
		{HookNameStop, ""},
		{HookNamePostToolUse, "done"},
	} {
		t.Run(tc.hook+"/"+tc.reply, func(t *testing.T) {
			hook := tc.hook
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "ask")
			tool := toolPayload("s1", "p1", "exec", `{"command":"x"}`, `"OUT"`)
			stop := stopPayload("s1", "p1", tc.reply)
			c.send(HookNamePostToolUse, tool)
			c.send(HookNameStop, stop)
			c.send(HookNameSessionEnd, `{"session_id":"s1"}`)
			payload := stop
			if hook == HookNamePostToolUse {
				payload = tool
			}
			event, err := New().ParseHook(hook, []byte(payload))
			if err != nil || event != nil || readTurn(ref) != nil || hasEvents(ref) {
				t.Fatalf("delayed hook revived session: %+v, %v", event, err)
			}
			c.hook(HookNameSessionStart, "s1", "")
			event, err = New().ParseHook(HookNamePostToolUse, []byte(toolPayload("s1", "p2", "exec", `{}`, `"NEW"`)))
			if err != nil || event == nil || event.Type != eventTurnStart {
				t.Fatalf("resumed session: %+v, %v", event, err)
			}
		})
	}
}

func TestHookCapture_InterruptedTwiceWithoutSessionStart(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.prompt("s1", "p1", "first")
	for _, step := range []struct {
		hook, payload string
		want          int
	}{
		{HookNameSessionEnd, `{"session_id":"s1"}`, eventTurnEnd},
		{HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"OUT"`), eventTurnStart},
		{HookNameSessionEnd, `{"session_id":"s1"}`, eventTurnEnd},
	} {
		event, err := New().ParseHook(step.hook, []byte(step.payload))
		if err != nil || event == nil || event.Type != step.want {
			t.Fatalf("%s: %+v, %v", step.hook, event, err)
		}
	}
}

func TestHookCapture_StopOnlyTurnLateHooks(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	stop := stopPayload("s1", "p2", "second")
	c.send(HookNameStop, stop)
	late := func(hook, payload string) {
		t.Helper()
		event, err := New().ParseHook(hook, []byte(payload))
		if err != nil || event != nil {
			t.Errorf("late %s: %+v, %v", hook, event, err)
		}
	}
	late(HookNameStop, stop)
	late(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"OUT"`))
	for _, id := range []string{"p3", "p4"} {
		c.prompt("s1", id, "next")
		late(HookNameStop, stop)
		if turn := readTurn(ref); turn == nil || !turn.Open || turn.PromptID != id {
			t.Errorf("late Stop closed %s: %+v", id, turn)
		}
		c.send(HookNameStop, stopPayload("s1", id, "done"))
	}
}

func TestHookCapture_LatePromptExpiresWithItsTools(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"EARLY"`))
	ref, err := sessionRefForID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	backdate(t, ref, 13*time.Hour)
	c.send(HookNameStop, stopPayload("s1", "p1", "REPLY"))
	c.send(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p1","prompt":"LATE"}`)
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	backdate(t, ref, 12*time.Hour)
	c.send(HookNameStop, stopPayload("s1", "p2", "YOUNGER"))
	wantText(t, visible(t, readString(t, ref)), []string{"EARLY", "REPLY", "LATE", "YOUNGER"}, nil)
	backdate(t, ref, 13*time.Hour)
	c.prompt("s1", "p3", "next")
	wantText(t, visible(t, readString(t, ref)), []string{"YOUNGER"}, []string{"EARLY", "REPLY", "LATE"})
}

func TestHookCapture_ToolsBeforeLatePromptSurviveUntilTurnExpires(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"EARLY"`))
	ref, err := sessionRefForID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := New().PrepareTranscript(ref); err != nil {
		t.Fatal(err)
	}
	backdate(t, ref, 25*time.Hour)
	c.send(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p1","prompt":"LATE"}`)
	c.send(HookNameStop, stopPayload("s1", "p1", "REPLY"))
	wantText(t, visible(t, readString(t, ref)), []string{"EARLY", "LATE", "REPLY"}, nil)
}

func TestHookCapture_PromptAfterLaterTurnOrSessionEnd(t *testing.T) {
	for _, scenario := range []string{"next turn", "ended", "duplicate", "index"} {
		t.Run(scenario, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			if scenario == "duplicate" {
				c.prompt("s1", "p2", "LATE")
			} else {
				c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"OUT"`))
			}
			c.send(HookNameStop, stopPayload("s1", "p2", "end"))
			if scenario == "next turn" {
				c.prompt("s1", "p3", "third")
			} else {
				c.send(HookNameSessionEnd, `{"session_id":"s1"}`)
				if scenario == "index" {
					if err := removeTranscript(ref); err != nil {
						t.Fatal(err)
					}
				}
			}
			for range 2 {
				event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"session_id":"s1","prompt_id":"p2","prompt":"LATE"}`))
				if err != nil || event != nil {
					t.Fatalf("late prompt: %+v, %v", event, err)
				}
			}
			if turn := readTurn(ref); scenario == "next turn" {
				if turn == nil || !turn.Open || turn.PromptID != "p3" {
					t.Fatalf("changed current turn: %+v", turn)
				}
			} else if turn != nil {
				t.Fatalf("revived turn: %+v", turn)
			}
			if got := visible(t, readString(t, ref)); strings.Count(got, "LATE") != 1 {
				t.Fatalf("want one prompt: %s", got)
			}
		})
	}
}

func TestHookCapture_PromptAfterNextTurnExpiresSeparately(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{}`, `"OUT"`))
	c.send(HookNameStop, stopPayload("s1", "p1", "finished"))
	ref := c.prompt("s1", "p2", "SECOND")
	c.send(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p1","prompt":"LATE"}`)
	backdate(t, ref, 13*time.Hour)
	c.send(HookNameStop, stopPayload("s1", "p2", "YOUNGER"))
	backdate(t, ref, 12*time.Hour)
	c.prompt("s1", "p3", "next")
	wantText(t, visible(t, readString(t, ref)), []string{"SECOND", "YOUNGER"}, []string{"OUT", "LATE"})
}

func TestHookCapture_StoreBackedLateStopAfterMissedPrompt(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	db := newStore(t, dir, "cli")
	c.hook(HookNameSessionStart, "s1", "")
	ref := c.prompt("s1", "p1", "first")
	first := []string{userMsg("u1", "first"), assistantMsg("a1", "one")}
	putChain(t, db, "s1", first...)
	c.send(HookNameStop, stopPayload("s1", "p1", "one"))
	putChain(t, db, "s1", append(first, userMsg("u2", "second"), assistantMsg("a2", "two"))...)
	c.send(HookNameStop, stopPayload("s1", "p2", "two"))
	latePrompt := func() {
		t.Helper()
		event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"session_id":"s1","prompt_id":"p2","prompt":"second"}`))
		if err != nil || event != nil {
			t.Fatalf("reopened the second turn: %+v, %v", event, err)
		}
	}
	latePrompt()
	if turn := readTurn(ref); turn == nil || turn.Open {
		t.Fatalf("expected a closed turn: %+v", turn)
	}
	c.prompt("s1", "p3", "third")
	latePrompt()
	for _, payload := range []string{stopPayload("s1", "p1", "one"), stopPayload("s1", "p2", "two")} {
		event, err := New().ParseHook(HookNameStop, []byte(payload))
		if err != nil || event != nil {
			t.Errorf("late stop: %+v, %v", event, err)
		}
		if turn := readTurn(ref); turn == nil || !turn.Open || turn.PromptID != "p3" {
			t.Fatalf("late stop closed third turn: %+v", turn)
		}
	}
}

// Turn membership survives clearing, and also loads from pre-metadata
// transcripts where the hook notice carried the key.
func TestHookTurnRoundTrip(t *testing.T) {
	t.Parallel()
	events := []hookEvent{
		{Kind: eventPrompt, PromptID: "first", Text: "ask"},
		{Kind: eventTool, PromptID: "first", Tool: "exec", Text: "output"},
		{Kind: eventReply, PromptID: "second", Text: "reply"},
		{Kind: eventPrompt, PromptID: "third", Text: "next"},
	}
	for _, mode := range []string{"current", "legacy", "index"} {
		records := recordsFromEvents(events, nil)
		if mode != "legacy" {
			late := hookEvent{Kind: eventPrompt, PromptID: "second", Text: "late"}
			records = append(records, newRecords(records, []hookEvent{late})...)
		}
		for i := range records {
			switch mode {
			case "legacy":
				records[i].HookTurn = ""
			case "index":
				records[i] = records[i].clear()
			}
		}
		data, err := encodeRecords(records)
		if err != nil {
			t.Fatal(err)
		}
		decoded := decodeRecords(data)
		if len(decoded) != len(records) {
			t.Fatalf("%s: got %d lines, want %d", mode, len(decoded), len(records))
		}
		for i, r := range decoded {
			want := hashText("first")
			if i == 6 || i == 7 {
				want = hashText("third")
			} else if i >= 4 {
				want = hashText("second")
			}
			if r.HookTurn != want {
				t.Errorf("%s line %d: turn %q, want %q", mode, i, r.HookTurn, want)
			}
		}
	}
}

func wantStartAvailable(t *testing.T, ref, id string) {
	t.Helper()
	release, ok := lockStart(ref, id)
	if !ok {
		t.Fatalf("start lock for %s still held", id)
	}
	release()
}

func TestHookCapture_ReleaseStartBeforeStop(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	wantStartAvailable(t, ref, "p1")
	c.send(HookNameStop, stopPayload("s1", "p1", "one"))
	c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"ran"`))
	wantStartAvailable(t, ref, "p2")
	c.send(HookNameStop, stopPayload("s1", "p2", "two"))
	c.send(HookNameStop, stopPayload("s1", "p3", "three"))
	wantStartAvailable(t, ref, "p3")
	// No SessionEnd. The transcript alone still identifies a delayed copy.
	c.prompt("s1", "p4", "fourth")
	event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p1", "one")))
	if err != nil || event != nil {
		t.Fatalf("late Stop: %+v, %v", event, err)
	}
}

func TestHookCapture_ToolRecordedBeforeTurnCouldStart(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer=%t", newer), func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done one"))
			// A tool hook that timed out waiting for the lock can only note its event.
			raw := hookPayload{SessionID: "s1", PromptID: "p2", ToolName: "exec", ToolResponse: []byte(`"OUT"`)}
			if err := noteEvent(ref, eventTool, raw, []byte(toolPayload("s1", "p2", "exec", `{}`, `"OUT"`))); err != nil {
				t.Fatal(err)
			}
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			wantText(t, visible(t, readString(t, ref)), []string{"OUT"}, nil)
			if newer {
				c.prompt("s1", "p3", "third")
			}
			event, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", "p2", "done two")))
			if newer {
				if err != nil || event != nil || !readTurn(ref).Open {
					t.Errorf("late Stop = %+v, %v", event, err)
				}
				return
			}
			if err != nil || event == nil || event.Type != eventTurnEnd {
				t.Errorf("Stop = %+v, %v", event, err)
			}
			wantText(t, visible(t, readString(t, ref)), []string{"done two"}, nil)
		})
	}
}

func TestHookCapture_StoreRecordsExpireAfterStoreLoss(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	db := newStore(t, dir, "cli")
	ref := c.prompt("s1", "p1", "old prompt")
	putChain(t, db, "s1", userMsg("u1", "old prompt"), assistantMsg("a1", "old reply"))
	c.send(HookNameStop, stopPayload("s1", "p1", "old reply"))
	wantText(t, visible(t, readString(t, ref)), []string{"old prompt", "old reply"}, nil)
	backdate(t, ref, 2*unsavedTranscriptAge)
	mustExec(t, db, "DELETE FROM sessions WHERE id = 's1'")
	c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"OUT"`))
	if err := expireTurns(ref, false); err != nil {
		t.Fatal(err)
	}
	wantText(t, visible(t, readString(t, ref)), nil, []string{"old prompt", "old reply"})
}

func TestHookCapture_PromptWithoutIDAfterStoreLoss(t *testing.T) {
	dir := dataDir(t)
	c := newRepo(t)
	db := newStore(t, dir, "cli")
	ref := c.prompt("s1", "p1", "first")
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "done"))
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	mustExec(t, db, "DELETE FROM sessions WHERE id = 's1'")
	c.prompt("s1", "", "next")
	if turn := readTurn(ref); turn == nil || turn.Settled {
		t.Fatalf("missing store: %+v", turn)
	}
}

func TestHookCapture_PromptsFromTurnOffset(t *testing.T) {
	for _, firstTool := range []bool{false, true} {
		t.Run(fmt.Sprintf("tool=%t", firstTool), func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			if firstTool {
				c.send(HookNamePostToolUse, toolPayload("s1", "p2", "exec", `{}`, `"OUT"`))
			}
			c.send(HookNameStop, stopPayload("s1", "p2", "second reply"))
			c.prompt("s1", "p3", "third")
			offset, err := New().GetTranscriptPosition(ref)
			if err != nil {
				t.Fatal(err)
			}
			c.send(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p2","prompt":"second"}`)
			got, err := New().ExtractPrompts(ref, offset)
			if err != nil || !slices.Equal(got, []string{"third"}) {
				t.Errorf("third turn: %v, %v", got, err)
			}
			all, err := New().ExtractPrompts(ref, 0)
			if err != nil || !slices.Contains(all, "second") {
				t.Errorf("full history: %v, %v", all, err)
			}
		})
	}
}

func TestStoreTurnsExpireWithoutSessionEnd(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	putChain(t, db, "s1", userMsg("u1", "first"), assistantMsg("a1", "done"))
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	c.prompt("s1", "p2", "second")
	wantStartAvailable(t, ref, "p1")
	wantStartAvailable(t, ref, "p2")
	current := readTurn(ref)
	key := hashText("p1")
	if current == nil || current.Recent[key] == 0 {
		t.Fatalf("lost store history: %+v", current)
	}
	current.Recent[key] = time.Now().Add(-25 * time.Hour).Unix()
	if err := writeTurn(ref, *current); err != nil {
		t.Fatal(err)
	}
	c.prompt("s1", "p3", "third")
	if got := readTurn(ref); got == nil || got.Recent[key] != 0 || got.Recent[hashText("p2")] == 0 {
		t.Fatalf("after expiry: %+v", got)
	}
}

func TestHookCapture_PromptDuringToolStart(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "first")
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	// Simulate a timed-out prompt while a slow tool hook has the lock.
	unlock, locked := lockStart(ref, "p2")
	if !locked {
		t.Fatal("reserve tool start")
	}
	raw := hookPayload{SessionID: "s1", PromptID: "p2", Prompt: "SECOND"}
	payload := []byte(`{"session_id":"s1","prompt_id":"p2","prompt":"SECOND"}`)
	event, err := handleTurnHook(&protocol.EventJSON{SessionID: "s1", SessionRef: ref}, HookNameUserPromptSubmit, raw, payload, readTurn(ref), false)
	unlock()
	if err != nil || event != nil {
		t.Fatalf("contended start: %+v, %v", event, err)
	}
	c.send(HookNameStop, stopPayload("s1", "p2", "finished"))
	if got := visible(t, readString(t, ref)); strings.Count(got, "SECOND") != 1 {
		t.Fatalf("lost or duplicated prompt: %s", got)
	}
}

func TestHookCapture_QueuedAndNormalPromptShareTurn(t *testing.T) {
	t.Parallel()
	normal := hookEvent{Kind: eventPrompt, PromptID: "p1", Hash: "one", Text: "first"}
	queued := normal
	queued.Hash = "different payload"
	for _, pair := range [][]hookEvent{{normal, queued}, {queued, normal}} {
		first := newRecords(nil, pair[:1])
		if len(first) != 2 || len(newRecords(first, pair[1:])) != 0 || len(newRecords(nil, pair)) != len(first) {
			t.Errorf("expected one prompt and one notice for %v", pair)
		}
	}
}

func TestPromptStartsDuringUnrelatedLock(t *testing.T) {
	for _, id := range []string{"p2", ""} {
		t.Run("id="+id, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			unlock, locked := lockSession(ref, 0)
			if !locked {
				t.Fatal("lock session")
			}
			raw := hookPayload{SessionID: "s1", PromptID: id, Prompt: "SECOND"}
			payload := fmt.Appendf(nil, `{"session_id":"s1","prompt_id":%q,"prompt":"SECOND"}`, id)
			event, err := handleTurnHook(&protocol.EventJSON{SessionID: "s1", SessionRef: ref}, HookNameUserPromptSubmit, raw, payload, readTurn(ref), false)
			unlock()
			if err != nil || event == nil || event.Type != eventTurnStart {
				t.Fatalf("prompt: %+v, %v", event, err)
			}
			if err := New().PrepareTranscript(ref); err != nil {
				t.Fatal(err)
			}
			end, err := New().ParseHook(HookNameStop, []byte(stopPayload("s1", id, "finished")))
			if err != nil || end == nil || end.Type != eventTurnEnd {
				t.Fatalf("stop: %+v, %v", end, err)
			}
			wantText(t, visible(t, readString(t, ref)), []string{"first", "SECOND", "finished"}, nil)
		})
	}
}

func TestStoredPromptSurvivesSessionLockTimeout(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	c := newRepo(t)
	chain := []string{userMsg("u1", "first"), assistantMsg("a1", "done")}
	ref := c.prompt("s1", "p1", "first")
	putChain(t, db, "s1", chain...)
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	unlock, ok := lockSession(ref, 0)
	if !ok {
		t.Fatal("lock session")
	}
	event, err := New().ParseHook(HookNameUserPromptSubmit, []byte(`{"session_id":"s1","prompt_id":"p2","prompt":"second"}`))
	unlock()
	if err != nil || event == nil || event.Type != eventTurnStart {
		t.Fatalf("prompt: %+v, %v", event, err)
	}
	putChain(t, db, "s1", append(chain, userMsg("u2", "second"), assistantMsg("a2", "working"), userMsg("u3", "steer"), assistantMsg("a3", "finished"))...)
	c.send(HookNameStop, stopPayload("s1", "p2", "finished"))
	wantText(t, visible(t, readString(t, ref)), []string{"second", "working", "steer", "finished"}, nil)
}

func TestQueuedEventsFollowTurnOffset(t *testing.T) {
	for _, start := range []string{HookNamePostToolUse, HookNameUserPromptSubmit} {
		t.Run(start, func(t *testing.T) {
			dataDir(t)
			c := newRepo(t)
			ref := c.prompt("s1", "p1", "first")
			c.send(HookNameStop, stopPayload("s1", "p1", "done"))
			prompt := `{"session_id":"s1","prompt_id":"p2","prompt":"SECOND"}`
			tool := toolPayload("s1", "p2", "write", `{"file_path":"second.txt"}`, `"OK"`)
			release, ok := lockStart(ref, "p2")
			if !ok {
				t.Fatal("start lock")
			}
			c.send(HookNameUserPromptSubmit, prompt)
			c.send(HookNamePostToolUse, tool)
			release()
			payload := prompt
			if start == HookNamePostToolUse {
				payload = tool
			}
			event, err := New().ParseHook(start, []byte(payload))
			if err != nil || event == nil || event.Type != eventTurnStart {
				t.Fatalf("start: %+v, %v", event, err)
			}
			offset, err := New().GetTranscriptPosition(ref)
			if err != nil {
				t.Fatal(err)
			}
			c.send(HookNameStop, stopPayload("s1", "p2", "finished"))
			if got, err := New().ExtractPrompts(ref, offset); err != nil || !slices.Equal(got, []string{"SECOND"}) {
				t.Errorf("prompts: %v %v", got, err)
			}
			if got, _, err := New().ExtractModifiedFiles(ref, offset); err != nil || !slices.Equal(got, []string{"second.txt"}) {
				t.Errorf("files: %v %v", got, err)
			}
		})
	}
}
