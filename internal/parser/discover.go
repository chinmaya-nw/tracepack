package parser

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

// DiscoverOptions controls where and how sessions are discovered and filtered.
type DiscoverOptions struct {
	Folders            *matcher.Set
	Agents             []model.AgentType
	Since              time.Time
	Until              time.Time
	IncludeRaw         bool
	CodexDirs          []string // optional override for ~/.codex
	CursorProjectsDirs []string // optional override for ~/.cursor/projects
	CursorUserDirs     []string // optional override for Cursor User dir (containing globalStorage/state.vscdb)
	ClaudeProjectsDirs []string // optional override for ~/.claude/projects
	AntigravityDirs    []string // optional override for ~/.gemini/antigravity and ~/.gemini/antigravity-cli
	GeminiDirs         []string // optional override for ~/.gemini
	CopilotDirs        []string // optional override for ~/.copilot
	VSCodeUserDirs     []string // optional override for VS Code User dir (workspaceStorage/*/chatSessions)
	OpenCodeDirs       []string // optional override for ~/.local/share/opencode
	ClineDirs          []string // optional override for ~/.cline/data/sessions
}

// DiscoverResult holds discovered sessions plus non-fatal warnings encountered during scanning.
type DiscoverResult struct {
	Sessions []*model.Session
	Warnings []string
}

// Discover finds and parses all matching agent sessions for the user's input folders.
func Discover(ctx context.Context, opts DiscoverOptions) (*DiscoverResult, error) {
	if opts.Folders == nil || len(opts.Folders.Folders) == 0 {
		return nil, fmt.Errorf("at least one input folder is required")
	}

	enabled := make(map[model.AgentType]bool, len(model.AllAgents))
	if len(opts.Agents) == 0 {
		for _, a := range model.AllAgents {
			enabled[a] = true
		}
	} else {
		for _, a := range opts.Agents {
			enabled[a] = true
		}
	}

	res := &DiscoverResult{}
	seen := make(map[string]struct{})
	addSession := func(s *model.Session) {
		if s == nil || len(s.Messages) == 0 {
			return
		}
		if !inDateWindow(s, opts.Since, opts.Until) {
			return
		}
		key := string(s.Agent) + "::" + s.ID
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		res.Sessions = append(res.Sessions, s)
	}

	// 1. Direct trace directories passed explicitly as folder inputs.
	for _, f := range opts.Folders.Folders {
		if !f.IsTraceStore {
			continue
		}
		sessions, warnings := scanDirectTraceDir(ctx, f.Canonical, enabled, opts.IncludeRaw)
		res.Warnings = append(res.Warnings, warnings...)
		for _, s := range sessions {
			addSession(s)
		}
	}

	// 2. Codex sessions (~/.codex/sessions and ~/.codex/archived_sessions).
	if enabled[model.AgentCodex] {
		for _, root := range resolveCodexRoots(opts.CodexDirs) {
			for _, sub := range []string{"sessions", "archived_sessions"} {
				dir := filepath.Join(root, sub)
				if !dirExists(dir) {
					continue
				}
				walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
						return nil
					}
					s, parseErr := ParseCodexFile(path, opts.Folders, true, opts.IncludeRaw)
					if parseErr != nil {
						res.Warnings = append(res.Warnings, fmt.Sprintf("codex %s: %v", filepath.Base(path), parseErr))
						return nil
					}
					addSession(s)
					return nil
				})
				if walkErr != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("walk codex %s: %v", dir, walkErr))
				}
			}
		}
	}

	// 3. Cursor Agent transcripts (~/.cursor/projects/<slug>/agent-transcripts/).
	if enabled[model.AgentCursorAgent] {
		for _, projectsRoot := range resolveCursorProjectsRoots(opts.CursorProjectsDirs) {
			entries, err := os.ReadDir(projectsRoot)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				slug := entry.Name()
				if !opts.Folders.MatchesCursorSlug(slug) {
					continue
				}
				project, cwd := opts.Folders.ProjectForCursorSlug(slug)
				transcriptsDir := filepath.Join(projectsRoot, slug, "agent-transcripts")
				if !dirExists(transcriptsDir) {
					continue
				}
				sessions, warnings := scanCursorTranscriptsDir(transcriptsDir, project, cwd, opts.IncludeRaw)
				res.Warnings = append(res.Warnings, warnings...)
				for _, s := range sessions {
					addSession(s)
				}
			}
		}
	}

	// 4. Cursor IDE SQLite store (globalStorage/state.vscdb).
	if enabled[model.AgentCursorIDE] {
		for _, userDir := range resolveCursorUserDirs(opts.CursorUserDirs) {
			dbPath := filepath.Join(userDir, "globalStorage", "state.vscdb")
			if !fileExists(dbPath) {
				alt := filepath.Join(userDir, "state.vscdb")
				if fileExists(alt) {
					dbPath = alt
				} else {
					continue
				}
			}
			wsMap := BuildCursorWorkspaceMap(ctx, userDir)
			sessions, err := ParseCursorIDEDB(ctx, dbPath, wsMap, opts.Folders, true)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("cursor-ide %s: %v", dbPath, err))
				continue
			}
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 5. Claude Code transcripts (~/.claude/projects/<slug>/*.jsonl).
	if enabled[model.AgentClaude] {
		for _, projectsRoot := range resolveClaudeProjectsRoots(opts.ClaudeProjectsDirs) {
			entries, err := os.ReadDir(projectsRoot)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				slug := entry.Name()
				if !opts.Folders.MatchesClaudeSlug(slug) {
					continue
				}
				project, cwd := opts.Folders.ProjectForClaudeSlug(slug)
				projDir := filepath.Join(projectsRoot, slug)
				_ = filepath.WalkDir(projDir, func(path string, d fs.DirEntry, err error) error {
					if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
						return nil
					}
					s, parseErr := ParseClaudeFile(path, project, cwd, opts.Folders, false, opts.IncludeRaw)
					if parseErr != nil {
						res.Warnings = append(res.Warnings, fmt.Sprintf("claude %s: %v", filepath.Base(path), parseErr))
						return nil
					}
					addSession(s)
					return nil
				})
			}
		}
	}

	// 6. Google Antigravity IDE & CLI (~/.gemini/antigravity & ~/.gemini/antigravity-cli).
	if enabled[model.AgentAntigravity] {
		for _, root := range resolveAntigravityRoots(opts.AntigravityDirs) {
			sessions, warnings := DiscoverAntigravity(ctx, root, opts.Folders, true, opts.IncludeRaw)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 7. Gemini CLI (~/.gemini/tmp/<hash-or-alias>/chats/session-*.{json,jsonl}).
	if enabled[model.AgentGemini] {
		for _, root := range resolveGeminiRoots(opts.GeminiDirs) {
			sessions, warnings := DiscoverGemini(root, opts.Folders, true, opts.IncludeRaw)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 8. GitHub Copilot CLI (~/.copilot/session-state/*.jsonl).
	if enabled[model.AgentCopilot] {
		for _, root := range resolveCopilotRoots(opts.CopilotDirs) {
			sessions, warnings := DiscoverCopilot(root, opts.Folders, true, opts.IncludeRaw)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 9. VS Code Copilot Chat (Code/User/workspaceStorage/*/chatSessions/*.json).
	if enabled[model.AgentVSCodeCopilot] {
		for _, userDir := range resolveVSCodeUserDirs(opts.VSCodeUserDirs) {
			sessions, warnings := DiscoverVSCodeCopilot(userDir, opts.Folders, true, opts.IncludeRaw)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 10. OpenCode (~/.local/share/opencode/opencode.db).
	if enabled[model.AgentOpenCode] {
		for _, dir := range resolveOpenCodeDirs(opts.OpenCodeDirs) {
			sessions, warnings := DiscoverOpenCode(ctx, dir, opts.Folders, true)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 11. Cline CLI (~/.cline/data/sessions/).
	if enabled[model.AgentCline] {
		for _, dir := range resolveClineSessionsDirs(opts.ClineDirs) {
			sessions, warnings := DiscoverCline(dir, opts.Folders, true, opts.IncludeRaw)
			res.Warnings = append(res.Warnings, warnings...)
			for _, s := range sessions {
				addSession(s)
			}
		}
	}

	// 12. Aider (<input-folder>/.aider.chat.history.md).
	if enabled[model.AgentAider] {
		sessions, warnings := DiscoverAider(opts.Folders, opts.IncludeRaw)
		res.Warnings = append(res.Warnings, warnings...)
		for _, s := range sessions {
			addSession(s)
		}
	}

	sort.Slice(res.Sessions, func(i, j int) bool {
		ti, tj := res.Sessions[i].StartedAt, res.Sessions[j].StartedAt
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if res.Sessions[i].Agent != res.Sessions[j].Agent {
			return res.Sessions[i].Agent < res.Sessions[j].Agent
		}
		return res.Sessions[i].ID < res.Sessions[j].ID
	})

	return res, nil
}

func scanDirectTraceDir(ctx context.Context, dir string, enabled map[model.AgentType]bool, includeRaw bool) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	// Case A: Directory contains state.vscdb directly (Cursor IDE).
	if enabled[model.AgentCursorIDE] {
		if dbPath := filepath.Join(dir, "state.vscdb"); fileExists(dbPath) {
			found, err := ParseCursorIDEDB(ctx, dbPath, nil, nil, false)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("cursor-ide %s: %v", dbPath, err))
			} else {
				sessions = append(sessions, found...)
			}
		}
	}

	// Case B: Directory contains opencode.db directly.
	if enabled[model.AgentOpenCode] {
		if dbPath := filepath.Join(dir, "opencode.db"); fileExists(dbPath) {
			found, err := ParseOpenCodeDB(ctx, dbPath, nil, false)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("opencode %s: %v", dbPath, err))
			} else {
				sessions = append(sessions, found...)
			}
		}
	}

	// Case C: Directory is an Antigravity root, brain/<uuid>, or logs dir with transcript.jsonl.
	if enabled[model.AgentAntigravity] {
		if fileExists(filepath.Join(dir, "conversation_summaries.db")) || dirExists(filepath.Join(dir, "brain")) {
			found, warns := DiscoverAntigravity(ctx, dir, nil, false, includeRaw)
			sessions = append(sessions, found...)
			warnings = append(warnings, warns...)
		} else if tp := filepath.Join(dir, ".system_generated", "logs", "transcript.jsonl"); fileExists(tp) {
			s, err := ParseAntigravityTranscriptFile(tp, filepath.Base(dir), antigravitySummaryMeta{}, "", nil, includeRaw)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("antigravity %s: %v", tp, err))
			} else if s != nil {
				sessions = append(sessions, s)
			}
		} else if tp := filepath.Join(dir, "transcript.jsonl"); fileExists(tp) {
			s, err := ParseAntigravityTranscriptFile(tp, "", antigravitySummaryMeta{}, "", nil, includeRaw)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("antigravity %s: %v", tp, err))
			} else if s != nil {
				sessions = append(sessions, s)
			}
		}
	}

	// Case D: Directory contains or is agent-transcripts/ (Cursor Agent).
	if enabled[model.AgentCursorAgent] {
		if strings.EqualFold(filepath.Base(dir), "agent-transcripts") {
			found, warns := scanCursorTranscriptsDir(dir, filepath.Base(filepath.Dir(dir)), dir, includeRaw)
			sessions = append(sessions, found...)
			warnings = append(warnings, warns...)
			return sessions, warnings
		}
		if sub := filepath.Join(dir, "agent-transcripts"); dirExists(sub) {
			found, warns := scanCursorTranscriptsDir(sub, filepath.Base(dir), dir, includeRaw)
			sessions = append(sessions, found...)
			warnings = append(warnings, warns...)
		}
	}

	// Case E: Directory is a Gemini CLI chats/ dir.
	if enabled[model.AgentGemini] && strings.EqualFold(filepath.Base(dir), "chats") {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".json" || ext == ".jsonl" {
					s, err := ParseGeminiFile(filepath.Join(dir, e.Name()), "", nil, includeRaw)
					if err != nil {
						warnings = append(warnings, fmt.Sprintf("gemini %s: %v", e.Name(), err))
					} else if s != nil {
						sessions = append(sessions, s)
					}
				}
			}
		}
	}

	// Case F: Walk for Codex rollout-*.jsonl or Copilot session-state/*.jsonl files.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if enabled[model.AgentCodex] && strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), ".jsonl") {
			s, parseErr := ParseCodexFile(path, nil, false, includeRaw)
			if parseErr != nil {
				warnings = append(warnings, fmt.Sprintf("codex %s: %v", filepath.Base(path), parseErr))
				return nil
			}
			if s != nil {
				sessions = append(sessions, s)
			}
			return nil
		}
		if enabled[model.AgentCopilot] && strings.EqualFold(filepath.Base(dir), "session-state") && strings.HasSuffix(d.Name(), ".jsonl") {
			s, parseErr := ParseCopilotFile(path, nil, false, includeRaw)
			if parseErr != nil {
				warnings = append(warnings, fmt.Sprintf("copilot %s: %v", filepath.Base(path), parseErr))
				return nil
			}
			if s != nil {
				sessions = append(sessions, s)
			}
		}
		return nil
	})

	return sessions, warnings
}

func scanCursorTranscriptsDir(transcriptsDir, project, cwd string, includeRaw bool) ([]*model.Session, []string) {
	var sessions []*model.Session
	var warnings []string

	_ = filepath.WalkDir(transcriptsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".jsonl" && ext != ".txt" {
			return nil
		}
		parentID := detectCursorSubagentParent(transcriptsDir, path)
		s, parseErr := ParseCursorAgentFile(path, project, cwd, parentID, includeRaw)
		if parseErr != nil {
			warnings = append(warnings, fmt.Sprintf("cursor-agent %s: %v", filepath.Base(path), parseErr))
			return nil
		}
		if s != nil {
			sessions = append(sessions, s)
		}
		return nil
	})
	return sessions, warnings
}

func detectCursorSubagentParent(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) >= 3 && parts[1] == "subagents" {
		return parts[0]
	}
	return ""
}

func resolveCodexRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var roots []string
	if env := strings.TrimSpace(os.Getenv("CODEX_HOME")); env != "" {
		roots = append(roots, env)
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".codex"))
	}
	return dedupDirs(roots)
}

func resolveCursorProjectsRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return dedupDirs([]string{filepath.Join(home, ".cursor", "projects")})
}

func resolveCursorUserDirs(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var dirs []string
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, filepath.Join(home, "Library", "Application Support", "Cursor", "User"))
	case "windows":
		if appData := os.Getenv("APPDATA"); appData != "" {
			dirs = append(dirs, filepath.Join(appData, "Cursor", "User"))
		}
		dirs = append(dirs, filepath.Join(home, "AppData", "Roaming", "Cursor", "User"))
	default:
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "Cursor", "User"))
		}
		dirs = append(dirs, filepath.Join(home, ".config", "Cursor", "User"))
	}
	return dedupDirs(dirs)
}

func resolveClaudeProjectsRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var roots []string
	if env := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); env != "" {
		roots = append(roots, filepath.Join(env, "projects"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".claude", "projects"))
	}
	return dedupDirs(roots)
}

func resolveAntigravityRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var roots []string
	if env := strings.TrimSpace(os.Getenv("ANTIGRAVITY_DIR")); env != "" {
		roots = append(roots, env)
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots,
			filepath.Join(home, ".gemini", "antigravity"),
			filepath.Join(home, ".gemini", "antigravity-cli"),
		)
	}
	return dedupDirs(roots)
}

func resolveGeminiRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var roots []string
	if env := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); env != "" {
		roots = append(roots, env)
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".gemini"))
	}
	return dedupDirs(roots)
}

func resolveCopilotRoots(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	var roots []string
	if env := strings.TrimSpace(os.Getenv("COPILOT_HOME")); env != "" {
		roots = append(roots, env)
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".copilot"))
	}
	return dedupDirs(roots)
}

func resolveVSCodeUserDirs(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var dirs []string
	variants := []string{"Code", "Code - Insiders"}
	switch runtime.GOOS {
	case "darwin":
		for _, v := range variants {
			dirs = append(dirs, filepath.Join(home, "Library", "Application Support", v, "User"))
		}
	case "windows":
		appData := os.Getenv("APPDATA")
		for _, v := range variants {
			if appData != "" {
				dirs = append(dirs, filepath.Join(appData, v, "User"))
			}
			dirs = append(dirs, filepath.Join(home, "AppData", "Roaming", v, "User"))
		}
	default:
		xdg := os.Getenv("XDG_CONFIG_HOME")
		for _, v := range variants {
			if xdg != "" {
				dirs = append(dirs, filepath.Join(xdg, v, "User"))
			}
			dirs = append(dirs, filepath.Join(home, ".config", v, "User"))
		}
	}
	return dedupDirs(dirs)
}

func resolveClineSessionsDirs(overrides []string) []string {
	if len(overrides) > 0 {
		return dedupDirs(overrides)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return dedupDirs([]string{filepath.Join(home, ".cline", "data", "sessions")})
}

func dedupDirs(dirs []string) []string {
	seen := make(map[string]struct{}, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		clean := filepath.Clean(d)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		if dirExists(clean) {
			out = append(out, clean)
		}
	}
	return out
}

func inDateWindow(s *model.Session, since, until time.Time) bool {
	if since.IsZero() && until.IsZero() {
		return true
	}
	start := s.StartedAt
	end := s.EndedAt
	if end.IsZero() {
		end = start
	}
	if start.IsZero() {
		start = end
	}
	if !since.IsZero() && !end.IsZero() && end.Before(since) {
		return false
	}
	if !until.IsZero() && !start.IsZero() && start.After(until) {
		return false
	}
	return true
}

func parseISO8601(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func messageTimeBounds(messages []model.Message, fallback time.Time) (time.Time, time.Time) {
	var startedAt, endedAt time.Time
	for _, m := range messages {
		if m.Timestamp.IsZero() {
			continue
		}
		if startedAt.IsZero() || m.Timestamp.Before(startedAt) {
			startedAt = m.Timestamp
		}
		if endedAt.IsZero() || m.Timestamp.After(endedAt) {
			endedAt = m.Timestamp
		}
	}
	if startedAt.IsZero() {
		startedAt = fallback
	}
	if endedAt.IsZero() {
		endedAt = fallback
	}
	return startedAt, endedAt
}

func truncateTitle(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-1]) + "…"
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}
