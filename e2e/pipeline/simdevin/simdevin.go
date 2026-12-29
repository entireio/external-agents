// Package simdevin is a stand-in for the Devin CLI: it writes the same session
// store and fires the same hooks, without a login or a model.
//
// It is SIMULATED. The store layout and hook payloads follow what
// agents/entire-agent-devin/AGENT.md records for Devin CLI 3000.18.13; anything
// built on that is only as true as those notes. Passing here proves the path
// from a Devin-shaped session to an Entire checkpoint, never that a real Devin
// behaves this way.
package simdevin

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Session is one simulated Devin conversation in Repo.
type Session struct {
	ID   string
	Repo string
	Env  []string // environment of the hook processes
	// DataHome holds devin/<Store>/sessions.db. Empty means there is no local
	// store, which is what the plan expects of cloud sessions.
	DataHome string
	Store    string // "cli" (default) or "cli-next"
	Model    string
	// HookLog collects every hook run, so a test can tell a hook that failed
	// from one that never fired.
	HookLog []HookRun
	// Deliver says how often to run the hooks of an event: 0 loses it, 2
	// repeats it. Nil means once.
	Deliver func(event string) int
	// CallID is given to every tool call. Empty means that each gets its own.
	CallID string
	// Shell runs the hooks. Empty means sh.
	Shell string
	// Stored turns a prompt as typed, which hooks receive, into the text kept in
	// the store. Nil means they are the same.
	Stored func(prompt string) string
	// AtOnce runs the copies that Deliver asks for at the same moment.
	AtOnce bool
	mu     sync.Mutex
	// Unlinked leaves out the link from a compaction summary to the messages it
	// was made from.
	Unlinked bool
	// ClaudeFirst runs Claude Code's hooks before Devin's own.
	ClaudeFirst bool
	// PluginHooks is the hooks file of an installed Devin plugin, if any.
	PluginHooks string

	messages []map[string]any
	turn     int
	nextID   int
	lastNode int64
	// summaryOf is set until the summary just made is stored.
	summaryOf any
}

// HookRun is one executed hook command.
type HookRun struct {
	Event  string
	Source string // the file that declared it
	Output string
	Err    error
}

// Start fires SessionStart. source is "startup" or "resume".
func (s *Session) Start(source string) error {
	if len(s.messages) == 0 {
		s.add("system", "SIM-SYSTEM-PROMPT", nil)
	}
	if err := s.save(); err != nil {
		return err
	}
	return s.fire("SessionStart", map[string]any{"source": source})
}

// Prompt begins a turn.
func (s *Session) Prompt(text string) error {
	s.turn++
	stored := text
	if s.Stored != nil {
		stored = s.Stored(text)
	}
	s.add("user", stored, map[string]any{"is_user_input": true})
	if err := s.save(); err != nil {
		return err
	}
	return s.fire("UserPromptSubmit", map[string]any{"prompt": text, "source": "user"})
}

// Write edits a file the way Devin's write tool does and records the call.
func (s *Session) Write(path, content string) error {
	abs := filepath.Join(s.Repo, path)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return s.tool("write", map[string]any{"file_path": abs, "content": content},
		func() (string, error) {
			return "wrote " + path, os.WriteFile(abs, []byte(content), 0o644)
		},
		map[string]any{"chisel/file_operations": []map[string]any{{"file_path": abs}}})
}

// Exec runs a shell command as Devin's exec tool would and records its output.
func (s *Session) Exec(command string) error {
	return s.tool("exec", map[string]any{"command": command}, func() (string, error) {
		cmd := exec.Command("sh", "-c", command)
		cmd.Dir, cmd.Env = s.Repo, s.Env
		out, err := cmd.CombinedOutput()
		if err != nil {
			return string(out), fmt.Errorf("%s: %w\n%s", command, err, out)
		}
		return string(out), nil
	}, nil)
}

// ToolOutput records a tool call with the given output without running anything.
func (s *Session) ToolOutput(name, output string) error {
	return s.tool(name, map[string]any{}, func() (string, error) { return output, nil }, nil)
}

// Reply records the agent's answer without ending the turn.
func (s *Session) Reply(text string) error {
	s.assistant(text, nil)
	return s.save()
}

// Note records an answer without saving, for building long sessions quickly.
func (s *Session) Note(text string) error {
	s.assistant(text, nil)
	return nil
}

// Stop ends the turn.
func (s *Session) Stop() error {
	last := ""
	for _, m := range s.messages {
		if m["role"] == "assistant" {
			last, _ = m["content"].(string)
		}
	}
	return s.fire("Stop", map[string]any{"stop_hook_active": false, "last_assistant_message": last})
}

// End fires SessionEnd. Devin's docs say cloud sessions never do.
func (s *Session) End() error {
	return s.fire("SessionEnd", map[string]any{"reason": "other"})
}

// Compact replaces the conversation so far with a summary, as a new chain.
func (s *Session) Compact(summary string) error {
	s.messages = s.messages[:1]
	if !s.Unlinked {
		s.summaryOf = fmt.Sprintf(`{"summarized_from":%d}`, s.lastNode)
	}
	s.add("user", summary, map[string]any{"is_user_input": false})
	if err := s.save(); err != nil {
		return err
	}
	return s.fire("PostCompaction", map[string]any{"summary": summary})
}

func (s *Session) tool(name string, args map[string]any, run func() (string, error), extensions map[string]any) error {
	callID := cmp.Or(s.CallID, fmt.Sprintf("call-%s-%d", s.ID, s.nextID))
	s.assistant("", []map[string]any{{"id": callID, "name": name, "arguments": args}})
	if err := s.save(); err != nil {
		return err
	}
	hook := map[string]any{"tool_name": name, "tool_input": args}
	if err := s.fire("PreToolUse", hook); err != nil {
		return err
	}
	output, runErr := run()
	if extensions == nil {
		extensions = map[string]any{}
	}
	extensions["chisel/tool_result_meta"] = map[string]any{"success": runErr == nil}
	s.add("tool", output, map[string]any{"extensions": extensions})
	s.messages[len(s.messages)-1]["tool_call_id"] = callID
	if err := s.save(); err != nil {
		return err
	}
	hook["tool_response"] = map[string]any{"success": runErr == nil, "output": output}
	return errors.Join(runErr, s.fire("PostToolUse", hook))
}

func (s *Session) assistant(text string, calls []map[string]any) {
	s.add("assistant", text, map[string]any{
		"generation_model": s.Model,
		"metrics": map[string]any{
			"input_tokens": 100, "output_tokens": 10, "cache_read_tokens": 1000, "cache_creation_tokens": 5,
		},
	})
	if calls != nil {
		s.messages[len(s.messages)-1]["tool_calls"] = calls
	}
}

func (s *Session) add(role, content string, metadata map[string]any) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["created_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	s.messages = append(s.messages, map[string]any{
		"message_id": fmt.Sprintf("%s-msg-%d", s.ID, s.nextID),
		"role":       role, "content": content, "metadata": metadata,
	})
	s.nextID++
}

// StorePath is the session database, or "" when the session has none.
func (s *Session) StorePath() string {
	if s.DataHome == "" {
		return ""
	}
	store := s.Store
	if store == "" {
		store = "cli"
	}
	return filepath.Join(s.DataHome, "devin", store, "sessions.db")
}

func (s *Session) save() error {
	path := s.StorePath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA busy_timeout=5000`,
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY, main_chain_id INTEGER, working_directory TEXT)`,
		`CREATE TABLE IF NOT EXISTS message_nodes (
			row_id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, node_id INTEGER NOT NULL,
			parent_node_id INTEGER, chat_message TEXT NOT NULL, created_at INTEGER NOT NULL, metadata TEXT,
			UNIQUE(session_id, node_id))`,
	} {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Devin re-inserts the conversation under new node IDs and leaves the old rows
	// off the main chain, so do the same: an agent that keys on node_id, or reads
	// every row, must not pass.
	var base int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(node_id), -1) + 1 FROM message_nodes WHERE session_id = ?`, s.ID).Scan(&base); err != nil {
		return err
	}
	for i, m := range s.messages {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		var parent any
		if i > 0 {
			parent = base + int64(i) - 1
		}
		var metadata any
		if i == 1 { // the summary follows the system message
			metadata, s.summaryOf = s.summaryOf, nil
		}
		if _, err := tx.Exec(`INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES (?, ?, ?, ?, ?, ?)`,
			s.ID, base+int64(i), parent, string(raw), time.Now().Unix(), metadata); err != nil {
			return err
		}
	}
	s.lastNode = base + int64(len(s.messages)) - 1
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions VALUES (?, ?, ?)`, s.ID, base+int64(len(s.messages))-1, s.Repo); err != nil {
		return err
	}
	return tx.Commit()
}

type matcher struct {
	Hooks []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

// fire runs every command declared for event. Like Devin, it reads Claude Code's
// project settings as well as its own file, and a failing hook does not stop the
// session: it is only recorded in HookLog.
func (s *Session) fire(event string, fields map[string]any) error {
	payload := map[string]any{"hook_event_name": event, "session_id": s.ID}
	if s.turn > 0 {
		payload["prompt_id"] = fmt.Sprintf("%s-prompt-%d", s.ID, s.turn)
	}
	for k, v := range fields {
		payload[k] = v
	}
	stdin, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	times := 1
	if s.Deliver != nil {
		times = s.Deliver(event)
	}
	if s.AtOnce {
		errs := make([]error, times)
		var wg sync.WaitGroup
		for i := range times {
			wg.Go(func() { errs[i] = s.runHooks(event, stdin) })
		}
		wg.Wait()
		return errors.Join(errs...)
	}
	for range times {
		if err := s.runHooks(event, stdin); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) runHooks(event string, stdin []byte) error {
	own := map[string][]matcher{}
	if err := readJSON(filepath.Join(s.Repo, ".devin", "hooks.v1.json"), &own); err != nil {
		return err
	}
	var claude struct {
		Hooks map[string][]matcher `json:"hooks"`
	}
	if err := readJSON(filepath.Join(s.Repo, ".claude", "settings.json"), &claude); err != nil {
		return err
	}
	var plugin struct {
		Hooks map[string][]matcher `json:"hooks"`
	}
	if s.PluginHooks != "" {
		if err := readJSON(s.PluginHooks, &plugin); err != nil {
			return err
		}
	}
	type source struct {
		name  string
		hooks map[string][]matcher
	}
	sources := []source{{"devin", own}, {"claude", claude.Hooks}, {"plugin", plugin.Hooks}}
	if s.ClaudeFirst {
		slices.Reverse(sources)
	}
	for _, src := range sources {
		for _, m := range src.hooks[event] {
			for _, h := range m.Hooks {
				cmd := exec.Command(cmp.Or(s.Shell, "sh"), "-c", h.Command)
				cmd.Dir = s.Repo
				cmd.Env = append(append([]string{}, s.Env...), "DEVIN_PROJECT_DIR="+s.Repo, "CLAUDE_PROJECT_DIR="+s.Repo)
				cmd.Stdin = bytes.NewReader(stdin)
				out, err := cmd.CombinedOutput()
				s.mu.Lock()
				s.HookLog = append(s.HookLog, HookRun{Event: event, Source: src.name, Output: string(out), Err: err})
				s.mu.Unlock()
			}
		}
	}
	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
