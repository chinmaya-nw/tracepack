package parser

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// DiscoverVSCodeCopilot scans VS Code / VS Code Insiders User directories for
// workspaceStorage/<hash>/chatSessions/*.json files whose workspace.json matches folders.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverVSCodeCopilot(
	userDir string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	wsRoot := filepath.Join(userDir, "workspaceStorage")
	entries, err := os.ReadDir(wsRoot)
	if err != nil {
		return nil, nil
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		wsDir := filepath.Join(wsRoot, entry.Name())
		chatDir := filepath.Join(wsDir, "chatSessions")
		if !dirExists(chatDir) {
			continue
		}
		cwd := readCursorWorkspaceJSON(filepath.Join(wsDir, "workspace.json"))
		if requireMatch && folders != nil && !folders.MatchesCwd(cwd) {
			continue
		}

		chatEntries, err := os.ReadDir(chatDir)
		if err != nil {
			continue
		}
		for _, ce := range chatEntries {
			if ce.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(ce.Name()))
			if ext != ".json" {
				continue
			}
			fullPath := filepath.Join(chatDir, ce.Name())
			s, parseErr := ParseVSCodeCopilotFile(fullPath, cwd, folders, includeRaw)
			if parseErr != nil {
				warnings = append(warnings, fmt.Sprintf("vscode-copilot %s: %v", ce.Name(), parseErr))
				continue
			}
			if s != nil {
				sessions = append(sessions, s)
			}
		}
	}
	return sessions, warnings
}

// ParseVSCodeCopilotFile parses a VS Code Copilot Chat session JSON file.
func ParseVSCodeCopilotFile(path, cwd string, folders *matcher.Set, includeRaw bool) (*model.Session, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !gjson.ValidBytes(data) {
		return nil, nil
	}

	root := gjson.ParseBytes(data)
	reqs := root.Get("requests")
	if !reqs.IsArray() {
		return nil, nil
	}

	sessionID := strings.TrimSpace(root.Get("sessionId").Str)
	if sessionID == "" {
		base := filepath.Base(path)
		sessionID = strings.TrimSuffix(base, filepath.Ext(base))
	}
	title := strings.TrimSpace(root.Get("customTitle").Str)
	startedAt := msToTime(root.Get("creationDate").Int())
	endedAt := msToTime(root.Get("lastMessageDate").Int())

	var (
		messages  []model.Message
		total     model.TokenUsage
		modelName string
		ordinal   int
	)

	reqs.ForEach(func(_, req gjson.Result) bool {
		ts := msToTime(req.Get("timestamp").Int())
		reqModel := strings.TrimSpace(req.Get("result.metadata.resolvedModel").Str)
		if reqModel == "" {
			reqModel = strings.TrimSpace(req.Get("modelId").Str)
		}
		if modelName == "" && reqModel != "" {
			modelName = reqModel
		}

		userText := strings.TrimSpace(req.Get("message.text").Str)
		if userText != "" {
			messages = append(messages, model.Message{
				Ordinal:   ordinal,
				Role:      "user",
				Content:   userText,
				Timestamp: ts,
			})
			ordinal++
			if title == "" {
				title = truncateTitle(userText, 160)
			}
		}

		var respTexts []string
		var toolCalls []model.ToolCall
		req.Get("response").ForEach(func(_, item gjson.Result) bool {
			kind := item.Get("kind").Str
			switch kind {
			case "toolInvocationSerialized", "prepareToolInvocation":
				name := item.Get("toolId").Str
				if name == "" {
					name = item.Get("toolName").Str
				}
				if name != "" {
					input := item.Get("toolSpecificData").Raw
					if input == "" {
						input = extractVSCodeTextField(item.Get("invocationMessage"))
					}
					toolCalls = append(toolCalls, model.ToolCall{
						ID:        item.Get("toolCallId").Str,
						Name:      name,
						InputJSON: input,
					})
				}
			case "", "markdownContent":
				if v := strings.TrimSpace(item.Get("value").Str); v != "" {
					respTexts = append(respTexts, v)
				}
			}
			return true
		})

		var msgUsage *model.TokenUsage
		if meta := req.Get("result.metadata"); meta.IsObject() {
			inTok := meta.Get("promptTokens").Int()
			outTok := meta.Get("outputTokens").Int()
			if inTok > 0 || outTok > 0 {
				u := model.TokenUsage{
					InputTokens:  inTok,
					OutputTokens: outTok,
					TotalTokens:  inTok + outTok,
				}
				msgUsage = &u
				total.Add(u)
			}
		}

		respBody := strings.TrimSpace(strings.Join(respTexts, "\n"))
		if respBody != "" || len(toolCalls) > 0 {
			messages = append(messages, model.Message{
				Ordinal:   ordinal,
				Role:      "assistant",
				Content:   respBody,
				Timestamp: ts,
				Model:     reqModel,
				ToolCalls: toolCalls,
				Usage:     msgUsage,
			})
			ordinal++
		}
		return true
	})

	if len(messages) == 0 {
		return nil, nil
	}
	mStart, mEnd := messageTimeBounds(messages, info.ModTime().UTC())
	if startedAt.IsZero() {
		startedAt = mStart
	}
	if endedAt.IsZero() {
		endedAt = mEnd
	}
	if endedAt.IsZero() {
		endedAt = time.Now().UTC()
	}

	project := ""
	if folders != nil && cwd != "" {
		project = folders.ProjectForCwd(cwd)
	} else if cwd != "" {
		project = filepath.Base(cwd)
	}

	sess := &model.Session{
		ID:         sessionID,
		Agent:      model.AgentVSCodeCopilot,
		Title:      title,
		Project:    project,
		Cwd:        cwd,
		Model:      modelName,
		StartedAt:  startedAt,
		EndedAt:    endedAt,
		SourcePath: path,
		Messages:   messages,
		Usage:      total,
		RawExt:     ".json",
	}
	if includeRaw {
		sess.RawBytes = data
	}
	return sess, nil
}

func extractVSCodeTextField(v gjson.Result) string {
	if !v.Exists() {
		return ""
	}
	if v.Type == gjson.String {
		return v.Str
	}
	if val := v.Get("value").Str; val != "" {
		return val
	}
	b, _ := json.Marshal(v.Value())
	return string(b)
}
