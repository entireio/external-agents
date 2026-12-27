package devin

// hookPayload is the part of a hook's JSON payload this agent uses. Devin sends
// no transcript_path or cwd (verified live, 3000.18.13).
type hookPayload struct {
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"` // UserPromptSubmit only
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
