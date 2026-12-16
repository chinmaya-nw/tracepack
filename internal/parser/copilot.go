package parser

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// DiscoverCopilot scans a GitHub Copilot CLI root (~/.copilot) under
// session-state/*.jsonl and session-state/<id>/events.jsonl.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverCopilot(
	copilotDir string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	stateDir := filepath.Join(copilotDir, "session-state")
	if !dirExists(stateDir) {
		return nil, nil
	}

	_ = filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		s, parseErr := ParseCopilotFile(path, folders, requireMatch, includeRaw)
		if parseErr != nil {
			warnings = append(warnings, fmt.Sprintf("copilot %s: %v", filepath.Base(path), parseErr))
			return nil
		}
		if s != nil {
			sessions = append(sessions, s)
		}
		return nil
	})

	return sessions, warnings
}

// ParseCopilotFile parses one GitHub Copilot CLI JSONL transcript.
func ParseCopilotFile(path string, folders *matcher.Set, requireMatch bool, includeRaw bool) (*model.Session, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sess := &model.Session{
		Agent:      model.AgentCopilot,
		SourcePath: path,
		RawExt:     ".jsonl",
	}

	var (
		rawBuf       bytes.Buffer
		currentModel string
		ordinal      int
	)

	reader := bufio.NewReaderSize(f, 256*1024)
	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			if includeRaw {
				rawBuf.Write(lineBytes)
			}
			line := strings.TrimSpace(string(lineBytes))
			if line != "" && gjson.Valid(line) {
				ts := parseISO8601(gjson.Get(line, "timestamp").Str)
				if !ts.IsZero() {
					if sess.StartedAt.IsZero() || ts.Before(sess.StartedAt) {
						sess.StartedAt = ts
					}
					if sess.EndedAt.IsZero() || ts.After(sess.EndedAt) {
						sess.EndedAt = ts
					}
				}
				evType := gjson.Get(line, "type").Str
				data := gjson.Get(line, "data")

				switch evType {
				case "session.start":
					if id := strings.TrimSpace(data.Get("sessionId").Str); id != "" {
						sess.ID = id
					}
					if cwd := strings.TrimSpace(data.Get("context.cwd").Str); cwd != "" {
						sess.Cwd = cwd
					}
					if branch := strings.TrimSpace(data.Get("context.branch").Str); branch != "" {
						sess.GitBranch = branch
					}
					if requireMatch && folders != nil && sess.Cwd != "" && !folders.MatchesCwd(sess.Cwd) {
						return nil, nil
					}

				case "session.model_change":
					if m := strings.TrimSpace(data.Get("newModel").Str); m != "" {
						currentModel = m
						if sess.Model == "" {
							sess.Model = m
						}
					}

				case "user.message":
					content := strings.TrimSpace(data.Get("content").Str)
					if content != "" {
						sess.Messages = append(sess.Messages, model.Message{
							Ordinal:   ordinal,
							Role:      "user",
							Content:   content,
							Timestamp: ts,
						})
						ordinal++
						if sess.Title == "" {
							sess.Title = truncateTitle(content, 160)
						}
					}

				case "assistant.message":
					content := strings.TrimSpace(data.Get("content").Str)
					msg := model.Message{
						Ordinal:   ordinal,
						Role:      "assistant",
						Content:   content,
						Timestamp: ts,
						Model:     currentModel,
					}
					if reqs := data.Get("toolRequests"); reqs.IsArray() {
						reqs.ForEach(func(_, tr gjson.Result) bool {
							name := tr.Get("name").Str
							if name != "" {
								msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
									ID:        tr.Get("toolCallId").Str,
									Name:      name,
									InputJSON: tr.Get("arguments").Raw,
								})
							}
							return true
						})
					}
					if msg.Content != "" || len(msg.ToolCalls) > 0 {
						sess.Messages = append(sess.Messages, msg)
						ordinal++
					}

				case "assistant.reasoning":
					thinking := strings.TrimSpace(data.Get("content").Str)
					if thinking == "" {
						thinking = strings.TrimSpace(data.Get("reasoningText").Str)
					}
					if thinking != "" {
						sess.Messages = append(sess.Messages, model.Message{
							Ordinal:   ordinal,
							Role:      "assistant",
							Thinking:  thinking,
							Timestamp: ts,
							Model:     currentModel,
						})
						ordinal++
					}

				case "tool.execution_start":
					name := data.Get("toolName").Str
					if name != "" {
						sess.Messages = append(sess.Messages, model.Message{
							Ordinal:   ordinal,
							Role:      "assistant",
							Timestamp: ts,
							Model:     currentModel,
							ToolCalls: []model.ToolCall{{
								ID:        data.Get("toolCallId").Str,
								Name:      name,
								InputJSON: data.Get("arguments").Raw,
							}},
						})
						ordinal++
					}

				case "tool.execution_complete":
					out := data.Get("result.content").Str
					if out == "" {
						out = data.Get("result").Raw
					}
					isErr := data.Get("success").Exists() && !data.Get("success").Bool()
					if out != "" || isErr {
						sess.Messages = append(sess.Messages, model.Message{
							Ordinal:   ordinal,
							Role:      "assistant",
							Timestamp: ts,
							Model:     currentModel,
							ToolResults: []model.ToolResult{{
								ToolCallID: data.Get("toolCallId").Str,
								Content:    out,
								IsError:    isErr,
							}},
						})
						ordinal++
					}

				case "session.usage_record":
					if u := data.Get("usage"); u.IsObject() {
						tok := model.TokenUsage{
							InputTokens:       u.Get("inputTokens").Int(),
							OutputTokens:      u.Get("outputTokens").Int(),
							CachedInputTokens: u.Get("cacheReadTokens").Int(),
						}
						tok.TotalTokens = tok.InputTokens + tok.OutputTokens
						if tok.TotalTokens > 0 || tok.CachedInputTokens > 0 {
							sess.Usage.Add(tok)
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read %s: %w", path, readErr)
		}
	}

	if requireMatch && folders != nil && !folders.MatchesCwd(sess.Cwd) {
		return nil, nil
	}
	if len(sess.Messages) == 0 {
		return nil, nil
	}
	if sess.ID == "" {
		base := filepath.Base(path)
		if base == "events.jsonl" {
			sess.ID = filepath.Base(filepath.Dir(path))
		} else {
			sess.ID = strings.TrimSuffix(base, filepath.Ext(base))
		}
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = info.ModTime().UTC()
	}
	if sess.EndedAt.IsZero() {
		sess.EndedAt = info.ModTime().UTC()
	}
	if folders != nil && sess.Cwd != "" {
		sess.Project = folders.ProjectForCwd(sess.Cwd)
	} else if sess.Cwd != "" {
		sess.Project = filepath.Base(sess.Cwd)
	}
	if includeRaw {
		sess.RawBytes = rawBuf.Bytes()
	}
	return sess, nil
}
