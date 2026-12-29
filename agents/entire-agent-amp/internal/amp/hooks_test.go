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

// TestGeneratedPluginRunsHooksThroughShellTool runs the generated plugin under
// Node with a fake ctx.tools.call and a fake `entire` on PATH, and checks which
// hooks go through the shell tool and which are spawned directly.
func TestGeneratedPluginRunsHooksThroughShellTool(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "spawned")
	for name, content := range map[string]string{
		"package.json": `{"type":"module"}`,
		"entire.ts":    generatePlugin(),
		"bin/entire":   "#!/bin/sh\ncat >/dev/null\necho \"$@\" >> '" + marker + "'\n",
		"driver.mjs": `import { pathToFileURL } from "node:url";
const [pluginPath, result] = process.argv.slice(2);
const { default: plugin } = await import(pathToFileURL(pluginPath).href);
const handlers = {};
plugin({
  on: (name, handler) => { handlers[name] = handler; },
  logger: { log: (...args) => console.log(args.map(String).join(" ")) },
  system: { workspaceRoot: null },
  helpers: { toolCallsInMessages: () => [], filesModifiedByToolCall: () => null, filePathFromURI: (u) => String(u) },
});
const tools = { call: async (_name, input) => {
  console.log("TOOL " + input.command.split(" < ")[0]);
  if (result === "throw") throw new Error("rejected");
  return JSON.parse(result);
} };
const thread = { id: "T-1" };
await handlers["agent.start"]({ id: "M-1", thread, message: "hi" }, { tools });
await handlers["agent.end"]({ id: "M-1", thread, message: "hi", status: "done", messages: [] }, { tools });
`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	hooks := "hooks amp session.start\nhooks amp agent.start\nhooks amp agent.end"
	viaTool := strings.ReplaceAll("entire "+hooks, "\n", "\nentire ")
	for _, tc := range []struct {
		name      string
		result    string
		wantSpawn string
		wantLog   string
	}{
		{"hook succeeded", `{"output":"","exitCode":0}`, "", ""},
		{"hook exited non-zero", `{"output":"boom","exitCode":1}`, "", "entire hook failed agent.end 1"},
		{"shell tool timed out", `{"output":"","exitCode":-1,"stopCode":"stop-timeout"}`, "", "entire hook stopped by the shell tool agent.end stop-timeout"},
		{"entire not on shell PATH", `{"output":"entire: command not found","exitCode":127}`, hooks, ""},
		{"entire not executable", `{"output":"","exitCode":126}`, hooks, ""},
		{"tool call rejected", "throw", hooks, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(marker)
			cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", filepath.Join(dir, "driver.mjs"), filepath.Join(dir, "entire.ts"), tc.result)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("driver failed: %v\n%s", err, out)
			}
			var toolCalls []string
			for _, line := range strings.Split(string(out), "\n") {
				if cmd, ok := strings.CutPrefix(line, "TOOL "); ok {
					toolCalls = append(toolCalls, cmd)
				}
			}
			if got := strings.Join(toolCalls, "\n"); got != viaTool {
				t.Fatalf("shell tool ran %q, want %q\n%s", got, viaTool, out)
			}
			spawned, _ := os.ReadFile(marker)
			if got := strings.TrimSpace(string(spawned)); got != tc.wantSpawn {
				t.Fatalf("spawned entire directly with %q, want %q\n%s", got, tc.wantSpawn, out)
			}
			if !strings.Contains(string(out), tc.wantLog) {
				t.Fatalf("output missing log %q:\n%s", tc.wantLog, out)
			}
		})
	}
}
