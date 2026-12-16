package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tidwall/gjson"
	"tracepack/internal/model"
)

const maxCursorTranscriptBytes = 25 << 20 // 25 MiB safety cap per file

// ParseCursorAgentFile parses a Cursor agent transcript (.jsonl or plain-text .txt)
// located under ~/.cursor/projects/<slug>/agent-transcripts/.
// Parsing logic adapted from kenn-io/agentsview (MIT License).
func ParseCursorAgentFile(path, project, cwd, parentID string, includeRaw bool) (*model.Session, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	if info.Size() > maxCursorTranscriptBytes {
		return nil, fmt.Errorf("cursor transcript %s exceeds %d MiB cap", path, maxCursorTranscriptBytes>>20)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(data)

	var messages []model.Message
	var rawExt string
	if isCursorJSONL(text) {
		messages = parseCursorJSONL(text)
		rawExt = ".jsonl"
	} else {
		messages = parseCursorPlainText(strings.Split(text, "\n"))
		rawExt = ".txt"
	}
	if len(messages) == 0 {
		return nil, nil
	}

	base := filepath.Base(path)
	sessionID := strings.TrimSuffix(base, filepath.Ext(base))

	var title string
	for _, m := range messages {
		if m.Role == "user" && m.Content != "" {
			title = truncateTitle(m.Content, 160)
			break
		}
	}

	startedAt, endedAt := messageTimeBounds(messages, info.ModTime().UTC())

	sess := &model.Session{
		ID:              sessionID,
		Agent:           model.AgentCursorAgent,
		Title:           title,
		Project:         project,
		Cwd:             cwd,
		ParentSessionID: parentID,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		SourcePath:      path,
		Messages:        messages,
		RawExt:          rawExt,
	}
	if includeRaw {
		sess.RawBytes = data
	}
	return sess, nil
}

func isCursorJSONL(data string) bool {
	trimmed := strings.TrimLeft(data, " \t\r\n")
	if trimmed == "" {
		return false
	}
	line := trimmed
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		line = trimmed[:idx]
	}
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "{") && gjson.Valid(line)
}

func parseCursorJSONL(data string) []model.Message {
	lines := strings.Split(data, "\n")
	var messages []model.Message
	ordinal := 0

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || !gjson.Valid(line) {
			continue
		}
		role := gjson.Get(line, "role").Str
		if role != "user" && role != "assistant" {
			continue
		}
		content := gjson.Get(line, "message.content")
		if !content.Exists() {
			content = gjson.Get(line, "content")
		}
		if !content.Exists() {
			continue
		}

		msg := model.Message{
			Ordinal: ordinal,
			Role:    role,
		}
		if ts := parseISO8601(gjson.Get(line, "timestamp").Str); !ts.IsZero() {
			msg.Timestamp = ts
		}
		if m := gjson.Get(line, "message.model").Str; m != "" {
			msg.Model = m
		}

		if role == "user" {
			text, ts := extractCursorJSONLUserContent(content)
			msg.Content = strings.TrimSpace(text)
			if !ts.IsZero() && msg.Timestamp.IsZero() {
				msg.Timestamp = ts
			}
			// User messages in Anthropic JSONL format can also hold tool_result blocks.
			if content.IsArray() {
				content.ForEach(func(_, block gjson.Result) bool {
					if block.Get("type").Str == "tool_result" {
						msg.ToolResults = append(msg.ToolResults, model.ToolResult{
							ToolCallID: block.Get("tool_use_id").Str,
							Content:    extractAnthropicToolResult(block.Get("content")),
							IsError:    block.Get("is_error").Bool(),
						})
					}
					return true
				})
			}
		} else {
			extractAnthropicAssistantContent(content, &msg)
		}

		if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
			continue
		}
		messages = append(messages, msg)
		ordinal++
	}
	return messages
}

func extractCursorJSONLUserContent(content gjson.Result) (string, time.Time) {
	if content.Type == gjson.String {
		return extractCursorUserText(content.Str)
	}
	if !content.IsArray() {
		return "", time.Time{}
	}
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str == "text" {
			if t := block.Get("text").Str; t != "" {
				parts = append(parts, t)
			}
		}
		return true
	})
	if len(parts) == 0 {
		return "", time.Time{}
	}
	return extractCursorUserText(strings.Join(parts, "\n"))
}

func extractAnthropicAssistantContent(content gjson.Result, msg *model.Message) {
	if content.Type == gjson.String {
		msg.Content = strings.TrimSpace(content.Str)
		return
	}
	if !content.IsArray() {
		return
	}
	var texts []string
	var thinkings []string
	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "text":
			if t := strings.TrimSpace(block.Get("text").Str); t != "" {
				texts = append(texts, t)
			}
		case "thinking":
			if t := strings.TrimSpace(block.Get("thinking").Str); t != "" {
				thinkings = append(thinkings, t)
			} else if t := strings.TrimSpace(block.Get("text").Str); t != "" {
				thinkings = append(thinkings, t)
			}
		case "tool_use":
			name := block.Get("name").Str
			if name != "" {
				msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
					ID:        block.Get("id").Str,
					Name:      name,
					InputJSON: block.Get("input").Raw,
				})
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
	msg.Content = strings.TrimSpace(strings.Join(texts, "\n\n"))
	msg.Thinking = strings.TrimSpace(strings.Join(thinkings, "\n\n"))
}

func extractAnthropicToolResult(res gjson.Result) string {
	if !res.Exists() {
		return ""
	}
	if res.Type == gjson.String {
		return res.Str
	}
	if res.IsArray() {
		var parts []string
		res.ForEach(func(_, item gjson.Result) bool {
			if t := item.Get("text").Str; t != "" {
				parts = append(parts, t)
			} else if item.Type == gjson.String {
				parts = append(parts, item.Str)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	return res.Raw
}

type cursorPlainBlock struct {
	role  string
	lines []string
}

func parseCursorPlainText(lines []string) []model.Message {
	var blocks []cursorPlainBlock
	var cur *cursorPlainBlock
	for _, line := range lines {
		trimmed := strings.TrimRightFunc(line, unicode.IsSpace)
		if trimmed == "user:" || trimmed == "assistant:" {
			if cur != nil {
				blocks = append(blocks, *cur)
			}
			role := "user"
			if trimmed == "assistant:" {
				role = "assistant"
			}
			cur = &cursorPlainBlock{role: role}
			continue
		}
		if cur != nil {
			cur.lines = append(cur.lines, line)
		}
	}
	if cur != nil {
		blocks = append(blocks, *cur)
	}

	messages := make([]model.Message, 0, len(blocks))
	ordinal := 0
	for _, blk := range blocks {
		raw := strings.Join(blk.lines, "\n")
		msg := model.Message{
			Ordinal: ordinal,
			Role:    blk.role,
		}
		if blk.role == "user" {
			content, ts := extractCursorUserText(raw)
			msg.Content = strings.TrimSpace(content)
			msg.Timestamp = ts
		} else {
			parseCursorPlainAssistant(blk.lines, &msg)
		}
		if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 {
			continue
		}
		messages = append(messages, msg)
		ordinal++
	}
	return messages
}

func parseCursorPlainAssistant(lines []string, msg *model.Message) {
	var textParts []string
	var thinkParts []string

	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "[Thinking]") {
			var body []string
			if rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "[Thinking]")); rest != "" {
				body = append(body, rest)
			}
			i++
			for i < len(lines) && isCursorIndentedOrEmpty(lines[i]) {
				body = append(body, strings.TrimSpace(lines[i]))
				i++
			}
			if joined := strings.TrimSpace(strings.Join(body, "\n")); joined != "" {
				thinkParts = append(thinkParts, joined)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "[Tool call]") {
			name := strings.TrimSpace(strings.TrimPrefix(trimmed, "[Tool call]"))
			var body []string
			i++
			for i < len(lines) && isCursorIndentedOrEmpty(lines[i]) {
				body = append(body, strings.TrimSpace(lines[i]))
				i++
			}
			msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
				Name:      name,
				InputJSON: strings.TrimSpace(strings.Join(body, "\n")),
			})
			continue
		}
		if strings.HasPrefix(trimmed, "[Tool result]") {
			var body []string
			if rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "[Tool result]")); rest != "" {
				body = append(body, rest)
			}
			i++
			for i < len(lines) && isCursorIndentedOrEmpty(lines[i]) {
				body = append(body, strings.TrimSpace(lines[i]))
				i++
			}
			msg.ToolResults = append(msg.ToolResults, model.ToolResult{
				Content: strings.TrimSpace(strings.Join(body, "\n")),
			})
			continue
		}
		textParts = append(textParts, lines[i])
		i++
	}

	msg.Content = strings.TrimSpace(strings.Join(textParts, "\n"))
	msg.Thinking = strings.TrimSpace(strings.Join(thinkParts, "\n\n"))
}

func isCursorIndentedOrEmpty(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "[Thinking]") || strings.HasPrefix(trimmed, "[Tool call]") || strings.HasPrefix(trimmed, "[Tool result]") {
		return false
	}
	return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
}

var cursorTimestampRe = regexp.MustCompile(
	`^<timestamp>(Monday|Tuesday|Wednesday|Thursday|Friday|Saturday|Sunday), (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [0-9]{1,2}, [0-9]{4}, [0-9]{1,2}:[0-9]{2} (AM|PM) \(UTC([+-])[0-9]{1,2}(?::[0-9]{2})?\)</timestamp>`,
)

func extractCursorUserText(text string) (string, time.Time) {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	var ts time.Time
	if m := cursorTimestampRe.FindStringSubmatch(trimmed); len(m) > 0 {
		if parsed, ok := parseCursorTimestampTag(m[0]); ok {
			ts = parsed
			trimmed = strings.TrimLeft(trimmed[len(m[0]):], " \t\r\n")
		}
	}
	if start := strings.Index(trimmed, "<user_query>"); start >= 0 {
		after := trimmed[start+len("<user_query>"):]
		if end := strings.Index(after, "</user_query>"); end >= 0 {
			return strings.TrimSpace(after[:end]), ts
		}
	}
	return strings.TrimSpace(trimmed), ts
}

func parseCursorTimestampTag(tag string) (time.Time, bool) {
	dateText := strings.TrimSuffix(strings.TrimPrefix(tag, "<timestamp>"), "</timestamp>")
	zoneStart := strings.LastIndex(dateText, " (UTC")
	if zoneStart < 0 {
		return time.Time{}, false
	}
	localText := dateText[:zoneStart]
	zoneText := strings.TrimSuffix(dateText[zoneStart+len(" (UTC"):], ")")
	parsed, err := time.Parse("Monday, Jan 2, 2006, 3:04 PM", localText)
	if err != nil || len(zoneText) < 2 {
		return time.Time{}, false
	}
	sign := 1
	if zoneText[0] == '-' {
		sign = -1
	}
	parts := strings.SplitN(zoneText[1:], ":", 2)
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour > 23 {
		return time.Time{}, false
	}
	minute := 0
	if len(parts) == 2 {
		minute, err = strconv.Atoi(parts[1])
		if err != nil || minute > 59 {
			return time.Time{}, false
		}
	}
	offset := sign * (hour*3600 + minute*60)
	return time.Date(
		parsed.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), 0, 0,
		time.FixedZone("Cursor", offset),
	).UTC(), true
}
