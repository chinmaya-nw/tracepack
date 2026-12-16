package parser

import (
	"crypto/sha256"
	"encoding/hex"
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

// DiscoverGemini scans a Gemini CLI root (~/.gemini) for sessions under
// tmp/<project-hash-or-alias>/chats/session-*.{json,jsonl} matching folders.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverGemini(
	geminiDir string,
	folders *matcher.Set,
	requireMatch bool,
	includeRaw bool,
) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	tmpDir := filepath.Join(geminiDir, "tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil, nil
	}

	dirToPath := buildGeminiDirToPathMap(geminiDir, folders)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()
		projDir := filepath.Join(tmpDir, dirName)
		chatsDir := filepath.Join(projDir, "chats")
		if !dirExists(chatsDir) {
			continue
		}

		// Resolve workspace path via .project_root sidecar, projects.json, or SHA-256 of input folders.
		cwd := readGeminiProjectRootFile(filepath.Join(projDir, ".project_root"))
		if cwd == "" {
			cwd = dirToPath[dirName]
		}
		if requireMatch && folders != nil && !folders.MatchesCwd(cwd) {
			continue
		}

		chatFiles, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		for _, cf := range chatFiles {
			if cf.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(cf.Name()))
			if ext != ".json" && ext != ".jsonl" {
				continue
			}
			fullPath := filepath.Join(chatsDir, cf.Name())
			s, parseErr := ParseGeminiFile(fullPath, cwd, folders, includeRaw)
			if parseErr != nil {
				warnings = append(warnings, fmt.Sprintf("gemini %s: %v", cf.Name(), parseErr))
				continue
			}
			if s != nil {
				sessions = append(sessions, s)
			}
		}
	}
	return sessions, warnings
}

// ParseGeminiFile parses a Gemini CLI session JSON or JSONL file.
func ParseGeminiFile(path, cwd string, folders *matcher.Set, includeRaw bool) (*model.Session, error) {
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

	var (
		sessionID   string
		summary     string
		startedAt   time.Time
		endedAt     time.Time
		rawMessages []gjson.Result
	)

	if gjson.ValidBytes(data) {
		root := gjson.ParseBytes(data)
		if root.IsObject() && (root.Get("messages").IsArray() || root.Get("sessionId").Exists()) {
			sessionID = root.Get("sessionId").Str
			summary = strings.TrimSpace(root.Get("summary").Str)
			startedAt = parseISO8601(root.Get("startTime").Str)
			endedAt = parseISO8601(root.Get("lastUpdated").Str)
			root.Get("messages").ForEach(func(_, m gjson.Result) bool {
				rawMessages = append(rawMessages, m)
				return true
			})
		}
	}

	if len(rawMessages) == 0 {
		// Fallback to JSONL representation (newer Gemini CLI versions).
		for _, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || !gjson.Valid(line) {
				continue
			}
			obj := gjson.Parse(line)
			if sessionID == "" {
				sessionID = obj.Get("sessionId").Str
			}
			if summary == "" {
				summary = strings.TrimSpace(obj.Get("summary").Str)
			}
			if obj.Get("type").Exists() || obj.Get("content").Exists() {
				rawMessages = append(rawMessages, obj)
			}
		}
	}

	var (
		messages  []model.Message
		total     model.TokenUsage
		modelName string
		ordinal   int
	)

	for _, rm := range rawMessages {
		m, ok := parseGeminiMessageItem(rm, ordinal)
		if !ok {
			continue
		}
		if modelName == "" && m.Model != "" {
			modelName = m.Model
		}
		if m.Usage != nil {
			total.Add(*m.Usage)
		}
		messages = append(messages, m)
		ordinal++
	}
	if len(messages) == 0 {
		return nil, nil
	}

	if sessionID == "" {
		base := filepath.Base(path)
		sessionID = strings.TrimSuffix(base, filepath.Ext(base))
	}

	title := summary
	if title == "" {
		for _, m := range messages {
			if m.Role == "user" && m.Content != "" {
				title = truncateTitle(m.Content, 160)
				break
			}
		}
	}

	mStart, mEnd := messageTimeBounds(messages, info.ModTime().UTC())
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
		ID:         sessionID,
		Agent:      model.AgentGemini,
		Title:      title,
		Project:    project,
		Cwd:        cwd,
		Model:      modelName,
		StartedAt:  startedAt,
		EndedAt:    endedAt,
		SourcePath: path,
		Messages:   messages,
		Usage:      total,
		RawExt:     filepath.Ext(path),
	}
	if includeRaw {
		sess.RawBytes = data
	}
	return sess, nil
}

func parseGeminiMessageItem(rm gjson.Result, ordinal int) (model.Message, bool) {
	msgType := strings.ToLower(rm.Get("type").Str)
	var role string
	switch msgType {
	case "user":
		role = "user"
	case "gemini", "model", "assistant":
		role = "assistant"
	case "info", "error", "system":
		role = "system"
	default:
		return model.Message{}, false
	}

	msg := model.Message{
		Ordinal:   ordinal,
		Role:      role,
		Timestamp: parseISO8601(rm.Get("timestamp").Str),
		Model:     rm.Get("model").Str,
		IsSystem:  role == "system",
	}

	// Content can be a string or an array of {text: ...} blocks.
	contentField := rm.Get("content")
	if contentField.Type == gjson.String {
		msg.Content = strings.TrimSpace(contentField.Str)
	} else if contentField.IsArray() {
		var parts []string
		contentField.ForEach(func(_, p gjson.Result) bool {
			if t := strings.TrimSpace(p.Get("text").Str); t != "" {
				parts = append(parts, t)
			}
			return true
		})
		msg.Content = strings.TrimSpace(strings.Join(parts, "\n"))
	}

	// Thoughts array.
	if thoughts := rm.Get("thoughts"); thoughts.IsArray() {
		var tParts []string
		thoughts.ForEach(func(_, th gjson.Result) bool {
			desc := strings.TrimSpace(th.Get("description").Str)
			subj := strings.TrimSpace(th.Get("subject").Str)
			if subj != "" && desc != "" {
				tParts = append(tParts, subj+": "+desc)
			} else if desc != "" {
				tParts = append(tParts, desc)
			}
			return true
		})
		msg.Thinking = strings.Join(tParts, "\n\n")
	}

	// Tool calls array (with inline results).
	if tcs := rm.Get("toolCalls"); tcs.IsArray() {
		tcs.ForEach(func(_, tc gjson.Result) bool {
			name := tc.Get("name").Str
			if name == "" {
				return true
			}
			id := tc.Get("id").Str
			msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
				ID:        id,
				Name:      name,
				InputJSON: tc.Get("args").Raw,
			})
			if res := tc.Get("result"); res.Exists() && res.Raw != "null" && res.Raw != "" {
				resText := res.Raw
				if res.Type == gjson.String {
					resText = res.Str
				}
				msg.ToolResults = append(msg.ToolResults, model.ToolResult{
					ToolCallID: id,
					Content:    resText,
					IsError:    strings.EqualFold(tc.Get("status").Str, "error"),
				})
			}
			return true
		})
	}

	if tok := rm.Get("tokens"); tok.IsObject() {
		u := model.TokenUsage{
			InputTokens:       tok.Get("input").Int(),
			OutputTokens:      tok.Get("output").Int() + tok.Get("thoughts").Int(),
			CachedInputTokens: tok.Get("cached").Int(),
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		if u.TotalTokens > 0 || u.CachedInputTokens > 0 {
			msg.Usage = &u
		}
	}

	if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
		return model.Message{}, false
	}
	return msg, true
}

func buildGeminiDirToPathMap(geminiDir string, folders *matcher.Set) map[string]string {
	m := make(map[string]string)

	// Hash all user input folders directly so we match even without projects.json.
	if folders != nil {
		for _, f := range folders.Folders {
			for _, p := range []string{f.Abs, f.Canonical} {
				h := sha256Hex(p)
				m[h] = p
			}
		}
	}

	// Parse ~/.gemini/projects.json (absPath -> alias).
	if data, err := os.ReadFile(filepath.Join(geminiDir, "projects.json")); err == nil {
		var pf struct {
			Projects map[string]string `json:"projects"`
		}
		if json.Unmarshal(data, &pf) == nil {
			for absPath, alias := range pf.Projects {
				m[sha256Hex(absPath)] = absPath
				if alias != "" {
					m[alias] = absPath
				}
			}
		}
	}

	// Parse ~/.gemini/trustedFolders.json.
	if data, err := os.ReadFile(filepath.Join(geminiDir, "trustedFolders.json")); err == nil {
		var tf struct {
			TrustedFolders []string `json:"trustedFolders"`
		}
		if json.Unmarshal(data, &tf) == nil {
			for _, p := range tf.TrustedFolders {
				if _, exists := m[sha256Hex(p)]; !exists {
					m[sha256Hex(p)] = p
				}
			}
		}
	}

	return m
}

func readGeminiProjectRootFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
