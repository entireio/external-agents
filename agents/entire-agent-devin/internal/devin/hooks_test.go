package devin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// liveSessionID is the word-pair session ID captured from a live devin run.
const liveSessionID = "snowy-efraasia"

type hookMatcher struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

// Payloads below are verbatim captures from devin 3000.2.17 (see AGENT.md).

func TestParseHook_SessionStart(t *testing.T) {
	newStore(t, dataDir(t), "cli")
	repo := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", repo)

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
	want := filepath.Join(repo, ".entire", "tmp", "devin", liveSessionID+".jsonl")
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
	if count != 4 {
		t.Errorf("count = %d, want 4", count)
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

	if !a.AreHooksInstalled() {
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

	if a.AreHooksInstalled() {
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
	if count != 4 {
		t.Errorf("force install count = %d, want 4", count)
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

func TestAreHooksInstalled_NoFile(t *testing.T) {
	setupHooksTestRepo(t)
	if New().AreHooksInstalled() {
		t.Error("AreHooksInstalled = true with no hooks file")
	}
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
		if n, err := New().InstallHooks(false, false); err != nil || n != 4 {
			t.Fatalf("InstallHooks = %d, %v, want 4 changed", n, err)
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
	if a.AreHooksInstalled() {
		t.Error("the user's own entire commands are not this agent's hooks")
	}
	if _, err := a.InstallHooks(false, true); err != nil {
		t.Fatal(err)
	}
	if !a.AreHooksInstalled() {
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
		if got := readString(t, path); got != content {
			t.Errorf("%s became %s", content, got)
		}
	}
}

func TestInstallHooks_NullFile(t *testing.T) {
	writeHooks(t, `null`)
	if n, err := New().InstallHooks(false, false); err != nil || n != 4 {
		t.Errorf("InstallHooks = %d, %v", n, err)
	}
}

func TestInstallHooks_KeepsModeAndSymlink(t *testing.T) {
	path := writeHooks(t, `{}`)
	target := filepath.Join(t.TempDir(), "shared.json")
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
	if !New().AreHooksInstalled() {
		t.Error("hooks not installed")
	}
}

func TestWriteHooksFile_CreatesTargetOfDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.json")
	path := filepath.Join(dir, "hooks.v1.json")
	if err := os.Symlink("shared.json", path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := writeHooksFile(path, map[string]json.RawMessage{"Stop": json.RawMessage(`[]`)}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink was replaced: %v, %v", info, err)
	}
	if data, err := os.ReadFile(target); err != nil || !strings.Contains(string(data), "Stop") {
		t.Errorf("target = %q, %v", data, err)
	}
}

func TestAreHooksInstalled_NeedsEveryHook(t *testing.T) {
	path := writeHooks(t, `{}`)
	for _, h := range lifecycleHooks {
		if _, err := New().InstallHooks(false, false); err != nil {
			t.Fatal(err)
		}
		if !New().AreHooksInstalled() {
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
		if New().AreHooksInstalled() {
			t.Errorf("AreHooksInstalled = true without the %s hook", h.event)
		}
	}
}

// Devin also runs Claude Code's hooks, and Entire's plugin adds its own, so one
// prompt can be reported several times at once.
func TestParseHook_PromptReportedTwiceCountsOnce(t *testing.T) {
	t.Setenv("ENTIRE_REPO_ROOT", t.TempDir())
	newStore(t, dataDir(t), "cli")
	turns := func(promptID string) int32 {
		var n atomic.Int32
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				event, err := New().ParseHook(HookNameUserPromptSubmit, fmt.Appendf(nil, `{"session_id":"s1","prompt":"same text","prompt_id":%q}`, promptID))
				if err != nil {
					t.Error(err)
				}
				if event != nil {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		return n.Load()
	}
	for _, promptID := range []string{"p1", "p2"} {
		if n := turns(promptID); n != 1 {
			t.Errorf("%s started %d turns", promptID, n)
		}
	}
	if n := turns(""); n != 4 {
		t.Errorf("without an ID, %d of 4 prompts were reported", n)
	}
	if _, err := New().ParseHook(HookNameSessionEnd, []byte(`{"session_id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	if left, err := filepath.Glob(reportedPrompt("s1", "*")); err != nil || len(left) != 0 {
		t.Errorf("left after the session: %v, %v", left, err)
	}
}
