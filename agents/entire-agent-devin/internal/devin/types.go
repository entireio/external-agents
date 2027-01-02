package devin

// sessionInfoRaw is the JSON payload of SessionStart/Stop/SessionEnd hooks.
// Devin payloads carry no transcript_path or cwd (verified live, 3000.18.13);
// the transcript location is derived from session_id instead.
type sessionInfoRaw struct {
	SessionID string `json:"session_id"`
	// Source is how the session started (SessionStart only, e.g. "startup").
	Source string `json:"source,omitempty"`
	// Reason is why the session ended (SessionEnd only, e.g. "session_complete").
	Reason string `json:"reason,omitempty"`
}

// userPromptSubmitRaw is the JSON payload of UserPromptSubmit hooks.
type userPromptSubmitRaw struct {
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
	PromptID  string `json:"prompt_id"`
}

// Devin tool names that create or modify files. Devin uses lowercase tool
// names (write/edit), unlike Claude Code's Write/Edit.
const (
	ToolWrite        = "write"
	ToolEdit         = "edit"
	ToolNotebookEdit = "notebook_edit"
)

// isFileModificationTool reports whether a Devin tool name modifies files.
func isFileModificationTool(name string) bool {
	return name == ToolWrite || name == ToolEdit || name == ToolNotebookEdit
}
