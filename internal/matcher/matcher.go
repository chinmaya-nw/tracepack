package matcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Folder represents a user-supplied workspace folder with both its clean
// absolute path and its symlink-resolved canonical path.
type Folder struct {
	Raw          string
	Abs          string
	Canonical    string
	BaseName     string
	CursorSlugs  []string
	ClaudeSlugs  []string
	IsTraceStore bool
}

// Set holds one or more normalized user input folders for session matching.
type Set struct {
	Folders []Folder
}

// NewSet validates and normalizes user-provided folder paths.
func NewSet(inputs []string) (*Set, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("at least one folder path is required")
	}
	seen := make(map[string]struct{}, len(inputs))
	folders := make([]Folder, 0, len(inputs))

	for _, raw := range inputs {
		cleaned := cleanUserInputPath(raw)
		if cleaned == "" {
			continue
		}
		expanded, err := expandHome(cleaned)
		if err != nil {
			return nil, fmt.Errorf("expand path %q: %w", raw, err)
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, fmt.Errorf("resolve path %q: %w", raw, err)
		}
		abs = normalizeMacPrivate(filepath.Clean(abs))

		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("folder %q does not exist or is unreadable: %w", raw, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("path %q is a file, not a directory", raw)
		}

		canonical := abs
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			canonical = normalizeMacPrivate(filepath.Clean(resolved))
		}

		dedupKey := normalizeCase(canonical)
		if _, dup := seen[dedupKey]; dup {
			continue
		}
		seen[dedupKey] = struct{}{}

		f := Folder{
			Raw:          raw,
			Abs:          abs,
			Canonical:    canonical,
			BaseName:     filepath.Base(canonical),
			CursorSlugs:  uniqueStrings(EncodeCursorSlug(abs), EncodeCursorSlug(canonical)),
			ClaudeSlugs:  uniqueStrings(EncodeClaudeSlug(abs), EncodeClaudeSlug(canonical)),
			IsTraceStore: looksLikeDirectTraceDir(canonical),
		}
		folders = append(folders, f)
	}

	if len(folders) == 0 {
		return nil, fmt.Errorf("no valid folder paths provided")
	}
	return &Set{Folders: folders}, nil
}

// MatchesCwd returns true if cwd equals or is contained inside any input folder.
func (s *Set) MatchesCwd(cwd string) bool {
	if s == nil || cwd == "" {
		return false
	}
	cleanCwd := normalizeMacPrivate(filepath.Clean(cwd))
	candidates := []string{cleanCwd}
	if resolved, err := filepath.EvalSymlinks(cleanCwd); err == nil {
		resolved = normalizeMacPrivate(filepath.Clean(resolved))
		if resolved != cleanCwd {
			candidates = append(candidates, resolved)
		}
	}

	for _, f := range s.Folders {
		for _, cand := range candidates {
			if pathContains(f.Abs, cand) || pathContains(f.Canonical, cand) {
				return true
			}
		}
	}
	return false
}

// MatchesCursorSlug returns true if a directory name under ~/.cursor/projects/
// matches (or is a subdirectory of) any input folder.
func (s *Set) MatchesCursorSlug(dirName string) bool {
	if s == nil || dirName == "" {
		return false
	}
	target := normalizeSlugCase(strings.Trim(dirName, "-"))
	if target == "" {
		return false
	}
	for _, f := range s.Folders {
		for _, slug := range f.CursorSlugs {
			norm := normalizeSlugCase(slug)
			if norm == "" {
				continue
			}
			if target == norm || strings.HasPrefix(target, norm+"-") {
				return true
			}
		}
	}
	return false
}

// MatchesClaudeSlug returns true if a directory name under ~/.claude/projects/
// matches (or is a subdirectory of) any input folder.
func (s *Set) MatchesClaudeSlug(dirName string) bool {
	if s == nil || dirName == "" {
		return false
	}
	target := normalizeSlugCase(dirName)
	for _, f := range s.Folders {
		for _, slug := range f.ClaudeSlugs {
			norm := normalizeSlugCase(slug)
			if norm == "" {
				continue
			}
			if target == norm || strings.HasPrefix(target, norm+"-") {
				return true
			}
		}
	}
	return false
}

// ProjectForCwd returns a short project name for cwd, preferring the matching
// input folder's basename when available.
func (s *Set) ProjectForCwd(cwd string) string {
	if cwd == "" {
		return ""
	}
	cleanCwd := normalizeMacPrivate(filepath.Clean(cwd))
	for _, f := range s.Folders {
		if pathContains(f.Abs, cleanCwd) || pathContains(f.Canonical, cleanCwd) {
			return f.BaseName
		}
	}
	return filepath.Base(cleanCwd)
}

// ProjectForCursorSlug returns the matching input folder's basename for a
// Cursor project directory slug, or empty string if none matched.
func (s *Set) ProjectForCursorSlug(dirName string) (project string, cwd string) {
	target := normalizeSlugCase(strings.Trim(dirName, "-"))
	for _, f := range s.Folders {
		for _, slug := range f.CursorSlugs {
			norm := normalizeSlugCase(slug)
			if norm != "" && (target == norm || strings.HasPrefix(target, norm+"-")) {
				return f.BaseName, f.Canonical
			}
		}
	}
	return "", ""
}

// ProjectForClaudeSlug returns the matching input folder's basename and path.
func (s *Set) ProjectForClaudeSlug(dirName string) (project string, cwd string) {
	target := normalizeSlugCase(dirName)
	for _, f := range s.Folders {
		for _, slug := range f.ClaudeSlugs {
			norm := normalizeSlugCase(slug)
			if norm != "" && (target == norm || strings.HasPrefix(target, norm+"-")) {
				return f.BaseName, f.Canonical
			}
		}
	}
	return "", ""
}

// EncodeCursorSlug encodes an absolute filesystem path into Cursor's
// ~/.cursor/projects/<slug> directory format: path separators, dots,
// underscores, colons, and spaces become hyphens, and leading/trailing hyphens
// are trimmed.
func EncodeCursorSlug(absPath string) string {
	cleaned := filepath.Clean(absPath)
	var b strings.Builder
	b.Grow(len(cleaned))
	prevDash := true
	for _, r := range cleaned {
		switch r {
		case '/', '\\', '.', '_', ':', ' ':
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		default:
			b.WriteRune(r)
			prevDash = (r == '-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// EncodeClaudeSlug encodes an absolute path into Claude Code's
// ~/.claude/projects/<slug> format (leading hyphen preserved, /, \, ., _ -> -).
func EncodeClaudeSlug(absPath string) string {
	cleaned := filepath.Clean(absPath)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		switch r {
		case '/', '\\', '.', '_', ':':
			b.WriteByte('-')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func pathContains(root, target string) bool {
	r := normalizeCase(filepath.Clean(root))
	t := normalizeCase(filepath.Clean(target))
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func normalizeCase(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

func normalizeSlugCase(s string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

func normalizeMacPrivate(p string) string {
	if runtime.GOOS == "darwin" && strings.HasPrefix(p, "/private/") {
		public := filepath.Clean(strings.TrimPrefix(p, "/private"))
		if info, err := os.Stat(public); err == nil && info.IsDir() {
			return public
		}
	}
	return p
}

func cleanUserInputPath(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			s = s[1 : len(s)-1]
		}
	}
	// Handle backslash-escaped spaces from drag-and-drop in macOS/Linux terminals.
	if runtime.GOOS != "windows" {
		s = strings.ReplaceAll(s, `\ `, " ")
	}
	return strings.TrimSpace(s)
}

func expandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func uniqueStrings(vals ...string) []string {
	out := make([]string, 0, len(vals))
	seen := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

// looksLikeDirectTraceDir reports whether dir appears to directly hold agent
// transcript files (e.g., user pointed directly at ~/.codex/sessions/2026/12/16
// or an agent-transcripts directory) rather than a source-code workspace.
func looksLikeDirectTraceDir(dir string) bool {
	base := strings.ToLower(filepath.Base(dir))
	if base == "agent-transcripts" || base == "sessions" || base == "archived_sessions" || base == "session-state" || base == "chats" {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && ((strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")) ||
			name == "state.vscdb" || name == "transcript.jsonl" || name == "conversation_summaries.db" || name == "opencode.db") {
			return true
		}
		if e.IsDir() && (name == "agent-transcripts" || name == ".system_generated") {
			return true
		}
	}
	return false
}
