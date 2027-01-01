package devin

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestVerifiedFirstWrite(t *testing.T) {
	repo := newRepo(t).repo
	file := func(root string) json.RawMessage {
		t.Helper()
		path := filepath.Join(root, "sample.txt")
		if err := os.WriteFile(path, []byte("one"), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(map[string]string{"file_path": path, "content": "one"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	inside, outside := file(repo), file(t.TempDir())
	for name, change := range map[string]func(*hookPayload, []record){
		"match":               nil,
		"outside":             func(h *hookPayload, r []record) { h.ToolInput = outside; r[2].ToolCalls[0].Input = outside },
		"synthetic":           func(_ *hookPayload, r []record) { r[1].Synthetic = true },
		"stale":               func(_ *hookPayload, r []record) { r[1].Created = time.Now().Add(-time.Hour) },
		"different hook":      func(h *hookPayload, _ []record) { h.ToolUseID = "other" },
		"different arguments": func(h *hookPayload, _ []record) { h.ToolInput = outside },
		"different output":    func(_ *hookPayload, r []record) { r[3].Text = "different" },
		"another user":        func(_ *hookPayload, r []record) { r[2].Role = roleUser },
		"missing boundary":    func(_ *hookPayload, r []record) { r[0].ID = "foreign" },
		"reused call":         func(_ *hookPayload, r []record) { r[0].ToolCallID = "write-1" },
		"reused message":      func(_ *hookPayload, r []record) { r[2].ID = r[1].ID },
		"failed":              func(_ *hookPayload, r []record) { r[3].Failed = true },
		"subagent":            func(_ *hookPayload, r []record) { r[3].subagent = "child" },
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			raw := hookPayload{ToolName: ToolWrite, ToolUseID: "write-1", ToolInput: inside, ToolResponse: []byte(`{"success":true,"output":"ok"}`)}
			prior := record{ID: "old", Role: roleAssistant}
			all := []record{
				prior,
				{ID: "new", Role: roleUser, Text: "first", Created: now},
				{ID: "call", Role: roleAssistant, ToolCalls: []recordToolCall{{ID: raw.ToolUseID, Name: raw.ToolName, Input: inside}}, Created: now},
				{ID: "result", Role: roleTool, ToolCallID: raw.ToolUseID, Text: "ok", Created: now},
			}
			if change != nil {
				change(&raw, all)
			}
			user, ok := verifiedFirstWrite(raw, all, []record{prior})
			if ok != (change == nil) || (ok && user.ID != "new") {
				t.Errorf("verified=%v, message=%q", ok, user.ID)
			}
		})
	}
}

func TestLockSession_DeadOwnerCanBeRetried(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("Signal 0 is unavailable on Windows")
	}
	ref := filepath.Join(t.TempDir(), "s1.jsonl")
	child := exec.Command("git", "version")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	// A per-prompt start takes the lock without waiting. It must still
	// recover ownership when a previous submit was killed.
	path := sibling(ref, "."+hashText("p1")+".start"+lockExt)
	if err := os.WriteFile(path, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	wantStartAvailable(t, ref, "p1")
	if err := os.WriteFile(sibling(ref, lockExt), []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	release, ok := lockSession(ref, 300*time.Millisecond)
	if !ok {
		t.Fatal("an exited hook still owns the lock")
	}
	defer release()
	if unlock, ok := lockSession(ref, 30*time.Millisecond); ok {
		unlock()
		t.Fatal("a live owner's lock was stolen")
	}
}
