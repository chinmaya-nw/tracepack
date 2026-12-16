package parser

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// ParseCodexFile parses a single OpenAI Codex rollout JSONL file.
// If folders is non-nil and requireMatch is true, it returns (nil, nil) early
// when the session's cwd does not match any requested folder.
func ParseCodexFile(path string, folders *matcher.Set, requireMatch bool, includeRaw bool) (*model.Session, error) {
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
		Agent:      model.AgentCodex,
		SourcePath: path,
		RawExt:     ".jsonl",
	}

	var (
		currentModel string
		lastTotal    model.TokenUsage
		sawTotal     bool
		rawBuf       bytes.Buffer
		ordinal      int
	)

	reader := bufio.NewReaderSize(f, 256*1024)
	var lineNum int
	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			if includeRaw {
				rawBuf.Write(lineBytes)
			}
			line := strings.TrimSpace(string(lineBytes))
			if line != "" && gjson.Valid(line) {
				lineType := gjson.Get(line, "type").Str
				ts := parseISO8601(gjson.Get(line, "timestamp").Str)
				if !ts.IsZero() {
					if sess.StartedAt.IsZero() || ts.Before(sess.StartedAt) {
						sess.StartedAt = ts
					}
					if sess.EndedAt.IsZero() || ts.After(sess.EndedAt) {
						sess.EndedAt = ts
					}
				}
				payload := gjson.Get(line, "payload")

				switch lineType {
				case "session_meta":
					if sess.ID == "" {
						sess.ID = strings.TrimSpace(payload.Get("id").Str)
					}
					if cwd := strings.TrimSpace(payload.Get("cwd").Str); cwd != "" && sess.Cwd == "" {
						sess.Cwd = cwd
					}
					if branch := strings.TrimSpace(payload.Get("git.branch").Str); branch != "" && sess.GitBranch == "" {
						sess.GitBranch = branch
					}
					if parent := codexParentID(payload); parent != "" && sess.ParentSessionID == "" {
						sess.ParentSessionID = parent
					}
					// Fast exit if session_meta already gives us a non-matching cwd.
					if requireMatch && folders != nil && sess.Cwd != "" && !folders.MatchesCwd(sess.Cwd) {
						return nil, nil
					}

				case "turn_context":
					if m := strings.TrimSpace(payload.Get("model").Str); m != "" {
						currentModel = m
						if sess.Model == "" {
							sess.Model = m
						}
					}
					if cwd := strings.TrimSpace(payload.Get("cwd").Str); cwd != "" && sess.Cwd == "" {
						sess.Cwd = cwd
						if requireMatch && folders != nil && !folders.MatchesCwd(sess.Cwd) {
							return nil, nil
						}
					}

				case "response_item":
					msg, ok := parseCodexResponseItem(payload, ts, currentModel, ordinal)
					if ok {
						sess.Messages = append(sess.Messages, msg)
						ordinal++
						if sess.Title == "" && msg.Role == "user" && msg.Content != "" {
							sess.Title = truncateTitle(msg.Content, 160)
						}
					}

				case "event_msg":
					evType := payload.Get("type").Str
					switch evType {
					case "token_count":
						if u, ok := parseCodexUsage(payload.Get("info.total_token_usage")); ok {
							lastTotal = u
							sawTotal = true
						} else if u, ok := parseCodexUsage(payload.Get("info.last_token_usage")); ok && !sawTotal {
							sess.Usage.Add(u)
						}
					case "user_message":
						// Only emit if no response_item already captured user messages.
						if len(sess.Messages) == 0 {
							text := strings.TrimSpace(payload.Get("message").Str)
							if text != "" {
								sess.Messages = append(sess.Messages, model.Message{
									Ordinal:   ordinal,
									Role:      "user",
									Content:   text,
									Timestamp: ts,
								})
								ordinal++
								if sess.Title == "" {
									sess.Title = truncateTitle(text, 160)
								}
							}
						}
					}

				case "token_usage_record":
					if u, ok := parseCodexUsage(payload.Get("thread_token_usage")); ok {
						lastTotal = u
						sawTotal = true
					} else if u, ok := parseCodexUsage(payload.Get("usage")); ok && !sawTotal {
						sess.Usage.Add(u)
					}

				case "compacted":
					summary := strings.TrimSpace(payload.Get("message").Str)
					if summary == "" {
						summary = "[context compacted]"
					}
					sess.Messages = append(sess.Messages, model.Message{
						Ordinal:   ordinal,
						Role:      "system",
						Content:   summary,
						Timestamp: ts,
						IsSystem:  true,
					})
					ordinal++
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

	if sawTotal {
		sess.Usage = lastTotal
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

func parseCodexResponseItem(payload gjson.Result, ts time.Time, modelName string, ordinal int) (model.Message, bool) {
	itemType := payload.Get("type").Str
	switch itemType {
	case "function_call", "custom_tool_call":
		name := payload.Get("name").Str
		callID := payload.Get("call_id").Str
		args := payload.Get("arguments").Str
		if args == "" {
			args = payload.Get("input").Str
		}
		if args == "" && payload.Get("arguments").Exists() {
			args = payload.Get("arguments").Raw
		}
		if name == "" {
			return model.Message{}, false
		}
		return model.Message{
			Ordinal:   ordinal,
			Role:      "assistant",
			Timestamp: ts,
			Model:     modelName,
			ToolCalls: []model.ToolCall{{
				ID:        callID,
				Name:      name,
				InputJSON: args,
			}},
		}, true

	case "function_call_output", "custom_tool_call_output":
		callID := payload.Get("call_id").Str
		output := extractCodexOutput(payload.Get("output"))
		if output == "" && callID == "" {
			return model.Message{}, false
		}
		return model.Message{
			Ordinal:   ordinal,
			Role:      "assistant",
			Timestamp: ts,
			Model:     modelName,
			ToolResults: []model.ToolResult{{
				ToolCallID: callID,
				Content:    output,
			}},
		}, true

	case "reasoning":
		thinking := extractCodexReasoning(payload)
		if thinking == "" {
			return model.Message{}, false
		}
		return model.Message{
			Ordinal:   ordinal,
			Role:      "assistant",
			Thinking:  thinking,
			Timestamp: ts,
			Model:     modelName,
		}, true
	}

	role := payload.Get("role").Str
	if role != "user" && role != "assistant" {
		return model.Message{}, false
	}
	text := extractCodexMessageText(payload.Get("content"))
	if text == "" {
		return model.Message{}, false
	}
	return model.Message{
		Ordinal:   ordinal,
		Role:      role,
		Content:   text,
		Timestamp: ts,
		Model:     modelName,
	}, true
}

func extractCodexMessageText(content gjson.Result) string {
	if !content.Exists() {
		return ""
	}
	if content.Type == gjson.String {
		return strings.TrimSpace(content.Str)
	}
	if !content.IsArray() {
		return ""
	}
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		bType := block.Get("type").Str
		switch bType {
		case "input_text", "output_text", "text", "":
			if t := strings.TrimSpace(block.Get("text").Str); t != "" {
				parts = append(parts, t)
			}
		}
		return true
	})
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func extractCodexReasoning(payload gjson.Result) string {
	var parts []string
	for _, key := range []string{"summary", "content"} {
		arr := payload.Get(key)
		if !arr.IsArray() {
			continue
		}
		arr.ForEach(func(_, item gjson.Result) bool {
			if t := strings.TrimSpace(item.Get("text").Str); t != "" {
				parts = append(parts, t)
			}
			return true
		})
		if len(parts) > 0 {
			break
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func extractCodexOutput(out gjson.Result) string {
	if !out.Exists() {
		return ""
	}
	if out.Type == gjson.String {
		return out.Str
	}
	if out.IsArray() {
		var parts []string
		out.ForEach(func(_, item gjson.Result) bool {
			if t := item.Get("text").Str; t != "" {
				parts = append(parts, t)
			} else if item.Type == gjson.String {
				parts = append(parts, item.Str)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	return out.Raw
}

func parseCodexUsage(usage gjson.Result) (model.TokenUsage, bool) {
	if !usage.IsObject() {
		return model.TokenUsage{}, false
	}
	inTok := usage.Get("input_tokens").Int()
	outTok := usage.Get("output_tokens").Int()
	cached := usage.Get("cached_input_tokens").Int()
	total := usage.Get("total_tokens").Int()
	if inTok == 0 && outTok == 0 && cached == 0 && total == 0 {
		return model.TokenUsage{}, false
	}
	if total == 0 {
		total = inTok + outTok
	}
	return model.TokenUsage{
		InputTokens:       inTok,
		OutputTokens:      outTok,
		CachedInputTokens: cached,
		TotalTokens:       total,
	}, true
}

func codexParentID(payload gjson.Result) string {
	if p := strings.TrimSpace(payload.Get("source.subagent.thread_spawn.parent_thread_id").Str); p != "" {
		return p
	}
	if p := strings.TrimSpace(payload.Get("forked_from_id").Str); p != "" {
		return p
	}
	return ""
}
