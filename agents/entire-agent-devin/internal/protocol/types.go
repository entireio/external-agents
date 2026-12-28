package protocol

import (
	"encoding/json"
	"time"
)

const ProtocolVersion = 1

type DeclaredCapabilities struct {
	Hooks                  bool `json:"hooks"`
	TranscriptAnalyzer     bool `json:"transcript_analyzer"`
	TranscriptPreparer     bool `json:"transcript_preparer"`
	TranscriptFetcher      bool `json:"transcript_fetcher"`
	SessionImporter        bool `json:"session_importer"`
	CloudSessionImporter   bool `json:"cloud_session_importer"`
	TokenCalculator        bool `json:"token_calculator"`
	CompactTranscript      bool `json:"compact_transcript"`
	TextGenerator          bool `json:"text_generator"`
	HookResponseWriter     bool `json:"hook_response_writer"`
	SubagentAwareExtractor bool `json:"subagent_aware_extractor"`
	UsesTerminal           bool `json:"uses_terminal"`
}

type InfoResponse struct {
	ProtocolVersion int                  `json:"protocol_version"`
	Name            string               `json:"name"`
	Type            string               `json:"type"`
	Description     string               `json:"description"`
	IsPreview       bool                 `json:"is_preview"`
	ProtectedDirs   []string             `json:"protected_dirs"`
	ProtectedFiles  []string             `json:"protected_files,omitempty"`
	HookNames       []string             `json:"hook_names"`
	Capabilities    DeclaredCapabilities `json:"capabilities"`
}

type DetectResponse struct {
	Present bool `json:"present"`
}

type SessionIDResponse struct {
	SessionID string `json:"session_id"`
}

type SessionDirResponse struct {
	SessionDir string `json:"session_dir"`
}

type SessionFileResponse struct {
	SessionFile string `json:"session_file"`
}

type ChunkResponse struct {
	Chunks [][]byte `json:"chunks"`
}

type ResumeCommandResponse struct {
	Command string `json:"command"`
}

type HooksInstalledCountResponse struct {
	HooksInstalled int `json:"hooks_installed"`
}

type AreHooksInstalledResponse struct {
	Installed bool `json:"installed"`
}

type TranscriptPositionResponse struct {
	Position int `json:"position"`
}

type ExtractFilesResponse struct {
	Files           []string `json:"files"`
	CurrentPosition int      `json:"current_position"`
}

type ExtractPromptsResponse struct {
	Prompts []string `json:"prompts"`
}

type ExtractSummaryResponse struct {
	Summary    string `json:"summary"`
	HasSummary bool   `json:"has_summary"`
}

type TokenUsageResponse struct {
	InputTokens         int `json:"input_tokens"`
	CacheCreationTokens int `json:"cache_creation_tokens"`
	CacheReadTokens     int `json:"cache_read_tokens"`
	OutputTokens        int `json:"output_tokens"`
	APICallCount        int `json:"api_call_count"`
}

type CompactTranscriptResponse struct {
	Transcript string                       `json:"transcript"`
	Assets     []CompactTranscriptAssetJSON `json:"assets,omitempty"`
}

type CompactTranscriptAssetJSON struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type AgentSessionJSON struct {
	SessionID     string   `json:"session_id"`
	AgentName     string   `json:"agent_name"`
	RepoPath      string   `json:"repo_path"`
	SessionRef    string   `json:"session_ref"`
	StartTime     string   `json:"start_time"`
	NativeData    []byte   `json:"native_data"`
	ModifiedFiles []string `json:"modified_files"`
	NewFiles      []string `json:"new_files"`
	DeletedFiles  []string `json:"deleted_files"`
}

type HookInputJSON struct {
	HookType   string                 `json:"hook_type"`
	SessionID  string                 `json:"session_id"`
	SessionRef string                 `json:"session_ref"`
	Timestamp  string                 `json:"timestamp"`
	UserPrompt string                 `json:"user_prompt,omitempty"`
	ToolName   string                 `json:"tool_name,omitempty"`
	ToolUseID  string                 `json:"tool_use_id,omitempty"`
	ToolInput  json.RawMessage        `json:"tool_input,omitempty"`
	RawData    map[string]interface{} `json:"raw_data,omitempty"`
}

type EventJSON struct {
	Type              int               `json:"type"`
	SessionID         string            `json:"session_id"`
	PreviousSessionID string            `json:"previous_session_id,omitempty"`
	SessionRef        string            `json:"session_ref,omitempty"`
	Prompt            string            `json:"prompt,omitempty"`
	Model             string            `json:"model,omitempty"`
	Timestamp         string            `json:"timestamp,omitempty"`
	ToolUseID         string            `json:"tool_use_id,omitempty"`
	SubagentID        string            `json:"subagent_id,omitempty"`
	ToolInput         json.RawMessage   `json:"tool_input,omitempty"`
	SubagentType      string            `json:"subagent_type,omitempty"`
	TaskDescription   string            `json:"task_description,omitempty"`
	ResponseMessage   string            `json:"response_message,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
}

// ImportSessionsRequest asks for past sessions. SessionIDs names them; when it is
// empty, all sessions used since Since are meant that belong to the repository.
type ImportSessionsRequest struct {
	Since      time.Time `json:"since"`
	SessionIDs []string  `json:"session_ids,omitempty"`
	// OutputDir is an existing directory for the transcripts.
	OutputDir string `json:"output_dir"`
	// Cloud asks for sessions in the agent's cloud instead of on this machine.
	Cloud bool `json:"cloud,omitempty"`
}

type ImportSessionsResponse struct {
	Sessions []ImportedSession `json:"sessions"`
	LeftOut  []LeftOutSession  `json:"left_out"`
	// Available lists cloud sessions that can be imported by name.
	Available []AvailableSession `json:"available,omitempty"`
	// Repository is the one that the agent's cloud was asked for.
	Repository string `json:"repository,omitempty"`
	// People is how many different people wrote in the cloud sessions, at least.
	People int `json:"people,omitempty"`
}

type AvailableSession struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type ImportedSession struct {
	SessionID    string         `json:"session_id"`
	SessionFile  string         `json:"session_file"`
	Turns        []ImportedTurn `json:"turns"`
	TurnsLeftOut int            `json:"turns_left_out"`
}

// ImportedTurn is one turn, in lines of the session file: LineStart is its first,
// counted from 0, and LineEnd the one after its last.
type ImportedTurn struct {
	ID         string             `json:"id"`
	LineStart  int                `json:"line_start"`
	LineEnd    int                `json:"line_end"`
	Prompt     string             `json:"prompt"`
	Model      string             `json:"model,omitempty"`
	CreatedAt  string             `json:"created_at,omitempty"`
	TokenUsage TokenUsageResponse `json:"token_usage"`
}

// LeftOutSession is a session that is not imported. Reason follows the words "the
// session".
type LeftOutSession struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}
