//go:build e2e

// Package pipeline drives simulated agent sessions through the real Entire CLI
// and checks what ends up inside the committed checkpoint. See README.md.
package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/external-agents/e2e/pipeline/simdevin"
)

// binDir holds the agent under test, next to a link to the Entire CLI.
var binDir string

// agentDir is the agent's source. E2E_DEVIN_AGENT_DIR lets pipeline/prove build a
// deliberately broken copy.
var agentDir = filepath.Join("..", "..", "agents", "entire-agent-devin")

// exe is the ending of a program's file name.
var exe = map[bool]string{true: ".exe"}[runtime.GOOS == "windows"]

// link makes a program available under another path. Links need extra rights on
// Windows, so it is copied there.
func link(from, to string) error {
	if runtime.GOOS != "windows" {
		return os.Symlink(from, to)
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o755)
}

// systemPath is a PATH with git and sh, and without plugins of the Entire CLI.
func systemPath() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("PATH")
	}
	return "/usr/bin:/bin"
}

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	entire := os.Getenv("E2E_ENTIRE_BIN")
	if entire == "" {
		p, err := exec.LookPath("entire")
		if err != nil {
			fmt.Fprintln(os.Stderr, "the real Entire CLI is required: put entire on PATH or set E2E_ENTIRE_BIN")
			return 1
		}
		entire = p
	}
	if dir := os.Getenv("E2E_DEVIN_AGENT_DIR"); dir != "" {
		agentDir = dir
	}
	var err error
	if binDir, err = os.MkdirTemp("", "entire-pipeline-"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(binDir)
	if err := link(entire, filepath.Join(binDir, "entire"+exe)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	build := exec.Command("go", "build", "-o", filepath.Join(binDir, "entire-agent-devin"+exe), "./cmd/entire-agent-devin")
	build.Dir = agentDir
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build entire-agent-devin: %v\n%s", err, out)
		return 1
	}
	version, err := exec.Command(entire, "version").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "entire version: %v\n", err)
		return 1
	}
	fmt.Printf("Entire CLI under test: %s\n", strings.TrimSpace(string(version)))
	return m.Run()
}

type world struct {
	t       *testing.T
	root    string
	repo    string
	env     []string
	noStore bool // its sessions have no local store, as in the cloud
}

// newWorld makes a repository with Entire enabled for Devin. Nothing is taken
// from the environment except where to find git and sh: a developer's own agent
// session, login or git config would otherwise decide the outcome.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := newBareWorld(t)
	w.entire("enable", "--agent", "devin", "--telemetry=false")
	w.enableExternalAgents()
	return w
}

func newBareWorld(t *testing.T) *world {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The space is deliberate: hooks and paths must survive it.
	w := &world{t: t, root: root, repo: filepath.Join(root, "my repo")}
	home := filepath.Join(root, "home")
	for _, d := range []string{home, w.repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + os.TempDir(),
		"LANG=C.UTF-8",
		"XDG_DATA_HOME=" + w.dataHome(),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"ENTIRE_CONFIG_DIR=" + filepath.Join(home, "entire-config"),
		"ENTIRE_DATA_DIR=" + filepath.Join(home, "entire-data"),
		"ENTIRE_TOKEN_STORE=file",
		"ENTIRE_TOKEN_STORE_PATH=" + filepath.Join(home, "tokens.json"),
		"ENTIRE_TEST_AUTH_STORE_FILE=" + filepath.Join(home, "auth.json"),
		"ENTIRE_TEST_TTY=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
	if runtime.GOOS == "windows" {
		w.env = append(w.env, "USERPROFILE="+home, "APPDATA="+w.dataHome(),
			"LOCALAPPDATA="+filepath.Join(home, "local"), "TEMP="+os.TempDir(), "TMP="+os.TempDir())
		for _, name := range []string{"SYSTEMROOT", "COMSPEC", "PATHEXT"} { // Programs don't start without these.
			w.env = append(w.env, name+"="+os.Getenv(name))
		}
	}
	w.git("init", "-q", "-b", "main")
	w.git("config", "user.name", "Pipeline")
	w.git("config", "user.email", "pipeline@test.local")
	w.git("commit", "-q", "--allow-empty", "-m", "initial commit")
	return w
}

func (w *world) dataHome() string { return filepath.Join(w.root, "data home") }

// enableExternalAgents turns on the setting the CLI honours only from the
// untracked local file.
func (w *world) enableExternalAgents() {
	w.t.Helper()
	path := filepath.Join(w.repo, ".entire", "settings.local.json")
	settings := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			w.t.Fatal(err)
		}
	}
	settings["external_agents"] = true
	data, err := json.Marshal(settings)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) session(id string) *simdevin.Session {
	return &simdevin.Session{ID: id, Repo: w.repo, Env: w.env, DataHome: w.dataHome(), Model: "sim-model"}
}

func (w *world) try(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, w.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (w *world) git(args ...string) string {
	w.t.Helper()
	out, err := w.try(w.repo, "git", args...)
	if err != nil {
		w.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func (w *world) entire(args ...string) string {
	w.t.Helper()
	out, err := w.try(w.repo, filepath.Join(binDir, "entire"), args...)
	if err != nil {
		w.t.Fatalf("entire %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (w *world) commit(message string) checkpoint {
	w.t.Helper()
	w.git("add", "-A")
	w.git("commit", "-q", "-m", message)
	return w.checkpointOf("HEAD")
}

type sessionMeta struct {
	SessionID    string   `json:"session_id"`
	Agent        string   `json:"agent"`
	Model        string   `json:"model"`
	FilesTouched []string `json:"files_touched"`
	TokenUsage   struct {
		Input     int `json:"input_tokens"`
		Output    int `json:"output_tokens"`
		CacheRead int `json:"cache_read_tokens"`
		Calls     int `json:"api_call_count"`
	} `json:"token_usage"`
	TranscriptStart        int  `json:"checkpoint_transcript_start"`
	CompactTranscriptStart *int `json:"compact_transcript_start"`
}

// captured is one session as stored in a checkpoint.
type captured struct {
	Meta    sessionMeta
	RawMeta string
	Full    string // full.jsonl, every chunk
	Compact string // transcript.jsonl
	Prompts string // prompt.txt
}

type checkpoint struct {
	noStore  bool
	ID       string
	Ref      string
	Sessions map[string]captured
}

// checkpointOf reads the checkpoint a commit links to straight from git, so a
// display bug in the CLI cannot hide a storage bug or the other way round.
func (w *world) checkpointOf(rev string) checkpoint {
	w.t.Helper()
	id := w.trailer(rev)
	if id == "" {
		w.t.Fatalf("%s has no Entire-Checkpoint trailer:\n%s\n%s", rev, w.git("log", "-1", rev), w.logs())
	}
	cp := checkpoint{noStore: w.noStore, ID: id, Ref: "refs/entire/checkpoints/" + id[len(id)-2:] + "/" + id, Sessions: map[string]captured{}}
	for _, line := range strings.Split(w.git("ls-tree", "-r", "--name-only", cp.Ref), "\n") {
		dir, name := filepath.Split(line)
		if dir == "" || name != "metadata.json" {
			continue
		}
		c := captured{RawMeta: w.git("show", cp.Ref+":"+line)}
		if err := json.Unmarshal([]byte(c.RawMeta), &c.Meta); err != nil {
			w.t.Fatalf("%s: %v", line, err)
		}
		for _, f := range strings.Split(w.git("ls-tree", "--name-only", cp.Ref, dir), "\n") {
			switch base := filepath.Base(f); {
			case strings.HasPrefix(base, "full.jsonl"):
				c.Full += w.git("show", cp.Ref+":"+f) + "\n"
			case base == "transcript.jsonl":
				c.Compact = w.git("show", cp.Ref+":"+f)
			case base == "prompt.txt":
				c.Prompts = w.git("show", cp.Ref+":"+f)
			}
		}
		cp.Sessions[c.Meta.SessionID] = c
	}
	return cp
}

func (w *world) trailer(rev string) string {
	w.t.Helper()
	return w.git("log", "-1", "--format=%(trailers:key=Entire-Checkpoint,valueonly)", rev)
}

func (cp checkpoint) session(t *testing.T, id string) captured {
	t.Helper()
	c, ok := cp.Sessions[id]
	if !ok {
		t.Fatalf("checkpoint %s has no session %q, only %v", cp.ID, id, cp.Sessions)
	}
	// The agent falls back to what hooks report, which holds prompts and replies
	// too. A test with a store must not pass that way.
	if !cp.noStore && strings.Contains(c.Full, "recorded from Devin's hooks") {
		t.Errorf("Devin's store has session %q, but it was not read:\n%s", id, clip(c.Compact))
	}
	return c
}

// logs returns the CLI's own log, which is where swallowed hook errors go.
func (w *world) logs() string {
	var b bytes.Buffer
	files, _ := filepath.Glob(filepath.Join(w.repo, ".entire", "logs", "*"))
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil {
			b.Write(data)
		}
	}
	return b.String()
}

// scoped is the part of the compact transcript this checkpoint added.
func (c captured) scoped(t *testing.T) string {
	t.Helper()
	if c.Meta.CompactTranscriptStart == nil {
		t.Fatalf("no compact_transcript_start; compact transcript is %d bytes\n%s", len(c.Compact), c.RawMeta)
	}
	lines := strings.Split(c.Compact, "\n")
	if *c.Meta.CompactTranscriptStart > len(lines) {
		t.Fatalf("compact_transcript_start %d is past the %d lines", *c.Meta.CompactTranscriptStart, len(lines))
	}
	return strings.Join(lines[*c.Meta.CompactTranscriptStart:], "\n")
}

func wantIn(t *testing.T, where, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("%s does not contain %q:\n%s", where, s, clip(got))
		}
	}
}

func wantNotIn(t *testing.T, where, got string, banned ...string) {
	t.Helper()
	for _, s := range banned {
		if strings.Contains(got, s) {
			t.Errorf("%s must not contain %q:\n%s", where, s, clip(got))
		}
	}
}

func clip(s string) string {
	if len(s) > 4000 {
		return s[:4000] + "... (cut)"
	}
	return s
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
