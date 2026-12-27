package devin

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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

// A cloud machine may never see another session, so nothing else would remove
// the notes.
func TestHookCapture_NotesGoWhenTheTurnEnds(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	status := toolPayload("s1", "p1", "exec", `{"command":"git status"}`, `{"success":true,"output":"CLEAN"}`)
	c.send(HookNamePostToolUse, status)
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if _, err := os.Stat(sibling(ref, eventsExt)); !os.IsNotExist(err) {
		t.Errorf("hook events are still on disk: %v", err)
	}
	first := readString(t, ref)
	c.send(HookNameStop, stopPayload("s1", "p1", "done")) // a late second copy
	if got := readString(t, ref); got != first {
		t.Errorf("a repeated stop changed the transcript:\n%s", got)
	}

	// Another hook may send Devin back to work in the same turn.
	records := decodeRecords([]byte(first))
	for i := range records {
		if at, err := time.Parse(time.RFC3339Nano, records[i].Timestamp); err == nil {
			records[i].Timestamp = at.Add(-time.Minute).Format(time.RFC3339Nano)
		}
	}
	if err := writeRecords(ref, records); err != nil {
		t.Fatal(err)
	}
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
	lockSession(ref)()
	if took := time.Since(start); took > time.Second {
		t.Errorf("waited %s for a dead process", took)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("lock left behind: %v", err)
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
	if info, err := os.Stat(sibling(ref, eventsExt)); err != nil || info.Size() > 4<<20 || info.Mode().Perm()&0o077 != 0 {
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
			old := time.Now().Add(-25 * time.Hour)
			if withTranscript {
				if err := New().PrepareTranscript(ref); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(ref, old, old); err != nil {
					t.Fatal(err)
				}
			} else if err := removeIfPresent(ref); err != nil {
				t.Fatal(err)
			}
			c.hook(HookNameSessionStart, "s2", "")
			if !hasEvents(ref) {
				t.Fatal("recent events were removed")
			}
			if err := os.Chtimes(sibling(ref, eventsExt), old, old); err != nil {
				t.Fatal(err)
			}
			c.hook(HookNameSessionStart, "s3", "")
			if hasEvents(ref) {
				t.Fatal("day-old events are still there")
			}
			if left := c.copies("STEP1"); len(left) != 0 {
				t.Errorf("raw content is left in %v", left)
			}
			c.prompt("s1", "p2", "second")
			c.send(HookNameStop, stopPayload("s1", "p2", "done"))
			wantText(t, visible(t, readString(t, ref)), []string{"missing here", "second"}, []string{"LOST"})
		})
	}
}

// An interrupted turn fires no Stop. When the session ends, its notes move to the
// transcript instead of lying about for a day.
func TestHookCapture_SessionEndDuringATurn(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	ref := c.prompt("s1", "p1", "ask")
	c.send(HookNamePostToolUse, toolPayload("s1", "p1", "exec", `{"command":"one"}`, `{"output":"STEP1"}`))
	c.hook(HookNameSessionEnd, "s1", "")
	if hasEvents(ref) {
		t.Error("the notes are still there")
	}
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
