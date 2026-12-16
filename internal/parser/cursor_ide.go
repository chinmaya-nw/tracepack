package parser

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

const (
	cursorIDEComposerPrefix = "composerData:"
	cursorIDEBubblePrefix   = "bubbleId:"
	cursorIDEHeaderPrefix   = "composerConvHeaders:"
)

type cursorIDEComposerHeader struct {
	BubbleID string `json:"bubbleId"`
	Type     int    `json:"type"`
}

type cursorIDEGitBranch struct {
	BranchName        string `json:"branchName"`
	LastInteractionAt int64  `json:"lastInteractionAt"`
}

type cursorIDEGitRepo struct {
	RepoPath string               `json:"repoPath"`
	Branches []cursorIDEGitBranch `json:"branches"`
}

type cursorIDEComposerDoc struct {
	Headers   []cursorIDEComposerHeader `json:"fullConversationHeadersOnly"`
	HeaderLog struct {
		Count      int `json:"count"`
		ChunkCount int `json:"chunkCount"`
	} `json:"headerLog"`
	Name                string `json:"name"`
	CreatedAt           int64  `json:"createdAt"`
	LastUpdatedAt       int64  `json:"lastUpdatedAt"`
	WorkspaceIdentifier struct {
		URI struct {
			FSPath string `json:"fsPath"`
		} `json:"uri"`
	} `json:"workspaceIdentifier"`
	TrackedGitRepos []cursorIDEGitRepo `json:"trackedGitRepos"`
}

type cursorIDEToolFormerData struct {
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	RawArgs    string          `json:"rawArgs"`
	Result     json.RawMessage `json:"result"`
}

type cursorIDEBubble struct {
	Type           int                      `json:"type"`
	Text           string                   `json:"text"`
	CreatedAt      string                   `json:"createdAt"`
	ModelInfo      struct {
		ModelName string `json:"modelName"`
	} `json:"modelInfo"`
	Thinking struct {
		Text string `json:"text"`
	} `json:"thinking"`
	ToolFormerData *cursorIDEToolFormerData `json:"toolFormerData"`
}

// ParseCursorIDEDB reads Cursor IDE's globalStorage/state.vscdb in read-only mode
// (pure-Go modernc.org/sqlite, no CGO required) and returns sessions matching folders.
// Schema handling adapted from kenn-io/agentsview (MIT License).
func ParseCursorIDEDB(
	ctx context.Context,
	dbPath string,
	workspaceMap map[string]string, // optional composerID -> workspace fsPath from workspaceStorage
	folders *matcher.Set,
	requireMatch bool,
) ([]*model.Session, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	dsn := sqliteReadOnlyDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open cursor IDE db %s: %w", dbPath, err)
	}
	defer db.Close()

	// Verify cursorDiskKV table exists (older/empty DBs may not have it).
	var tableName string
	err = db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='cursorDiskKV'`).Scan(&tableName)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect cursor IDE db %s: %w", dbPath, err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read tx on %s: %w", dbPath, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT key, value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key`,
		cursorIDEComposerPrefix, "composerData;",
	)
	if err != nil {
		return nil, fmt.Errorf("query cursor IDE composers: %w", err)
	}

	type composerEntry struct {
		id  string
		doc cursorIDEComposerDoc
	}
	var candidates []composerEntry

	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if len(raw) == 0 {
			continue
		}
		var doc cursorIDEComposerDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		id := strings.TrimPrefix(key, cursorIDEComposerPrefix)
		if id == "" {
			continue
		}
		cwd := resolveCursorIDECwd(doc, workspaceMap[id])
		if requireMatch && folders != nil && !folders.MatchesCwd(cwd) {
			continue
		}
		candidates = append(candidates, composerEntry{id: id, doc: doc})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	var sessions []*model.Session
	for _, cand := range candidates {
		headers := cand.doc.Headers
		if len(headers) == 0 && cand.doc.HeaderLog.Count > 0 {
			loaded, err := loadCursorIDEHeaderChunks(ctx, tx, cand.id, cand.doc.HeaderLog.ChunkCount)
			if err == nil {
				headers = loaded
			}
		}
		if len(headers) == 0 {
			continue
		}

		var messages []model.Message
		var modelName string
		ordinal := 0
		for _, hdr := range headers {
			if hdr.BubbleID == "" {
				continue
			}
			var rawBubble []byte
			err := tx.QueryRowContext(ctx,
				`SELECT value FROM cursorDiskKV WHERE key = ?`,
				cursorIDEBubblePrefix+cand.id+":"+hdr.BubbleID,
			).Scan(&rawBubble)
			if err != nil || len(rawBubble) == 0 {
				continue
			}
			var b cursorIDEBubble
			if err := json.Unmarshal(rawBubble, &b); err != nil {
				continue
			}
			msg, ok := cursorIDEBubbleToMessage(ordinal, b)
			if !ok {
				continue
			}
			if modelName == "" && msg.Model != "" {
				modelName = msg.Model
			}
			messages = append(messages, msg)
			ordinal++
		}
		if len(messages) == 0 {
			continue
		}

		cwd := resolveCursorIDECwd(cand.doc, workspaceMap[cand.id])
		project := ""
		if folders != nil && cwd != "" {
			project = folders.ProjectForCwd(cwd)
		} else if cwd != "" {
			project = filepath.Base(cwd)
		}

		title := strings.TrimSpace(cand.doc.Name)
		if title == "" {
			for _, m := range messages {
				if m.Role == "user" && m.Content != "" {
					title = truncateTitle(m.Content, 160)
					break
				}
			}
		}

		startedAt := msToTime(cand.doc.CreatedAt)
		endedAt := msToTime(cand.doc.LastUpdatedAt)
		mStart, mEnd := messageTimeBounds(messages, time.Time{})
		if startedAt.IsZero() {
			startedAt = mStart
		}
		if endedAt.IsZero() {
			endedAt = mEnd
		}
		if endedAt.IsZero() {
			endedAt = startedAt
		}

		sessions = append(sessions, &model.Session{
			ID:         cand.id,
			Agent:      model.AgentCursorIDE,
			Title:      title,
			Project:    project,
			Cwd:        cwd,
			GitBranch:  cursorIDELatestBranch(cand.doc.TrackedGitRepos),
			Model:      modelName,
			StartedAt:  startedAt,
			EndedAt:    endedAt,
			SourcePath: dbPath,
			Messages:   messages,
		})
	}
	return sessions, nil
}

// BuildCursorWorkspaceMap scans Cursor's User/workspaceStorage/<hash>/ directories
// to map composer IDs to their workspace folder path (used as a fallback when
// composerData rows do not inline workspaceIdentifier).
func BuildCursorWorkspaceMap(ctx context.Context, cursorUserDir string) map[string]string {
	result := make(map[string]string)
	wsRoot := filepath.Join(cursorUserDir, "workspaceStorage")
	entries, err := os.ReadDir(wsRoot)
	if err != nil {
		return result
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		wsDir := filepath.Join(wsRoot, entry.Name())
		wsPath := readCursorWorkspaceJSON(filepath.Join(wsDir, "workspace.json"))
		if wsPath == "" {
			continue
		}
		stateDB := filepath.Join(wsDir, "state.vscdb")
		if _, err := os.Stat(stateDB); err != nil {
			continue
		}
		for _, id := range readWorkspaceComposerIDs(ctx, stateDB) {
			if _, exists := result[id]; !exists {
				result[id] = wsPath
			}
		}
	}
	return result
}

func readCursorWorkspaceJSON(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Folder string `json:"folder"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Folder == "" {
		return ""
	}
	if !strings.HasPrefix(doc.Folder, "file://") {
		return doc.Folder
	}
	u, err := url.Parse(doc.Folder)
	if err != nil {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		p = u.Path
	}
	// Handle Windows file:///C:/... URIs cleanly.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}

func readWorkspaceComposerIDs(ctx context.Context, dbPath string) []string {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return nil
	}
	defer db.Close()

	var raw []byte
	err = db.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key = 'composer.composerData'`).Scan(&raw)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var doc struct {
		AllComposers []struct {
			ComposerID string `json:"composerId"`
		} `json:"allComposers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	ids := make([]string, 0, len(doc.AllComposers))
	for _, c := range doc.AllComposers {
		if c.ComposerID != "" {
			ids = append(ids, c.ComposerID)
		}
	}
	return ids
}

func loadCursorIDEHeaderChunks(ctx context.Context, tx *sql.Tx, composerID string, chunkCount int) ([]cursorIDEComposerHeader, error) {
	prefix := cursorIDEHeaderPrefix + composerID + ":"
	end := fmt.Sprintf("%s%06d", prefix, chunkCount)
	rows, err := tx.QueryContext(ctx,
		`SELECT value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key`,
		prefix, end,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var headers []cursorIDEComposerHeader
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var part []cursorIDEComposerHeader
		if len(raw) > 0 && json.Unmarshal(raw, &part) == nil {
			headers = append(headers, part...)
		}
	}
	return headers, rows.Err()
}

func cursorIDEBubbleToMessage(ordinal int, b cursorIDEBubble) (model.Message, bool) {
	text := strings.TrimSpace(b.Text)
	thinking := strings.TrimSpace(b.Thinking.Text)
	msg := model.Message{
		Ordinal:   ordinal,
		Timestamp: parseISO8601(b.CreatedAt),
		Model:     strings.TrimSpace(b.ModelInfo.ModelName),
	}

	switch b.Type {
	case 1: // user
		if text == "" {
			return model.Message{}, false
		}
		msg.Role = "user"
		msg.Content = text
		return msg, true

	case 2: // assistant
		msg.Role = "assistant"
		msg.Content = text
		msg.Thinking = thinking
		if b.ToolFormerData != nil && b.ToolFormerData.Name != "" {
			tfd := b.ToolFormerData
			msg.ToolCalls = []model.ToolCall{{
				ID:        tfd.ToolCallID,
				Name:      tfd.Name,
				InputJSON: tfd.RawArgs,
			}}
			if resText := decodeRawResult(tfd.Result); resText != "" {
				msg.ToolResults = []model.ToolResult{{
					ToolCallID: tfd.ToolCallID,
					Content:    resText,
				}}
			}
		}
		if msg.Content == "" && msg.Thinking == "" && len(msg.ToolCalls) == 0 {
			return model.Message{}, false
		}
		return msg, true

	default:
		return model.Message{}, false
	}
}

func decodeRawResult(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return trimmed
}

func resolveCursorIDECwd(doc cursorIDEComposerDoc, fallback string) string {
	if p := strings.TrimSpace(doc.WorkspaceIdentifier.URI.FSPath); p != "" {
		return p
	}
	if len(doc.TrackedGitRepos) > 0 && strings.TrimSpace(doc.TrackedGitRepos[0].RepoPath) != "" {
		return strings.TrimSpace(doc.TrackedGitRepos[0].RepoPath)
	}
	return strings.TrimSpace(fallback)
}

func cursorIDELatestBranch(repos []cursorIDEGitRepo) string {
	var branch string
	var latest int64
	for _, r := range repos {
		for _, b := range r.Branches {
			if b.BranchName == "" {
				continue
			}
			if branch == "" || b.LastInteractionAt > latest {
				branch = b.BranchName
				latest = b.LastInteractionAt
			}
		}
	}
	return branch
}

func sqliteReadOnlyDSN(dbPath string) string {
	slashed := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := &url.URL{
		Scheme: "file",
		Path:   slashed,
	}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_pragma", "busy_timeout(3000)")
	u.RawQuery = q.Encode()
	return u.String()
}

func msToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
