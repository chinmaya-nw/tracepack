package parser

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	_ "modernc.org/sqlite"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// DiscoverOpenCode reads OpenCode's local SQLite store (~/.local/share/opencode/opencode.db)
// supporting both v1 (session/message/part) and v2 (session_v2/session_message/session_part) schemas.
// Schema handling adapted from kenn-io/agentsview (MIT License).
func DiscoverOpenCode(
	ctx context.Context,
	openCodeDir string,
	folders *matcher.Set,
	requireMatch bool,
) ([]*model.Session, []string) {
	dbPath := filepath.Join(openCodeDir, "opencode.db")
	if !fileExists(dbPath) {
		return nil, nil
	}
	sessions, err := ParseOpenCodeDB(ctx, dbPath, folders, requireMatch)
	if err != nil {
		return nil, []string{fmt.Sprintf("opencode %s: %v", dbPath, err)}
	}
	return sessions, nil
}

// ParseOpenCodeDB extracts matching OpenCode sessions from opencode.db in read-only mode.
func ParseOpenCodeDB(
	ctx context.Context,
	dbPath string,
	folders *matcher.Set,
	requireMatch bool,
) ([]*model.Session, error) {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, err
	}
	defer db.Close()

	hasV2 := sqliteTableExists(ctx, db, "session_v2")
	hasV1 := sqliteTableExists(ctx, db, "session")
	if !hasV2 && !hasV1 {
		return nil, nil
	}

	seen := make(map[string]bool)
	var sessions []*model.Session

	if hasV2 && sqliteTableExists(ctx, db, "session_message") {
		v2Sessions, err := loadOpenCodeV2Sessions(ctx, db, dbPath, folders, requireMatch)
		if err != nil {
			return nil, err
		}
		for _, s := range v2Sessions {
			seen[s.ID] = true
			sessions = append(sessions, s)
		}
	}

	if hasV1 && sqliteTableExists(ctx, db, "message") {
		v1Sessions, err := loadOpenCodeV1Sessions(ctx, db, dbPath, folders, requireMatch, seen)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, v1Sessions...)
	}

	return sessions, nil
}

func loadOpenCodeV1Sessions(
	ctx context.Context,
	db *sql.DB,
	dbPath string,
	folders *matcher.Set,
	requireMatch bool,
	skip map[string]bool,
) ([]*model.Session, error) {
	hasPart := sqliteTableExists(ctx, db, "part")
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(parent_id, ''), COALESCE(title, ''), COALESCE(directory, ''), COALESCE(time_created, 0), COALESCE(time_updated, 0) FROM session ORDER BY time_created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type metaRow struct {
		id, parentID, title, dir string
		created, updated         int64
	}
	var metas []metaRow
	for rows.Next() {
		var r metaRow
		if err := rows.Scan(&r.id, &r.parentID, &r.title, &r.dir, &r.created, &r.updated); err != nil {
			return nil, err
		}
		if r.id == "" || skip[r.id] {
			continue
		}
		if requireMatch && folders != nil && !folders.MatchesCwd(r.dir) {
			continue
		}
		metas = append(metas, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var sessions []*model.Session
	for _, meta := range metas {
		partsByMsg := make(map[string][]string)
		if hasPart {
			pRows, err := db.QueryContext(ctx, `SELECT message_id, data FROM part WHERE session_id = ? ORDER BY id`, meta.id)
			if err == nil {
				for pRows.Next() {
					var msgID, data string
					if pRows.Scan(&msgID, &data) == nil {
						partsByMsg[msgID] = append(partsByMsg[msgID], data)
					}
				}
				_ = pRows.Close()
			}
		}

		mRows, err := db.QueryContext(ctx, `SELECT id, data, COALESCE(time_created, 0) FROM message WHERE session_id = ? ORDER BY time_created, id`, meta.id)
		if err != nil {
			continue
		}

		var messages []model.Message
		var total model.TokenUsage
		var modelName string
		ordinal := 0

		for mRows.Next() {
			var msgID, data string
			var createdMS int64
			if err := mRows.Scan(&msgID, &data, &createdMS); err != nil {
				continue
			}
			m, ok := parseOpenCodeMessageAndParts(data, partsByMsg[msgID], createdMS, ordinal)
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
		_ = mRows.Close()

		if len(messages) == 0 {
			continue
		}
		sessions = append(sessions, buildOpenCodeSession(
			meta.id, meta.parentID, meta.title, meta.dir, modelName, dbPath,
			msToTime(meta.created), msToTime(meta.updated), messages, total, folders,
		))
	}
	return sessions, nil
}

func loadOpenCodeV2Sessions(
	ctx context.Context,
	db *sql.DB,
	dbPath string,
	folders *matcher.Set,
	requireMatch bool,
) ([]*model.Session, error) {
	hasPart := sqliteTableExists(ctx, db, "session_part")
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(parent_id, ''), COALESCE(title, ''), COALESCE(directory, ''), COALESCE(time_created, 0), COALESCE(time_updated, 0) FROM session_v2 ORDER BY time_created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type metaRow struct {
		id, parentID, title, dir string
		created, updated         int64
	}
	var metas []metaRow
	for rows.Next() {
		var r metaRow
		if err := rows.Scan(&r.id, &r.parentID, &r.title, &r.dir, &r.created, &r.updated); err != nil {
			return nil, err
		}
		if r.id == "" {
			continue
		}
		if requireMatch && folders != nil && !folders.MatchesCwd(r.dir) {
			continue
		}
		metas = append(metas, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var sessions []*model.Session
	for _, meta := range metas {
		partsByMsg := make(map[string][]string)
		if hasPart {
			pRows, err := db.QueryContext(ctx, `SELECT message_id, data FROM session_part WHERE session_id = ? ORDER BY message_id, ordinal`, meta.id)
			if err == nil {
				for pRows.Next() {
					var msgID, data string
					if pRows.Scan(&msgID, &data) == nil {
						partsByMsg[msgID] = append(partsByMsg[msgID], data)
					}
				}
				_ = pRows.Close()
			}
		}

		mRows, err := db.QueryContext(ctx, `SELECT id, data, COALESCE(time_created, 0) FROM session_message WHERE session_id = ? ORDER BY time_created, id`, meta.id)
		if err != nil {
			continue
		}

		var messages []model.Message
		var total model.TokenUsage
		var modelName string
		ordinal := 0

		for mRows.Next() {
			var msgID, data string
			var createdMS int64
			if err := mRows.Scan(&msgID, &data, &createdMS); err != nil {
				continue
			}
			m, ok := parseOpenCodeMessageAndParts(data, partsByMsg[msgID], createdMS, ordinal)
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
		_ = mRows.Close()

		if len(messages) == 0 {
			continue
		}
		sessions = append(sessions, buildOpenCodeSession(
			meta.id, meta.parentID, meta.title, meta.dir, modelName, dbPath,
			msToTime(meta.created), msToTime(meta.updated), messages, total, folders,
		))
	}
	return sessions, nil
}

func parseOpenCodeMessageAndParts(msgData string, partDatas []string, createdMS int64, ordinal int) (model.Message, bool) {
	if !gjson.Valid(msgData) {
		return model.Message{}, false
	}
	obj := gjson.Parse(msgData)
	role := strings.ToLower(obj.Get("role").Str)
	if role != "user" && role != "assistant" {
		return model.Message{}, false
	}

	msg := model.Message{
		Ordinal:   ordinal,
		Role:      role,
		Timestamp: msToTime(createdMS),
		Model:     obj.Get("modelID").Str,
	}
	if msg.Model == "" {
		msg.Model = obj.Get("model.modelID").Str
	}

	var texts []string
	var thinkings []string

	// Inline text/content if present on message row.
	if c := obj.Get("content"); c.Exists() {
		if c.Type == gjson.String && strings.TrimSpace(c.Str) != "" {
			texts = append(texts, strings.TrimSpace(c.Str))
		} else if c.IsArray() {
			c.ForEach(func(_, part gjson.Result) bool {
				extractOpenCodePart(part, &texts, &thinkings, &msg)
				return true
			})
		}
	}
	// Separate part rows.
	for _, pd := range partDatas {
		if gjson.Valid(pd) {
			extractOpenCodePart(gjson.Parse(pd), &texts, &thinkings, &msg)
		}
	}

	if tok := obj.Get("tokens"); tok.IsObject() {
		u := model.TokenUsage{
			InputTokens:       tok.Get("input").Int(),
			OutputTokens:      tok.Get("output").Int() + tok.Get("reasoning").Int(),
			CachedInputTokens: tok.Get("cache.read").Int(),
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		if u.TotalTokens > 0 || u.CachedInputTokens > 0 {
			msg.Usage = &u
		}
	}

	msg.Content = strings.TrimSpace(strings.Join(texts, "\n\n"))
	msg.Thinking = strings.TrimSpace(strings.Join(thinkings, "\n\n"))
	if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
		return model.Message{}, false
	}
	return msg, true
}

func extractOpenCodePart(part gjson.Result, texts, thinkings *[]string, msg *model.Message) {
	switch part.Get("type").Str {
	case "text":
		if t := strings.TrimSpace(part.Get("text").Str); t != "" {
			*texts = append(*texts, t)
		}
	case "reasoning":
		if t := strings.TrimSpace(part.Get("text").Str); t != "" {
			*thinkings = append(*thinkings, t)
		}
	case "tool":
		name := part.Get("tool").Str
		if name == "" {
			name = part.Get("name").Str
		}
		if name == "" {
			return
		}
		callID := part.Get("callID").Str
		if callID == "" {
			callID = part.Get("id").Str
		}
		input := part.Get("state.input").Raw
		if input == "" {
			input = part.Get("input").Raw
		}
		msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{
			ID:        callID,
			Name:      name,
			InputJSON: input,
		})
		if out := part.Get("state.output").Str; out != "" {
			msg.ToolResults = append(msg.ToolResults, model.ToolResult{
				ToolCallID: callID,
				Content:    out,
				IsError:    strings.EqualFold(part.Get("state.status").Str, "error"),
			})
		} else if errMsg := part.Get("state.error").Str; errMsg != "" {
			msg.ToolResults = append(msg.ToolResults, model.ToolResult{
				ToolCallID: callID,
				Content:    errMsg,
				IsError:    true,
			})
		}
	}
}

func buildOpenCodeSession(
	id, parentID, title, dir, modelName, dbPath string,
	startedAt, endedAt time.Time,
	messages []model.Message,
	total model.TokenUsage,
	folders *matcher.Set,
) *model.Session {
	title = strings.TrimSpace(title)
	if title == "" {
		for _, m := range messages {
			if m.Role == "user" && m.Content != "" {
				title = truncateTitle(m.Content, 160)
				break
			}
		}
	}
	project := ""
	if folders != nil && dir != "" {
		project = folders.ProjectForCwd(dir)
	} else if dir != "" {
		project = filepath.Base(dir)
	}
	if endedAt.IsZero() {
		endedAt = startedAt
	}
	return &model.Session{
		ID:              id,
		Agent:           model.AgentOpenCode,
		Title:           title,
		Project:         project,
		Cwd:             dir,
		Model:           modelName,
		ParentSessionID: parentID,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		SourcePath:      dbPath,
		Messages:        messages,
		Usage:           total,
	}
}

func sqliteTableExists(ctx context.Context, db *sql.DB, name string) bool {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&found)
	return err == nil && found == name
}

func resolveOpenCodeDirs(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var dirs []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		dirs = append(dirs, filepath.Join(xdg, "opencode"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "opencode"))
	}
	return dedupDirs(dirs)
}
