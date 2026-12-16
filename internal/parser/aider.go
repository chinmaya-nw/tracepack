package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

const (
	aiderHistoryFilename = ".aider.chat.history.md"
	aiderHeaderPrefix    = "# aider chat started at "
	aiderTimeLayout      = "2006-01-02 15:04:05"
)

// DiscoverAider scans each user input folder (and immediate child directories)
// for .aider.chat.history.md files and splits them into one session per run.
// Format handling adapted from kenn-io/agentsview (MIT License).
func DiscoverAider(folders *matcher.Set, includeRaw bool) ([]*model.Session, []string) {
	if folders == nil {
		return nil, nil
	}
	var sessions []*model.Session
	var warnings []string
	seenFiles := make(map[string]bool)

	checkFile := func(historyPath, cwd string) {
		clean := filepath.Clean(historyPath)
		if seenFiles[clean] || !fileExists(clean) {
			return
		}
		seenFiles[clean] = true
		found, err := ParseAiderFile(clean, cwd, folders, includeRaw)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("aider %s: %v", clean, err))
			return
		}
		sessions = append(sessions, found...)
	}

	for _, f := range folders.Folders {
		checkFile(filepath.Join(f.Canonical, aiderHistoryFilename), f.Canonical)
		// Also check one level down in case user passed a parent workspace folder.
		if entries, err := os.ReadDir(f.Canonical); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == "node_modules" {
					continue
				}
				sub := filepath.Join(f.Canonical, e.Name())
				checkFile(filepath.Join(sub, aiderHistoryFilename), sub)
			}
		}
	}
	return sessions, warnings
}

// ParseAiderFile parses an Aider .aider.chat.history.md file into one session per run.
func ParseAiderFile(path, cwd string, folders *matcher.Set, includeRaw bool) ([]*model.Session, error) {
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

	type runBlock struct {
		headerRaw string
		startedAt time.Time
		lines     []string
	}

	var runs []runBlock
	var cur *runBlock
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, aiderHeaderPrefix) {
			if cur != nil {
				runs = append(runs, *cur)
			}
			tsText := strings.TrimSpace(strings.TrimPrefix(line, aiderHeaderPrefix))
			ts, _ := time.Parse(aiderTimeLayout, tsText)
			cur = &runBlock{
				headerRaw: tsText,
				startedAt: ts.UTC(),
			}
			continue
		}
		if cur != nil {
			cur.lines = append(cur.lines, line)
		}
	}
	if cur != nil {
		runs = append(runs, *cur)
	}

	project := ""
	if folders != nil && cwd != "" {
		project = folders.ProjectForCwd(cwd)
	} else if cwd != "" {
		project = filepath.Base(cwd)
	}

	var sessions []*model.Session
	for idx, r := range runs {
		messages := parseAiderRunMessages(r.lines)
		if len(messages) == 0 {
			continue
		}
		h := sha256.Sum256([]byte(fmt.Sprintf("%s#%d#%s", path, idx, r.headerRaw)))
		id := hex.EncodeToString(h[:8])

		title := ""
		for _, m := range messages {
			if m.Role == "user" && m.Content != "" {
				title = truncateTitle(m.Content, 160)
				break
			}
		}

		started := r.startedAt
		if started.IsZero() {
			started = info.ModTime().UTC()
		}

		s := &model.Session{
			ID:         id,
			Agent:      model.AgentAider,
			Title:      title,
			Project:    project,
			Cwd:        cwd,
			StartedAt:  started,
			EndedAt:    started,
			SourcePath: path,
			Messages:   messages,
			RawExt:     ".md",
		}
		if includeRaw {
			s.RawBytes = []byte(aiderHeaderPrefix + r.headerRaw + "\n" + strings.Join(r.lines, "\n"))
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

func parseAiderRunMessages(lines []string) []model.Message {
	var messages []model.Message
	var curRole string
	var curBuf []string
	ordinal := 0

	flush := func() {
		body := strings.TrimSpace(strings.Join(curBuf, "\n"))
		curBuf = nil
		if body == "" || curRole == "" {
			return
		}
		messages = append(messages, model.Message{
			Ordinal: ordinal,
			Role:    curRole,
			Content: body,
		})
		ordinal++
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "#### ") {
			flush()
			curRole = "user"
			curBuf = []string{strings.TrimSpace(strings.TrimPrefix(line, "#### "))}
			continue
		}
		if strings.HasPrefix(line, "> ") || line == ">" {
			// Aider system/tool blockquote output; keep under assistant/tool context if already in assistant turn.
			if curRole == "user" {
				flush()
				curRole = "assistant"
			} else if curRole == "" {
				continue
			}
			curBuf = append(curBuf, line)
			continue
		}
		if curRole == "user" && strings.TrimSpace(line) != "" {
			flush()
			curRole = "assistant"
		}
		if curRole != "" {
			curBuf = append(curBuf, line)
		}
	}
	flush()
	return messages
}
