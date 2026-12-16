package parser

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// ParseClaudeFile parses a Claude Code session JSONL file (~/.claude/projects/<slug>/<id>.jsonl).
func ParseClaudeFile(path, fallbackProject, fallbackCwd string, folders *matcher.Set, requireMatch bool, includeRaw bool) (*model.Session, error) {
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
		Agent:      model.AgentClaude,
		Project:    fallbackProject,
		Cwd:        fallbackCwd,
		SourcePath: path,
		RawExt:     ".jsonl",
	}

	var rawBuf bytes.Buffer
	reader := bufio.NewReaderSize(f, 256*1024)
	ordinal := 0

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			if includeRaw {
				rawBuf.Write(lineBytes)
			}
			line := strings.TrimSpace(string(lineBytes))
			if line != "" && gjson.Valid(line) {
				if sess.ID == "" {
					if sid := gjson.Get(line, "sessionId").Str; sid != "" {
						sess.ID = sid
					}
				}
				if cwd := strings.TrimSpace(gjson.Get(line, "cwd").Str); cwd != "" && sess.Cwd == "" {
					sess.Cwd = cwd
				}
				if branch := strings.TrimSpace(gjson.Get(line, "gitBranch").Str); branch != "" && sess.GitBranch == "" {
					sess.GitBranch = branch
				}

				ts := parseISO8601(gjson.Get(line, "timestamp").Str)
				if !ts.IsZero() {
					if sess.StartedAt.IsZero() || ts.Before(sess.StartedAt) {
						sess.StartedAt = ts
					}
					if sess.EndedAt.IsZero() || ts.After(sess.EndedAt) {
						sess.EndedAt = ts
					}
				}

				entryType := gjson.Get(line, "type").Str
				if entryType != "user" && entryType != "assistant" {
					goto nextLine
				}

				msgObj := gjson.Get(line, "message")
				content := msgObj.Get("content")
				if !content.Exists() {
					goto nextLine
				}

				msg := model.Message{
					Ordinal:   ordinal,
					Role:      entryType,
					Timestamp: ts,
					Model:     msgObj.Get("model").Str,
				}
				if sess.Model == "" && msg.Model != "" {
					sess.Model = msg.Model
				}

				if entryType == "user" {
					if content.Type == gjson.String {
						msg.Content = strings.TrimSpace(content.Str)
					} else if content.IsArray() {
						var texts []string
						content.ForEach(func(_, block gjson.Result) bool {
							switch block.Get("type").Str {
							case "text":
								if t := strings.TrimSpace(block.Get("text").Str); t != "" {
									texts = append(texts, t)
								}
							case "tool_result":
								msg.ToolResults = append(msg.ToolResults, model.ToolResult{
									ToolCallID: block.Get("tool_use_id").Str,
									Content:    extractAnthropicToolResult(block.Get("content")),
									IsError:    block.Get("is_error").Bool(),
								})
							}
							return true
						})
						msg.Content = strings.TrimSpace(strings.Join(texts, "\n"))
					}
				} else {
					extractAnthropicAssistantContent(content, &msg)
					if usage := msgObj.Get("usage"); usage.IsObject() {
						u := model.TokenUsage{
							InputTokens:       usage.Get("input_tokens").Int(),
							OutputTokens:      usage.Get("output_tokens").Int(),
							CachedInputTokens: usage.Get("cache_read_input_tokens").Int(),
						}
						u.TotalTokens = u.InputTokens + u.OutputTokens
						if u.TotalTokens > 0 || u.CachedInputTokens > 0 {
							msg.Usage = &u
							sess.Usage.Add(u)
						}
					}
				}

				if msg.Content != "" || msg.Thinking != "" || len(msg.ToolCalls) > 0 || len(msg.ToolResults) > 0 {
					sess.Messages = append(sess.Messages, msg)
					ordinal++
					if sess.Title == "" && msg.Role == "user" && msg.Content != "" {
						sess.Title = truncateTitle(msg.Content, 160)
					}
				}
			}
		}
	nextLine:
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}

	if requireMatch && folders != nil && sess.Cwd != "" && !folders.MatchesCwd(sess.Cwd) {
		return nil, nil
	}
	if len(sess.Messages) == 0 {
		return nil, nil
	}
	if sess.ID == "" {
		base := filepath.Base(path)
		sess.ID = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = info.ModTime().UTC()
	}
	if sess.EndedAt.IsZero() {
		sess.EndedAt = info.ModTime().UTC()
	}
	if sess.Project == "" && sess.Cwd != "" {
		if folders != nil {
			sess.Project = folders.ProjectForCwd(sess.Cwd)
		} else {
			sess.Project = filepath.Base(sess.Cwd)
		}
	}
	if includeRaw {
		sess.RawBytes = rawBuf.Bytes()
	}
	return sess, nil
}
