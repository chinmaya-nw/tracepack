package parser

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// DiscoverCline scans a Cline CLI sessions root (~/.cline/data/sessions)
// where each session directory holds <id>.json (metadata) and <id>.messages.json.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverCline(
	clineSessionsDir string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	entries, err := os.ReadDir(clineSessionsDir)
	if err != nil {
		return nil, nil
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		sessDir := filepath.Join(clineSessionsDir, id)
		metaPath := filepath.Join(sessDir, id+".json")
		msgPath := filepath.Join(sessDir, id+".messages.json")
		if !fileExists(msgPath) {
			continue
		}

		s, parseErr := ParseClineSession(metaPath, msgPath, id, folders, requireMatch, includeRaw)
		if parseErr != nil {
			warnings = append(warnings, fmt.Sprintf("cline %s: %v", id, parseErr))
			continue
		}
		if s != nil {
			sessions = append(sessions, s)
		}
	}
	return sessions, warnings
}

// ParseClineSession parses one Cline CLI session metadata + messages pair.
func ParseClineSession(
	metaPath, msgPath, fallbackID string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) (*model.Session, error) {
	var (
		sessionID string = fallbackID
		cwd       string
		title     string
		branch    string
		modelName string
		usage     model.TokenUsage
	)
	startedAt := parseISO8601("")
	endedAt := parseISO8601("")

	if metaBytes, err := os.ReadFile(metaPath); err == nil && gjson.ValidBytes(metaBytes) {
		m := gjson.ParseBytes(metaBytes)
		if id := strings.TrimSpace(m.Get("session_id").Str); id != "" {
			sessionID = id
		}
		cwd = strings.TrimSpace(m.Get("workspace_root").Str)
		if cwd == "" {
			cwd = strings.TrimSpace(m.Get("cwd").Str)
		}
		title = strings.TrimSpace(m.Get("metadata.title").Str)
		branch = strings.TrimSpace(m.Get("metadata.git.branch").Str)
		modelName = strings.TrimSpace(m.Get("model").Str)
		startedAt = parseISO8601(m.Get("started_at").Str)
		endedAt = parseISO8601(m.Get("ended_at").Str)

		uObj := m.Get("metadata.aggregateUsage")
		if !uObj.IsObject() {
			uObj = m.Get("metadata.usage")
		}
		if uObj.IsObject() {
			usage = model.TokenUsage{
				InputTokens:       uObj.Get("inputTokens").Int(),
				OutputTokens:      uObj.Get("outputTokens").Int(),
				CachedInputTokens: uObj.Get("cacheReadTokens").Int(),
			}
			usage.TotalTokens = usage.InputTokens + usage.OutputTokens
		}
	}

	if requireMatch && folders != nil && !folders.MatchesCwd(cwd) {
		return nil, nil
	}

	msgBytes, err := os.ReadFile(msgPath)
	if err != nil {
		return nil, err
	}
	if !gjson.ValidBytes(msgBytes) {
		return nil, nil
	}
	root := gjson.ParseBytes(msgBytes)
	parentID := strings.TrimSpace(root.Get("origin.parentThreadId").Str)

	var messages []model.Message
	ordinal := 0
	root.Get("messages").ForEach(func(_, rm gjson.Result) bool {
		role := strings.ToLower(rm.Get("role").Str)
		if role != "user" && role != "assistant" {
			return true
		}
		msg := model.Message{
			Ordinal:   ordinal,
			Role:      role,
			Timestamp: msToTime(rm.Get("ts").Int()),
			Model:     rm.Get("modelInfo.id").Str,
		}
		if modelName == "" && msg.Model != "" {
			modelName = msg.Model
		}

		content := rm.Get("content")
		if role == "user" {
			var texts []string
			if content.Type == gjson.String {
				texts = append(texts, strings.TrimSpace(content.Str))
			} else if content.IsArray() {
				content.ForEach(func(_, blk gjson.Result) bool {
					switch blk.Get("type").Str {
					case "text":
						if t := strings.TrimSpace(blk.Get("text").Str); t != "" {
							texts = append(texts, t)
						}
					case "tool_result":
						msg.ToolResults = append(msg.ToolResults, model.ToolResult{
							ToolCallID: blk.Get("tool_use_id").Str,
							Content:    extractAnthropicToolResult(blk.Get("content")),
							IsError:    blk.Get("is_error").Bool(),
						})
					}
					return true
				})
			}
			msg.Content = strings.TrimSpace(strings.Join(texts, "\n"))
		} else {
			extractAnthropicAssistantContent(content, &msg)
		}

		if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
			return true
		}
		messages = append(messages, msg)
		ordinal++
		if title == "" && msg.Role == "user" && msg.Content != "" {
			title = truncateTitle(msg.Content, 160)
		}
		return true
	})

	if len(messages) == 0 {
		return nil, nil
	}

	info, _ := os.Stat(msgPath)
	fallbackTime := parseISO8601("")
	if info != nil {
		fallbackTime = info.ModTime().UTC()
	}
	mStart, mEnd := messageTimeBounds(messages, fallbackTime)
	if startedAt.IsZero() {
		startedAt = mStart
	}
	if endedAt.IsZero() {
		endedAt = mEnd
	}

	project := ""
	if folders != nil && cwd != "" {
		project = folders.ProjectForCwd(cwd)
	} else if cwd != "" {
		project = filepath.Base(cwd)
	}

	sess := &model.Session{
		ID:              sessionID,
		Agent:           model.AgentCline,
		Title:           title,
		Project:         project,
		Cwd:             cwd,
		GitBranch:       branch,
		Model:           modelName,
		ParentSessionID: parentID,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		SourcePath:      msgPath,
		Messages:        messages,
		Usage:           usage,
		RawExt:          ".json",
	}
	if includeRaw {
		// Keep messages JSON verbatim for raw archive.
		var raw json.RawMessage = msgBytes
		sess.RawBytes = raw
	}
	return sess, nil
}
