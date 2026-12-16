package model

import "time"

// AgentType identifies which coding agent produced a session.
type AgentType string

const (
	AgentCodex         AgentType = "codex"
	AgentCursorAgent   AgentType = "cursor-agent"
	AgentCursorIDE     AgentType = "cursor-ide"
	AgentClaude        AgentType = "claude"
	AgentAntigravity   AgentType = "antigravity"
	AgentGemini        AgentType = "gemini"
	AgentCopilot       AgentType = "copilot"
	AgentVSCodeCopilot AgentType = "vscode-copilot"
	AgentOpenCode      AgentType = "opencode"
	AgentCline         AgentType = "cline"
	AgentAider         AgentType = "aider"
)

// AllAgents lists every supported coding agent in canonical order.
var AllAgents = []AgentType{
	AgentCodex,
	AgentCursorAgent,
	AgentCursorIDE,
	AgentClaude,
	AgentAntigravity,
	AgentGemini,
	AgentCopilot,
	AgentVSCodeCopilot,
	AgentOpenCode,
	AgentCline,
	AgentAider,
}

// ToolCall represents an agent tool invocation.
type ToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	InputJSON string `json:"input_json,omitempty"`
}

// ToolResult represents a tool execution output linked to a ToolCall.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	Content    string `json:"content,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
}

// TokenUsage tracks token counters when available in session logs.
type TokenUsage struct {
	InputTokens       int64 `json:"input_tokens,omitempty"`
	OutputTokens      int64 `json:"output_tokens,omitempty"`
	CachedInputTokens int64 `json:"cached_input_tokens,omitempty"`
	TotalTokens       int64 `json:"total_tokens,omitempty"`
}

// Add accumulates non-zero token counts from other into u.
func (u *TokenUsage) Add(other TokenUsage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CachedInputTokens += other.CachedInputTokens
	if other.TotalTokens > 0 {
		u.TotalTokens += other.TotalTokens
	} else {
		u.TotalTokens += other.InputTokens + other.OutputTokens
	}
}

// Message is one normalized turn or event in a session transcript.
type Message struct {
	Ordinal     int          `json:"ordinal"`
	Role        string       `json:"role"` // "user", "assistant", "system"
	Content     string       `json:"content,omitempty"`
	Thinking    string       `json:"thinking,omitempty"`
	Timestamp   time.Time    `json:"timestamp,omitzero"`
	Model       string       `json:"model,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
	Usage       *TokenUsage  `json:"usage,omitempty"`
	IsSystem    bool         `json:"is_system,omitempty"`
}

// Session is a normalized coding agent session ready for redaction and packaging.
type Session struct {
	ID              string     `json:"id"`
	Agent           AgentType  `json:"agent"`
	Title           string     `json:"title,omitempty"`
	Project         string     `json:"project,omitempty"`
	Cwd             string     `json:"cwd,omitempty"`
	GitBranch       string     `json:"git_branch,omitempty"`
	Model           string     `json:"model,omitempty"`
	ParentSessionID string     `json:"parent_session_id,omitempty"`
	StartedAt       time.Time  `json:"started_at,omitzero"`
	EndedAt         time.Time  `json:"ended_at,omitzero"`
	SourcePath      string     `json:"-"`
	Messages        []Message  `json:"messages"`
	Usage           TokenUsage `json:"usage,omitzero"`

	// Optional raw bytes for --include-raw (always secret-redacted before zipping).
	RawBytes []byte `json:"-"`
	RawExt   string `json:"-"`
}

// RedactionSummary summarizes how many secret spans were masked before export.
type RedactionSummary struct {
	TotalRedacted int            `json:"total_redacted"`
	ByRule        map[string]int `json:"by_rule,omitempty"`
}

// ManifestSession is the per-session entry written to manifest.json in the zip.
type ManifestSession struct {
	ID              string     `json:"id"`
	Agent           AgentType  `json:"agent"`
	Title           string     `json:"title,omitempty"`
	Project         string     `json:"project,omitempty"`
	Cwd             string     `json:"cwd,omitempty"`
	GitBranch       string     `json:"git_branch,omitempty"`
	Model           string     `json:"model,omitempty"`
	ParentSessionID string     `json:"parent_session_id,omitempty"`
	StartedAt       time.Time  `json:"started_at,omitzero"`
	EndedAt         time.Time  `json:"ended_at,omitzero"`
	MessageCount    int        `json:"message_count"`
	ToolCallCount   int        `json:"tool_call_count"`
	Usage           TokenUsage `json:"usage,omitzero"`
	JSONLPath       string     `json:"jsonl_path"`
	HTMLPath        string     `json:"html_path,omitempty"`
	RawPath         string     `json:"raw_path,omitempty"`
	JSONLSHA256     string     `json:"jsonl_sha256"`
	SecretsRedacted int        `json:"secrets_redacted"`
}

// Manifest is the top-level metadata file inside the submission zip.
type Manifest struct {
	SchemaVersion string            `json:"schema_version"`
	ToolVersion   string            `json:"tool_version"`
	GeneratedAt   time.Time         `json:"generated_at"`
	Team          string            `json:"team,omitempty"`
	Participant   string            `json:"participant,omitempty"`
	InputFolders  []string          `json:"input_folders"`
	AgentsFilter  []AgentType       `json:"agents_filter"`
	Since         string            `json:"since,omitempty"`
	Until         string            `json:"until,omitempty"`
	SessionCount  int               `json:"session_count"`
	MessageCount  int               `json:"message_count"`
	ByAgent       map[AgentType]int `json:"by_agent"`
	TotalUsage    TokenUsage        `json:"total_usage,omitzero"`
	Redactions    RedactionSummary  `json:"redactions"`
	Sessions      []ManifestSession `json:"sessions"`
}
