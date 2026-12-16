package parser

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	_ "modernc.org/sqlite"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

const maxAntigravityTranscriptBytes = 64 << 20 // 64 MiB safety cap

type antigravitySummaryMeta struct {
	Title      string
	Workspaces []string
	ParentID   string
}

type antigravityStep struct {
	StepIndex int64
	Source    string
	StepType  string
	Status    string
	CreatedAt time.Time
	Content   string
	Thinking  string
	ToolCalls []model.ToolCall
}

// DiscoverAntigravity scans an Antigravity root (~/.gemini/antigravity or
// ~/.gemini/antigravity-cli) for conversations whose workspace matches folders,
// reading metadata from conversation_summaries.db and plaintext steps from
// brain/<uuid>/.system_generated/logs/transcript.jsonl.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverAntigravity(
	ctx context.Context,
	root string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	brainDir := filepath.Join(root, "brain")
	entries, err := os.ReadDir(brainDir)
	if err != nil {
		return nil, nil
	}

	summaries, sumErr := loadAntigravitySummariesDB(ctx, filepath.Join(root, "conversation_summaries.db"))
	if sumErr != nil {
		warnings = append(warnings, fmt.Sprintf("antigravity summaries %s: %v", root, sumErr))
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		convID := entry.Name()
		transcriptPath := filepath.Join(brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
		if !fileExists(transcriptPath) {
			continue
		}

		meta := summaries[convID]
		matchedCwd := ""
		if requireMatch && folders != nil {
			for _, ws := range meta.Workspaces {
				if folders.MatchesCwd(ws) {
					matchedCwd = ws
					break
				}
			}
			// Fallback: if summaries DB didn't list a workspace for a child subagent,
			// inherit workspace from its parent conversation.
			if matchedCwd == "" && meta.ParentID != "" {
				if pMeta, ok := summaries[meta.ParentID]; ok {
					for _, ws := range pMeta.Workspaces {
						if folders.MatchesCwd(ws) {
							matchedCwd = ws
							break
						}
					}
				}
			}
			if matchedCwd == "" {
				continue
			}
		} else if len(meta.Workspaces) > 0 {
			matchedCwd = meta.Workspaces[0]
		}

		sess, parseErr := ParseAntigravityTranscriptFile(transcriptPath, convID, meta, matchedCwd, folders, includeRaw)
		if parseErr != nil {
			warnings = append(warnings, fmt.Sprintf("antigravity %s: %v", convID, parseErr))
			continue
		}
		if sess != nil {
			sessions = append(sessions, sess)
		}
	}
	return sessions, warnings
}

// ParseAntigravityTranscriptFile parses one Antigravity brain transcript.jsonl file.
func ParseAntigravityTranscriptFile(
	path string,
	convID string,
	meta antigravitySummaryMeta,
	cwd string,
	folders *matcher.Set,
	includeRaw bool,
) (*model.Session, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	if info.Size() > maxAntigravityTranscriptBytes {
		return nil, fmt.Errorf("antigravity transcript %s exceeds %d MiB cap", path, maxAntigravityTranscriptBytes>>20)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var steps []antigravityStep
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !gjson.Valid(line) {
			continue
		}
		obj := gjson.Parse(line)
		if !obj.IsObject() {
			continue
		}
		st := antigravityStep{
			StepIndex: obj.Get("step_index").Int(),
			Source:    obj.Get("source").Str,
			StepType:  obj.Get("type").Str,
			Status:    obj.Get("status").Str,
			CreatedAt: parseISO8601(obj.Get("created_at").Str),
			Content:   obj.Get("content").Str,
			Thinking:  obj.Get("thinking").Str,
		}
		if st.Source == "" && st.StepType == "" {
			continue
		}
		if calls := obj.Get("tool_calls"); calls.IsArray() {
			calls.ForEach(func(_, c gjson.Result) bool {
				name := c.Get("name").Str
				if name != "" {
					st.ToolCalls = append(st.ToolCalls, model.ToolCall{
						ID:        c.Get("id").Str,
						Name:      name,
						InputJSON: c.Get("args").Raw,
					})
				}
				return true
			})
		}
		steps = append(steps, st)
	}
	if len(steps) == 0 {
		return nil, nil
	}

	sort.SliceStable(steps, func(i, j int) bool {
		return steps[i].StepIndex < steps[j].StepIndex
	})

	messages := renderAntigravitySteps(steps)
	if len(messages) == 0 {
		return nil, nil
	}

	if convID == "" {
		// Derive UUID from .../brain/<uuid>/.system_generated/logs/transcript.jsonl
		convID = filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	}

	title := strings.TrimSpace(meta.Title)
	if title == "" {
		for _, m := range messages {
			if m.Role == "user" && m.Content != "" {
				title = truncateTitle(m.Content, 160)
				break
			}
		}
	}
	if title == "" {
		for _, m := range messages {
			if m.Content != "" {
				title = truncateTitle(m.Content, 160)
				break
			}
		}
	}
	if title == "" && meta.ParentID != "" {
		title = "(subagent of " + meta.ParentID + ")"
	}

	project := ""
	if folders != nil && cwd != "" {
		project = folders.ProjectForCwd(cwd)
	} else if cwd != "" {
		project = filepath.Base(cwd)
	}

	startedAt, endedAt := messageTimeBounds(messages, info.ModTime().UTC())

	sess := &model.Session{
		ID:              convID,
		Agent:           model.AgentAntigravity,
		Title:           title,
		Project:         project,
		Cwd:             cwd,
		ParentSessionID: meta.ParentID,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		SourcePath:      path,
		Messages:        messages,
		RawExt:          ".jsonl",
	}
	if includeRaw {
		sess.RawBytes = data
	}
	return sess, nil
}

func renderAntigravitySteps(steps []antigravityStep) []model.Message {
	var messages []model.Message
	var pendingCalls []string // synthetic call IDs waiting for tool-output steps
	ordinal := 0
	callSeq := 0

	for _, st := range steps {
		// Tool output step: source=MODEL, non-PLANNER_RESPONSE, no tool_calls.
		if st.Source == "MODEL" && st.StepType != "PLANNER_RESPONSE" && len(st.ToolCalls) == 0 {
			outText := strings.TrimSpace(stripAntigravityTimingLines(st.Content))
			if len(pendingCalls) > 0 {
				callID := pendingCalls[0]
				pendingCalls = pendingCalls[1:]
				if outText != "" || st.Status == "ERROR" {
					messages = append(messages, model.Message{
						Ordinal:   ordinal,
						Role:      "assistant",
						Timestamp: st.CreatedAt,
						ToolResults: []model.ToolResult{{
							ToolCallID: callID,
							Content:    outText,
							IsError:    strings.EqualFold(st.Status, "ERROR"),
						}},
					})
					ordinal++
				}
				continue
			}
			// No pending call to pair with; emit as system note if non-empty.
			if outText == "" {
				continue
			}
			messages = append(messages, model.Message{
				Ordinal:   ordinal,
				Role:      "system",
				Content:   outText,
				Timestamp: st.CreatedAt,
				IsSystem:  true,
			})
			ordinal++
			continue
		}

		// Reset pending calls on any new explicit user turn.
		role := "system"
		isSystem := true
		switch st.Source {
		case "USER_EXPLICIT":
			role = "user"
			isSystem = false
			pendingCalls = nil
		case "MODEL":
			role = "assistant"
			isSystem = false
		}

		calls := make([]model.ToolCall, len(st.ToolCalls))
		for i, c := range st.ToolCalls {
			if c.ID == "" {
				callSeq++
				c.ID = fmt.Sprintf("call_%d", callSeq)
			}
			calls[i] = c
			pendingCalls = append(pendingCalls, c.ID)
		}

		content := strings.TrimSpace(st.Content)
		thinking := strings.TrimSpace(st.Thinking)
		if content == "" && thinking == "" && len(calls) == 0 {
			continue
		}

		messages = append(messages, model.Message{
			Ordinal:   ordinal,
			Role:      role,
			Content:   content,
			Thinking:  thinking,
			Timestamp: st.CreatedAt,
			ToolCalls: calls,
			IsSystem:  isSystem,
		})
		ordinal++
	}
	return messages
}

func stripAntigravityTimingLines(content string) string {
	for {
		line, rest, found := strings.Cut(content, "\n")
		isTiming := false
		for _, prefix := range []string{"Created At: ", "Completed At: "} {
			if val, ok := strings.CutPrefix(line, prefix); ok {
				if _, err := time.Parse(time.RFC3339, strings.TrimSpace(val)); err == nil {
					isTiming = true
					break
				}
			}
		}
		if !isTiming {
			return content
		}
		if !found {
			return ""
		}
		content = rest
	}
}

func loadAntigravitySummariesDB(ctx context.Context, dbPath string) (map[string]antigravitySummaryMeta, error) {
	result := make(map[string]antigravitySummaryMeta)
	if !fileExists(dbPath) {
		return result, nil
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return result, err
	}
	defer db.Close()

	var hasID, hasTitle, hasWorkspaces, hasParent bool
	err = db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'conversation_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'title'),
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'workspace_uris'),
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'parent_conversation_id')`,
	).Scan(&hasID, &hasTitle, &hasWorkspaces, &hasParent)
	if err != nil || !hasID {
		return result, err
	}

	titleCol, wsCol, parentCol := "''", "''", "''"
	if hasTitle {
		titleCol = "COALESCE(title, '')"
	}
	if hasWorkspaces {
		wsCol = "COALESCE(workspace_uris, '')"
	}
	if hasParent {
		parentCol = "COALESCE(parent_conversation_id, '')"
	}

	rows, err := db.QueryContext(ctx,
		"SELECT conversation_id, "+titleCol+", "+wsCol+", "+parentCol+" FROM conversation_summaries",
	)
	if err != nil {
		return result, err
	}
	defer rows.Close()

	for rows.Next() {
		var id, title, urisJSON, parentID string
		if err := rows.Scan(&id, &title, &urisJSON, &parentID); err != nil {
			return result, err
		}
		if id == "" {
			continue
		}
		var workspaces []string
		if parsed := gjson.Parse(urisJSON); parsed.IsArray() {
			parsed.ForEach(func(_, u gjson.Result) bool {
				if p := fileURIToLocalPath(u.Str); p != "" {
					workspaces = append(workspaces, p)
				}
				return true
			})
		} else if p := fileURIToLocalPath(urisJSON); p != "" {
			workspaces = append(workspaces, p)
		}
		result[id] = antigravitySummaryMeta{
			Title:      strings.TrimSpace(title),
			Workspaces: workspaces,
			ParentID:   strings.TrimSpace(parentID),
		}
	}
	return result, rows.Err()
}

func fileURIToLocalPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Path == "" {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		p = u.Path
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	// Windows file:///C:/foo -> C:\foo
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}
