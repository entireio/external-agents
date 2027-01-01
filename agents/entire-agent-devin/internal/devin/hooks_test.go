package devin

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// liveSessionID is the word-pair session ID captured from a live devin run.
const liveSessionID = "snowy-efraasia"

type hookMatcher struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

func TestInfoOptionalCaptureFields(t *testing.T) {
	t.Parallel()
	info := New().Info()
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	const key = "oversized_tool_notice_hooks"
	if got := string(fields[key]); got != `["post-tool-use"]` {
		t.Errorf("notice hooks = %s", got)
	}
	const dirKey = "capture_data_dir"
	if got := string(fields[dirKey]); got != `"entire-devin"` || info.CaptureDataDir != transcriptSubdir {
		t.Errorf("capture directory = %s, expected a single component matching the transcript directory", got)
	}
	// A protocol v1 reader without the optional field still sees all hooks.
	var legacy struct {
		Version int      `json:"protocol_version"`
		Hooks   []string `json:"hook_names"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.Version != 1 || !reflect.DeepEqual(legacy.Hooks, info.HookNames) {
		t.Fatalf("legacy hook discovery = %+v, %v", legacy, err)
	}
	info.OversizedToolNoticeHooks = nil
	info.CaptureDataDir = ""
	without, err := json.Marshal(info)
	if err != nil || strings.Contains(string(without), key) || strings.Contains(string(without), dirKey) {
		t.Fatalf("empty optional fields should be omitted: %s, %v", without, err)
	}
}

// Payloads below are verbatim captures from devin 3000.2.17 (see AGENT.md).

func TestParseHook_SessionStart(t *testing.T) {
	newStore(t, dataDir(t), "cli")
	repo := newRepo(t).repo

	a := New()
	payload := []byte(`{"hook_event_name":"SessionStart","source":"startup","session_id":"snowy-efraasia"}`)
	event, err := a.ParseHook(HookNameSessionStart, payload)
	if err != nil {
		t.Fatalf("ParseHook: %v", err)
	}
	if event.Type != eventSessionStart {
		t.Errorf("Type = %d, want %d", event.Type, eventSessionStart)
	}
	if event.SessionID != liveSessionID {
		t.Errorf("SessionID = %q, want %q", event.SessionID, liveSessionID)
	}
	want := filepath.Join(repo, ".git", "entire-devin", liveSessionID+".jsonl")
	if event.SessionRef != want {
		t.Errorf("SessionRef = %q, want %q", event.SessionRef, want)
	}
}

func TestParseHook_UserPromptSubmit(t *testing.T) {
	t.Setenv("ENTIRE_REPO_ROOT", t.TempDir())

	a := New()
	payload := []byte(`{"hook_event_name":"UserPromptSubmit","prompt":"Create a file named hello.txt","session_id":"snowy-efraasia","prompt_id":"54697fcd-fbea-4b60-b718-f3abcf9375fc"}`)
	event, err := a.ParseHook(HookNameUserPromptSubmit, payload)
	if err != nil {
		t.Fatalf("ParseHook: %v", err)
	}
	if event.Type != eventTurnStart {
		t.Errorf("Type = %d, want %d", event.Type, eventTurnStart)
	}
	if event.Prompt != "Create a file named hello.txt" {
		t.Errorf("Prompt = %q", event.Prompt)
	}
	if event.SessionRef == "" {
		t.Error("SessionRef is empty, want derived transcript path")
	}
}

// Esc fires no Stop. Entire learns which files a turn changed only from its end, so
// a session that is closed after it has to report that end.
func TestParseHook_SessionEndAfterAnInterruptedTurn(t *testing.T) {
	c := newRepo(t)
	dataDir(t)
	end := func(want int) {
		t.Helper()
		event, err := New().ParseHook(HookNameSessionEnd, []byte(`{"session_id":"s1"}`))
		got := 0
		if event != nil {
			got = event.Type
		}
		if err != nil || got != want {
			t.Errorf("event = %d, %v, want %d", got, err, want)
		}
	}
	c.prompt("s1", "p1", "ask")
	end(eventTurnEnd)
	end(0) // a second copy of the hook, while Entire may still look for files
	c.hook(HookNameSessionStart, "s1", "")
	end(eventSessionEnd)
	c.prompt("s1", "p2", "interrupted again")
	end(eventTurnEnd)
	c.prompt("s1", "p3", "resumed")
	c.send(HookNameStop, stopPayload("s1", "p3", "done"))
	end(eventSessionEnd)
}

func TestParseHook_StopAndSessionEnd(t *testing.T) {
	t.Setenv("ENTIRE_REPO_ROOT", t.TempDir())
	a := New()

	stop := []byte(`{"hook_event_name":"Stop","stop_hook_active":false,"session_id":"snowy-efraasia","prompt_id":"54697fcd-fbea-4b60-b718-f3abcf9375fc"}`)
	event, err := a.ParseHook(HookNameStop, stop)
	if err != nil {
		t.Fatalf("ParseHook stop: %v", err)
	}
	if event.Type != eventTurnEnd {
		t.Errorf("stop Type = %d, want %d", event.Type, eventTurnEnd)
	}

	end := []byte(`{"hook_event_name":"SessionEnd","reason":"session_complete","session_id":"snowy-efraasia","prompt_id":"54697fcd-fbea-4b60-b718-f3abcf9375fc"}`)
	event, err = a.ParseHook(HookNameSessionEnd, end)
	if err != nil {
		t.Fatalf("ParseHook session-end: %v", err)
	}
	if event.Type != eventSessionEnd {
		t.Errorf("session-end Type = %d, want %d", event.Type, eventSessionEnd)
	}
}

func TestParseHook_Edges(t *testing.T) {
	t.Parallel()
	a := New()

	if event, err := a.ParseHook("unknown-hook", []byte(`{}`)); err != nil || event != nil {
		t.Errorf("unknown hook: event=%v err=%v, want nil,nil", event, err)
	}
	if event, err := a.ParseHook(HookNameStop, []byte(`{"hook_event_name":"Stop"}`)); err != nil || event != nil {
		t.Errorf("missing session_id: event=%v err=%v, want nil,nil", event, err)
	}
	if _, err := a.ParseHook(HookNameStop, []byte(`{not json`)); err == nil {
		t.Error("expected error for malformed JSON")
	}
}

func setupHooksTestRepo(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", tmpDir)
	return tmpDir
}

func installedHooks(t *testing.T, repoDir string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoDir, ".devin", HooksFileName))
	if err != nil {
		t.Fatalf("read hooks file: %v", err)
	}
	rawHooks := make(map[string]json.RawMessage)
	if err := json.Unmarshal(data, &rawHooks); err != nil {
		t.Fatalf("parse hooks file: %v", err)
	}
	return rawHooks
}

func TestInstallHooks_FreshInstall(t *testing.T) {
	repoDir := setupHooksTestRepo(t)
	a := New()

	count, err := a.InstallHooks(false, false)
	if err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}
	if count != 5 {
		t.Errorf("count = %d, want 5", count)
	}

	rawHooks := installedHooks(t, repoDir)
	for _, event := range []string{"SessionStart", "SessionEnd", "Stop", "UserPromptSubmit"} {
		if _, ok := rawHooks[event]; !ok {
			t.Errorf("hooks file missing event %q", event)
		}
	}

	var stop []hookMatcher
	if err := json.Unmarshal(rawHooks["Stop"], &stop); err != nil {
		t.Fatalf("parse Stop: %v", err)
	}
	if len(stop) != 1 || len(stop[0].Hooks) != 1 {
		t.Fatalf("Stop matchers = %+v", stop)
	}
	if !strings.Contains(stop[0].Hooks[0].Command, "hooks devin stop") {
		t.Errorf("Stop command = %q, want it to invoke 'hooks devin stop'", stop[0].Hooks[0].Command)
	}

	if !hooksInstalled(t) {
		t.Error("AreHooksInstalled = false after install")
	}
}

func TestInstallHooks_Idempotent(t *testing.T) {
	setupHooksTestRepo(t)
	a := New()

	if _, err := a.InstallHooks(false, false); err != nil {
		t.Fatalf("first InstallHooks: %v", err)
	}
	count, err := a.InstallHooks(false, false)
	if err != nil {
		t.Fatalf("second InstallHooks: %v", err)
	}
	if count != 0 {
		t.Errorf("second install count = %d, want 0", count)
	}
}

func TestInstallHooks_PreservesForeignHooks(t *testing.T) {
	repoDir := setupHooksTestRepo(t)
	a := New()

	existing := `{
  "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "./my-hook.sh"}]}],
  "PreToolUse": [{"matcher": "exec", "hooks": [{"type": "command", "command": "./validate.sh"}]}]
}`
	if err := os.MkdirAll(filepath.Join(repoDir, ".devin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".devin", HooksFileName), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := a.InstallHooks(false, false); err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}

	rawHooks := installedHooks(t, repoDir)

	var preToolUse []hookMatcher
	if err := json.Unmarshal(rawHooks["PreToolUse"], &preToolUse); err != nil {
		t.Fatalf("parse PreToolUse: %v", err)
	}
	if len(preToolUse) != 1 || preToolUse[0].Hooks[0].Command != "./validate.sh" {
		t.Errorf("foreign PreToolUse hook not preserved: %+v", preToolUse)
	}

	var stop []hookMatcher
	if err := json.Unmarshal(rawHooks["Stop"], &stop); err != nil {
		t.Fatalf("parse Stop: %v", err)
	}
	foundForeign, foundEntire := false, false
	for _, m := range stop {
		for _, h := range m.Hooks {
			if h.Command == "./my-hook.sh" {
				foundForeign = true
			}
			if isEntireHook(h.Command) {
				foundEntire = true
			}
		}
	}
	if !foundForeign || !foundEntire {
		t.Errorf("Stop hooks foreign=%v entire=%v, want both true: %+v", foundForeign, foundEntire, stop)
	}
}

func TestUninstallHooks_RemovesOnlyEntireHooks(t *testing.T) {
	repoDir := setupHooksTestRepo(t)
	a := New()

	existing := `{"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "./my-hook.sh"}]}]}`
	if err := os.MkdirAll(filepath.Join(repoDir, ".devin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".devin", HooksFileName), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := a.InstallHooks(false, false); err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}
	if err := a.UninstallHooks(); err != nil {
		t.Fatalf("UninstallHooks: %v", err)
	}

	if hooksInstalled(t) {
		t.Error("AreHooksInstalled = true after uninstall")
	}

	rawHooks := installedHooks(t, repoDir)
	var stop []hookMatcher
	if err := json.Unmarshal(rawHooks["Stop"], &stop); err != nil {
		t.Fatalf("parse Stop: %v", err)
	}
	if len(stop) != 1 || stop[0].Hooks[0].Command != "./my-hook.sh" {
		t.Errorf("foreign Stop hook not preserved after uninstall: %+v", stop)
	}
	if _, ok := rawHooks["SessionStart"]; ok {
		t.Error("SessionStart still present after uninstall (should be removed when empty)")
	}
}

func TestInstallHooks_Force(t *testing.T) {
	repoDir := setupHooksTestRepo(t)
	a := New()

	if _, err := a.InstallHooks(false, false); err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}
	count, err := a.InstallHooks(false, true)
	if err != nil {
		t.Fatalf("force InstallHooks: %v", err)
	}
	if count != 5 {
		t.Errorf("force install count = %d, want 5", count)
	}

	rawHooks := installedHooks(t, repoDir)
	var stop []hookMatcher
	if err := json.Unmarshal(rawHooks["Stop"], &stop); err != nil {
		t.Fatalf("parse Stop: %v", err)
	}
	total := 0
	for _, m := range stop {
		total += len(m.Hooks)
	}
	if total != 1 {
		t.Errorf("Stop hook count after force = %d, want 1 (no duplicates)", total)
	}
}

// Devin commits while a turn runs, so Entire has to know the model by then.
func TestParseHook_ReportsTheModelDuringTheTurn(t *testing.T) {
	db := newStore(t, dataDir(t), "cli")
	mustExec(t, db, `ALTER TABLE sessions ADD COLUMN model TEXT`)
	c := newRepo(t)
	fire := func(verb, payload string) *protocol.EventJSON {
		t.Helper()
		event, err := New().ParseHook(verb, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	tool := toolPayload("s1", "p1", "exec", `{}`, `"OUT"`)
	if event := fire(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p1","prompt":"one"}`); event == nil || event.Model != "" {
		t.Errorf("before Devin has the session: %+v", event)
	}
	if event := fire(HookNamePostToolUse, tool); event != nil {
		t.Errorf("without a session in the store: %+v", event)
	}
	putChain(t, db, "s1", userMsg("u1", "one"))
	mustExec(t, db, `UPDATE sessions SET model = 'chosen'`)
	event := fire(HookNamePostToolUse, tool)
	if event == nil || event.Type != eventModelUpdate || event.Model != "chosen" || event.SessionID != "s1" {
		t.Errorf("first tool call: %+v", event)
	}
	if event := fire(HookNamePostToolUse, tool); event != nil {
		t.Errorf("reported again: %+v", event)
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if event := fire(HookNamePostToolUse, tool); event != nil {
		t.Errorf("after the turn: %+v", event)
	}
	if event := fire(HookNameUserPromptSubmit, `{"session_id":"s1","prompt_id":"p2","prompt":"two"}`); event == nil || event.Type != eventTurnStart || event.Model != "chosen" {
		t.Errorf("next prompt: %+v", event)
	}
	putChain(t, db, "s1", userMsg("u1", "one"), `{"message_id":"a1","role":"assistant","content":"x","metadata":{"generation_model":"switched"}}`)
	if event := fire(HookNamePostToolUse, strings.Replace(tool, "p1", "p2", 1)); event == nil || event.Model != "switched" {
		t.Errorf("after a change of model: %+v", event)
	}
}

func TestAreHooksInstalled_NoFile(t *testing.T) {
	setupHooksTestRepo(t)
	if hooksInstalled(t) {
		t.Error("AreHooksInstalled = true with no hooks file")
	}
}

func hooksInstalled(t *testing.T) bool {
	t.Helper()
	installed, err := New().AreHooksInstalled()
	if err != nil {
		t.Fatalf("AreHooksInstalled: %v", err)
	}
	return installed
}

func writeHooks(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(setupHooksTestRepo(t), ".devin", HooksFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInstallHooks_ReplacesOutdatedEntireHooks(t *testing.T) {
	for _, old := range []string{
		`sh -c 'if command -v /Users/a/bin/entire >/dev/null 2>&1; then /Users/a/bin/entire hooks devin stop >/dev/null 2>&1 || true; fi'`,
		`entire hooks devin stop`,
		`sh -c 'if command -v '/Users/a b/entire' >/dev/null 2>&1; then '/Users/a b/entire' hooks devin stop >/dev/null 2>&1 || true; fi'`,
	} {
		quoted, _ := json.Marshal(old)
		path := writeHooks(t, `{"Stop":[{"matcher":"","hooks":[{"type":"command","command":`+string(quoted)+`}]}]}`)
		if n, err := New().InstallHooks(false, false); err != nil || n != 5 {
			t.Fatalf("InstallHooks = %d, %v, want 5 changed", n, err)
		}
		got := readString(t, path)
		if strings.Contains(got, "/Users/") || strings.Count(got, "entire hooks devin stop") != 1 {
			t.Errorf("outdated hook not replaced:\n%s", got)
		}
	}
}

func TestHooks_PreserveUserConfiguration(t *testing.T) {
	const user = `{"PreToolUse":{"any":"shape"},"Stop":[` +
		`{"matcher":"","note":"mine","hooks":[{"type":"command","command":"entire status && echo a > b","timeout":5},{"type":"prompt","prompt":"check"}]},` +
		`{"matcher":"x","hooks":[{"type":"command","command":"entire hooks claude-code stop"}]},` +
		`{"hooks":[{"type":"command","command":"./notify.sh; entire hooks devin stop"},{"type":"command","command":"echo 'entire hooks devin stop' >> log"},{"type":"command","command":"my-entire hooks devin stop"},{"type":"command","command":"entire hooks devin stop && ./after.sh"}]}]}`
	path := writeHooks(t, user)
	a := New()
	if hooksInstalled(t) {
		t.Error("the user's own entire commands are not this agent's hooks")
	}
	if _, err := a.InstallHooks(false, true); err != nil {
		t.Fatal(err)
	}
	if !hooksInstalled(t) {
		t.Error("hooks not installed")
	}
	if err := a.UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal([]byte(readString(t, path)), &got); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(user), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after install and uninstall:\n%v\nwant\n%v", got, want)
	}
}

func TestHooks_UnreadableConfigurationIsLeftAlone(t *testing.T) {
	for _, content := range []string{
		`not json`,
		`{"Stop":{"hooks":[]}}`,
		`{"Stop":["text"]}`,
		`{"Stop":[{"hooks":[{"command":7}]}]}`,
	} {
		path := writeHooks(t, content)
		if _, err := New().InstallHooks(false, false); err == nil {
			t.Errorf("InstallHooks accepted %s", content)
		}
		if err := New().UninstallHooks(); err == nil {
			t.Errorf("UninstallHooks accepted %s", content)
		}
		if _, err := New().AreHooksInstalled(); err == nil {
			t.Errorf("AreHooksInstalled gave an answer for %s", content)
		}
		if got := readString(t, path); got != content {
			t.Errorf("%s became %s", content, got)
		}
	}
}

func TestInstallHooks_NullFile(t *testing.T) {
	writeHooks(t, `null`)
	if n, err := New().InstallHooks(false, false); err != nil || n != 5 {
		t.Errorf("InstallHooks = %d, %v", n, err)
	}
}

func TestInstallHooks_KeepsModeAndSymlink(t *testing.T) {
	path := writeHooks(t, `{}`)
	target := filepath.Join(filepath.Dir(filepath.Dir(path)), "shared.json")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().InstallHooks(false, false); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink was replaced: %v, %v", info, err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode() != before.Mode() {
		t.Errorf("mode = %v, %v, want %v", info.Mode(), err, before.Mode())
	}
	if !hooksInstalled(t) {
		t.Error("hooks not installed")
	}
}

func TestInstallHooks_CreatesTargetOfDanglingSymlinkInRepository(t *testing.T) {
	repo := setupHooksTestRepo(t)
	path := filepath.Join(repo, ".devin", HooksFileName)
	if err := os.Mkdir(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("shared.json", path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := New().InstallHooks(false, false); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink was replaced: %v, %v", info, err)
	}
	if got := readString(t, filepath.Join(repo, ".devin", "shared.json")); !strings.Contains(got, "Stop") {
		t.Errorf("target = %q", got)
	}
}

func TestHooks_RefuseLinksOutOfTheRepository(t *testing.T) {
	const theirs = `{"mine":1}`
	for name, link := range map[string]struct{ at, to string }{
		"hooks file, existing target": {filepath.Join(".devin", HooksFileName), "theirs.json"},
		"hooks file, missing target":  {filepath.Join(".devin", HooksFileName), "new.json"},
		"hooks file, missing folder":  {filepath.Join(".devin", HooksFileName), filepath.Join("no", "new.json")},
		"devin directory":             {".devin", ""},
		"two links":                   {filepath.Join(".devin", HooksFileName), "back"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, outside := setupHooksTestRepo(t), t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "theirs.json"), []byte(theirs), 0o600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(outside, link.to)
			if link.to == "back" { // in the repository, but itself a link out
				target = filepath.Join(repo, "inner.json")
				if err := os.Symlink(filepath.Join(outside, "theirs.json"), target); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			at := filepath.Join(repo, link.at)
			if err := os.MkdirAll(filepath.Dir(at), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, at); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if _, err := New().InstallHooks(false, true); err == nil {
				t.Error("InstallHooks followed the link")
			}
			if err := New().UninstallHooks(); err == nil {
				t.Error("UninstallHooks followed the link")
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 1 || readString(t, filepath.Join(outside, "theirs.json")) != theirs {
				t.Errorf("changed outside the repository: %v", entries)
			}
		})
	}
}

func TestAreHooksInstalled_NeedsEveryWorkingHook(t *testing.T) {
	installed := func(t *testing.T, change func(hooks map[string]json.RawMessage)) bool {
		t.Helper()
		repo := setupHooksTestRepo(t)
		if _, err := New().InstallHooks(false, false); err != nil {
			t.Fatal(err)
		}
		hooks := installedHooks(t, repo)
		change(hooks)
		data, err := json.Marshal(hooks)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".devin", HooksFileName), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return hooksInstalled(t)
	}
	if !installed(t, func(map[string]json.RawMessage) {}) {
		t.Error("not installed after install")
	}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop", "SessionEnd"} {
		if installed(t, func(h map[string]json.RawMessage) { delete(h, event) }) {
			t.Errorf("installed without %s", event)
		}
		if installed(t, func(h map[string]json.RawMessage) {
			h[event] = json.RawMessage(`[{"matcher":"","hooks":[{"type":"command","command":"true # entire hooks devin stop"}]}]`)
		}) {
			t.Errorf("a comment counts as the %s hook", event)
		}
	}
}

func TestUninstallHooks_RemovesTheFileItCreated(t *testing.T) {
	repo := setupHooksTestRepo(t)
	if _, err := New().InstallHooks(false, false); err != nil {
		t.Fatal(err)
	}
	if err := New().UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".devin", HooksFileName)); !os.IsNotExist(err) {
		t.Errorf("hooks file left behind: %v", err)
	}
}

// The sh of macOS prints that a command crashed. Running bash under its own name
// does the same with every version.
func TestHookCommand_SilentWhenEntireCrashes(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == osWindows {
		t.Skip("needs bash")
	}
	bin := t.TempDir()
	for name, script := range map[string]string{
		"sh":     "#!" + bash + "\nexec " + bash + ` "$@"`,
		"entire": "#!" + bash + "\nkill -SEGV $$",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := exec.Command(bash, "-c", hookCommand("stop", false)).CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("hook: %v, output %q", err, out)
	}
}

// Hooks installed before are often committed. They work, and a reinstall
// replaces them.
func TestHooks_EarlierForm(t *testing.T) {
	hooks := map[string]any{}
	for _, h := range lifecycleHooks {
		hooks[h.event] = []any{map[string]any{"matcher": "", "hooks": []any{map[string]string{
			"type": "command", "command": "sh -c 'if command -v entire >/dev/null 2>&1; then entire hooks devin " + h.verb + " >/dev/null 2>&1 || true; fi'",
		}}}}
	}
	earlier, err := json.Marshal(hooks)
	if err != nil {
		t.Fatal(err)
	}
	path := writeHooks(t, string(earlier))
	if !hooksInstalled(t) {
		t.Error("the earlier form does not count as installed")
	}
	if n, err := New().InstallHooks(false, false); err != nil || n != len(lifecycleHooks) {
		t.Fatalf("InstallHooks = %d, %v", n, err)
	}
	if got := readString(t, path); strings.Count(got, "hooks devin") != len(lifecycleHooks) || strings.Count(got, "{ entire") != len(lifecycleHooks) {
		t.Errorf("hooks = %s", got)
	}
	if err := os.WriteFile(path, earlier, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("the hooks file is left: %v", err)
	}
}

// Not run on Windows: this pins the text of the form Entire's CLI uses there.
func TestHookCommand_Windows(t *testing.T) {
	command := hookCommand("stop", true)
	if !strings.HasPrefix(command, `cmd.exe /d /s /c "`) || !strings.Contains(command, `pushd %SystemRoot%& where.exe entire`) || strings.Contains(command, "/dev/null") {
		t.Errorf("hookCommand = %s", command)
	}
	if !isEntireHook(command) {
		t.Error("the installer would not recognize its own Windows hook")
	}
}

func TestInstallHooks_RefusesOldEntire(t *testing.T) {
	for version, ok := range map[string]bool{
		"0.11.5": false, "v0.9.12": false, "0.11.5-nightly.202601010000.abc": false,
		"0.11.6": true, "0.14.1": true, "1.0.0": true, "0.14.2-nightly.202612240615.360fff117": true, "dev": true, "": true,
	} {
		t.Setenv("ENTIRE_CLI_VERSION", version)
		repo := setupHooksTestRepo(t)
		_, err := New().InstallHooks(false, false)
		if (err == nil) != ok {
			t.Errorf("Entire %q: err = %v, want accepted %v", version, err, ok)
		}
		if err != nil && !strings.Contains(err.Error(), "0.11.6") {
			t.Errorf("error does not name the version needed: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(repo, ".devin")); (statErr == nil) != ok {
			t.Errorf("Entire %q: hooks file written: %v, want %v", version, statErr == nil, ok)
		}
	}
}

// Inside the working tree, but git's own.
func TestInstallHooks_RefusesLinksIntoTheGitDirectory(t *testing.T) {
	repo := newRepo(t).repo
	if err := os.Mkdir(filepath.Join(repo, ".devin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".git", "index.lock"), filepath.Join(repo, ".devin", HooksFileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := New().InstallHooks(false, false); err == nil {
		t.Error("InstallHooks followed the link")
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git", "index.lock")); !os.IsNotExist(err) {
		t.Errorf("index.lock was created: %v", err)
	}
}

func TestInstallHooks_RefusesLinksIntoASeparateGitDirectory(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", repo)
	if out, err := exec.Command("git", "init", "-q", "--separate-git-dir", filepath.Join(repo, "store"), repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.Mkdir(filepath.Join(repo, ".devin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "store", "index.lock"), filepath.Join(repo, ".devin", HooksFileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := New().InstallHooks(false, false); err == nil {
		t.Error("InstallHooks followed the link")
	}
}

// Entire's own settings live there, and hooks written into them break it.
func TestInstallHooks_RefusesLinksIntoEntiresDirectory(t *testing.T) {
	repo := newRepo(t).repo
	for _, dir := range []string{".devin", ".entire"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	settings := filepath.Join(repo, ".entire", "settings.local.json")
	if err := os.WriteFile(settings, []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".entire", "settings.local.json"), filepath.Join(repo, ".devin", HooksFileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := New().InstallHooks(false, false); err == nil {
		t.Error("InstallHooks followed the link")
	}
	if got := readString(t, settings); got != `{"enabled":true}` {
		t.Errorf("settings changed: %s", got)
	}
}

// A user's command may call ours, or only mention it.
func TestIsEntireHook_WholeCommandsOnly(t *testing.T) {
	for _, h := range lifecycleHooks {
		for _, windows := range []bool{true, false} {
			if command := hookCommand(h.verb, windows); !isEntireHook(command) {
				t.Errorf("not recognized: %s", command)
			}
		}
	}
	for _, command := range []string{"entire hooks devin stop", `"C:\\Program Files\\entire.exe" hooks devin stop`} {
		if !isEntireHook(command) {
			t.Errorf("not recognized: %s", command)
		}
	}
	for _, command := range []string{
		"./notify.sh; entire hooks devin stop",
		"echo 'entire hooks devin stop' >> log",
		"my-entire hooks devin stop",
		"entire hooks devin stop && ./after.sh",
		"true # entire hooks devin stop",
		"entire hooks claude-code stop",
	} {
		if isEntireHook(command) {
			t.Errorf("taken for Entire's: %s", command)
		}
	}
}

func TestAreHooksInstalled_NeedsEveryHook(t *testing.T) {
	path := writeHooks(t, `{}`)
	for _, h := range lifecycleHooks {
		if _, err := New().InstallHooks(false, false); err != nil {
			t.Fatal(err)
		}
		if !hooksInstalled(t) {
			t.Fatal("AreHooksInstalled = false after install")
		}
		hooks, err := readHooksFile(path)
		if err != nil {
			t.Fatal(err)
		}
		delete(hooks, h.event)
		if err := writeHooksFile(path, hooks); err != nil {
			t.Fatal(err)
		}
		if want := h.verb == HookNamePostToolUse; hooksInstalled(t) != want {
			t.Errorf("AreHooksInstalled = %t without the %s hook", !want, h.event)
		}
	}
}
