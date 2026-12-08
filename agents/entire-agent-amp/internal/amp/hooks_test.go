package amp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/external-agents/agents/entire-agent-amp/internal/protocol"
)

func TestInfo(t *testing.T) {
	agent := New()
	info := agent.Info()
	if info.ProtocolVersion != protocol.ProtocolVersion {
		t.Fatalf("ProtocolVersion = %d, want %d", info.ProtocolVersion, protocol.ProtocolVersion)
	}
	if info.Name != "amp" {
		t.Fatalf("Name = %q, want amp", info.Name)
	}
	if !info.Capabilities.Hooks || !info.Capabilities.TranscriptAnalyzer || !info.Capabilities.CompactTranscript {
		t.Fatalf("unexpected capabilities: %+v", info.Capabilities)
	}
	if !info.Capabilities.TranscriptPreparer {
		t.Fatalf("expected transcript_preparer capability")
	}
	if !info.Capabilities.TokenCalculator {
		t.Fatalf("expected token_calculator capability")
	}
}

func TestParseHookSessionStart(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	runner := &fakeCommandRunner{}
	agent := &Agent{CommandRunner: runner}
	event, err := agent.ParseHook("session.start", []byte(`{"type":"session.start","thread_id":"T-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.Type != 1 || event.SessionID != "T-123" {
		t.Fatalf("event = %+v", event)
	}
	if event.Model != "claude" {
		t.Fatalf("Model = %q, want claude", event.Model)
	}
	assertExportedThread(t, runner, root)
}

func TestParseHookAgentStartFallbackExports(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	runner := &fakeCommandRunner{}
	agent := &Agent{CommandRunner: runner}
	event, err := agent.ParseHook("agent.start", []byte(`{"type":"agent.start","thread_id":"T-123","message":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.Type != 2 || event.Prompt != "hello" {
		t.Fatalf("event = %+v", event)
	}
	if event.Model != "claude" {
		t.Fatalf("Model = %q, want claude", event.Model)
	}
	assertExportedThread(t, runner, root)
}

func TestParseHookAgentStartSkipsExportWhenPrepared(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	path := filepath.Join(root, ".entire", "tmp", "amp", "T-123.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(testPreparedTranscriptJSONL), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeCommandRunner{}
	agent := &Agent{CommandRunner: runner}
	event, err := agent.ParseHook("agent.start", []byte(`{"type":"agent.start","thread_id":"T-123","message":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.Model != "claude" || event.Prompt != "hello" {
		t.Fatalf("event = %+v", event)
	}
	if runner.threadID != "" {
		t.Fatalf("expected no export, got threadID = %q", runner.threadID)
	}
}

func TestParseHookAgentEndWritesTranscript(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	runner := &fakeCommandRunner{}
	agent := &Agent{CommandRunner: runner}
	payload := `{"type":"agent.end","thread_id":"T-123","status":"done","messages":[{"role":"assistant","id":"a1","content":[{"type":"text","text":"done"}]}],"modified_files":["hello.txt"]}`
	event, err := agent.ParseHook("agent.end", []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.Type != 3 || event.SessionID != "T-123" || event.SessionRef == "" {
		t.Fatalf("event = %+v", event)
	}
	if event.Model != "claude" {
		t.Fatalf("Model = %q, want claude", event.Model)
	}
	assertExportedThread(t, runner, root)
}

func TestParseHookUsesSessionRefExportedThreadModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	path := filepath.Join(root, ".entire", "tmp", "amp", "T-123.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(testPreparedTranscriptJSONL), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeCommandRunner{}
	agent := &Agent{CommandRunner: runner}
	event, err := agent.ParseHook("session.start", []byte(`{"type":"session.start","thread_id":"T-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.Model != "claude" {
		t.Fatalf("event = %+v", event)
	}
	if runner.threadID != "T-123" {
		t.Fatalf("export threadID = %q, want T-123", runner.threadID)
	}
}

func assertExportedThread(t *testing.T, runner *fakeCommandRunner, root string) {
	t.Helper()
	if runner.threadID != "T-123" {
		t.Fatalf("threadID = %q, want T-123", runner.threadID)
	}
	wantPath := filepath.Join(root, ".entire", "tmp", "amp", "T-123.jsonl")
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	// The native single-JSON export must never reach disk: Entire scopes this
	// file by line offset, so it is stored as one message per line.
	if string(data) != testPreparedTranscriptJSONL {
		t.Fatalf("exported data = %s", data)
	}
}

func TestGeneratePlugin(t *testing.T) {
	plugin := generatePlugin()
	for _, snippet := range []string{
		`PluginAPI`,
		`from "@ampcode/plugin"`,
		`amp.on("agent.start"`,
		`amp.on("agent.end"`,
		`["hooks", "amp", hookName]`,
		`toolCallsInMessages`,
		`amp.logger.log`,
		`maxBuffer: Infinity`,
		// Hooks run through the thread's shell tool so Entire records the
		// process that runs the agent's git commits as the session owner.
		`tools.call("shell_command"`,
		`"entire hooks amp " + hookName`,
		`}, ctx.tools);`,
	} {
		if !strings.Contains(plugin, snippet) {
			t.Fatalf("plugin missing %q\n%s", snippet, plugin)
		}
	}
}

func TestInstallAndUninstallHooks(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", root)
	agent := New()
	if agent.AreHooksInstalled() {
		t.Fatal("hooks should not be installed")
	}
	count, err := agent.InstallHooks(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("count = %d, want 3", count)
	}
	if !agent.AreHooksInstalled() {
		t.Fatal("hooks should be installed")
	}
	count, err = agent.InstallHooks(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("idempotent count = %d, want 0", count)
	}
	if err := agent.UninstallHooks(); err != nil {
		t.Fatal(err)
	}
	if agent.AreHooksInstalled() {
		t.Fatal("hooks should not be installed")
	}
}

func TestTranscriptPathUsesSafePathSessionID(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("ENTIRE_REPO_ROOT", repo)
	const sessionID = "T/foo:bar"
	want := filepath.Join(repo, ".entire", "tmp", transcriptSubdir, safePathSessionID(sessionID)+".jsonl")

	if got := transcriptPath(sessionID); got != want {
		t.Fatalf("transcriptPath(%q) = %q, want %q", sessionID, got, want)
	}
}

// TestGeneratedPluginShellToolFallback runs the generated plugin's agent.end
// handler under Node against a fake ctx.tools.call and a fake `entire` on PATH,
// and checks when the plugin falls back to spawning `entire` directly.
func TestGeneratedPluginShellToolFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(node, "--experimental-strip-types", "-e", "").CombinedOutput(); err != nil {
		t.Skipf("node cannot strip TypeScript types: %s", out)
	}

	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"type":"module"}`, 0o600)
	write("entire.ts", generatePlugin(), 0o600)
	write("driver.mjs", `import { pathToFileURL } from "node:url";
const [pluginPath, mode] = process.argv.slice(2);
const { default: plugin } = await import(pathToFileURL(pluginPath).href);
const handlers = {};
const logs = [];
plugin({
  on: (name, handler) => { handlers[name] = handler; },
  logger: { log: (...args) => logs.push(args.map(String).join(" ")) },
  system: { workspaceRoot: null },
  helpers: { toolCallsInMessages: () => [], filesModifiedByToolCall: () => null, filePathFromURI: (u) => String(u) },
});
const tools = { call: async () => { if (mode === "throw") throw new Error("rejected"); return JSON.parse(mode); } };
await handlers["agent.end"]({ id: "M-1", thread: { id: "T-1" }, message: "hi", status: "done", messages: [] }, { tools });
console.log(JSON.stringify(logs));
`, 0o600)
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "spawned")
	if err := os.WriteFile(filepath.Join(binDir, "entire"), []byte("#!/bin/sh\ncat >/dev/null\necho \"$@\" >> '"+marker+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		result    string
		wantSpawn bool
		wantLog   string
	}{
		{"hook succeeded", `{"output":"","exitCode":0}`, false, ""},
		{"hook exited non-zero", `{"output":"boom","exitCode":1}`, false, "entire hook failed agent.end 1"},
		{"shell tool timed out", `{"output":"","exitCode":-1,"stopCode":"stop-timeout"}`, false, "entire hook stopped by the shell tool agent.end stop-timeout"},
		{"entire not on shell PATH", `{"output":"entire: command not found","exitCode":127}`, true, "shell tool could not run entire"},
		{"entire not executable", `{"output":"","exitCode":126}`, true, "shell tool could not run entire"},
		{"tool call rejected", "throw", true, "entire hook via shell tool failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(marker)
			cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", filepath.Join(dir, "driver.mjs"), filepath.Join(dir, "entire.ts"), tc.result)
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("driver failed: %v\n%s", err, out)
			}
			spawned, _ := os.ReadFile(marker)
			if got := len(spawned) > 0; got != tc.wantSpawn {
				t.Fatalf("direct spawn = %v, want %v (spawned %q)\nlogs: %s", got, tc.wantSpawn, spawned, out)
			}
			if tc.wantSpawn && strings.TrimSpace(string(spawned)) != "hooks amp agent.end" {
				t.Fatalf("spawned entire with %q", spawned)
			}
			if !strings.Contains(string(out), tc.wantLog) {
				t.Fatalf("logs missing %q: %s", tc.wantLog, out)
			}
		})
	}
}
