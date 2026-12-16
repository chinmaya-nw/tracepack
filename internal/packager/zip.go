package packager

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"tracepack/internal/model"
	"tracepack/internal/secrets"
)

// Options configures zip archive generation.
type Options struct {
	OutputPath   string
	Team         string
	Participant  string
	ToolVersion  string
	InputFolders []string
	AgentsFilter []model.AgentType
	Since        string
	Until        string
	IncludeHTML  bool
	IncludeRaw   bool
	NoRedact     bool
}

// Result reports the generated archive stats.
type Result struct {
	OutputPath string
	SizeBytes  int64
	Manifest   model.Manifest
}

// WriteZip redacts all sessions, renders normalized JSONL + optional HTML +
// index.html + manifest.json, and writes a compressed .zip atomically.
func WriteZip(sessions []*model.Session, opts Options) (*Result, error) {
	if opts.OutputPath == "" {
		return nil, fmt.Errorf("output zip path is required")
	}
	if err := os.MkdirAll(filepath.Dir(opts.OutputPath), 0o755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	tmpPath := opts.OutputPath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("create temp zip %s: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	zw := zip.NewWriter(f)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestCompression)
	})

	manifest := model.Manifest{
		SchemaVersion: "tracepack-v1",
		ToolVersion:   opts.ToolVersion,
		GeneratedAt:   time.Now().UTC(),
		Team:          opts.Team,
		Participant:   opts.Participant,
		InputFolders:  opts.InputFolders,
		AgentsFilter:  opts.AgentsFilter,
		Since:         opts.Since,
		Until:         opts.Until,
		ByAgent:       make(map[model.AgentType]int),
		Redactions: model.RedactionSummary{
			ByRule: make(map[string]int),
		},
	}

	usedNames := make(map[string]int)

	for _, orig := range sessions {
		sess, sessRedactions := cloneAndRedact(orig, !opts.NoRedact)

		baseName := uniqueSafeFilename(string(sess.Agent)+"__"+sess.ID, usedNames)
		jsonlPath := "sessions/" + baseName + ".jsonl"

		jsonlBytes, err := encodeSessionJSONL(sess)
		if err != nil {
			return nil, fmt.Errorf("encode session %s: %w", sess.ID, err)
		}
		if err := addZipEntry(zw, jsonlPath, jsonlBytes); err != nil {
			return nil, err
		}

		var htmlPath string
		if opts.IncludeHTML {
			htmlPath = "sessions/" + baseName + ".html"
			htmlBytes, err := renderSessionHTML(sess)
			if err != nil {
				return nil, fmt.Errorf("render html %s: %w", sess.ID, err)
			}
			if err := addZipEntry(zw, htmlPath, htmlBytes); err != nil {
				return nil, err
			}
		}

		var rawPath string
		if opts.IncludeRaw && len(orig.RawBytes) > 0 {
			ext := orig.RawExt
			if ext == "" {
				ext = ".txt"
			}
			rawPath = "raw/" + baseName + ext
			rawText := string(orig.RawBytes)
			if !opts.NoRedact {
				if ext == ".jsonl" {
					rawText = secrets.RedactJSONLines(rawText)
				} else {
					rawText = secrets.Redact(rawText)
				}
			}
			if err := addZipEntry(zw, rawPath, []byte(rawText)); err != nil {
				return nil, err
			}
		}

		toolCount := 0
		for _, m := range sess.Messages {
			toolCount += len(m.ToolCalls)
		}

		sum := sha256.Sum256(jsonlBytes)
		ms := model.ManifestSession{
			ID:              sess.ID,
			Agent:           sess.Agent,
			Title:           sess.Title,
			Project:         sess.Project,
			Cwd:             sess.Cwd,
			GitBranch:       sess.GitBranch,
			Model:           sess.Model,
			ParentSessionID: sess.ParentSessionID,
			StartedAt:       sess.StartedAt,
			EndedAt:         sess.EndedAt,
			MessageCount:    len(sess.Messages),
			ToolCallCount:   toolCount,
			Usage:           sess.Usage,
			JSONLPath:       jsonlPath,
			HTMLPath:        htmlPath,
			RawPath:         rawPath,
			JSONLSHA256:     hex.EncodeToString(sum[:]),
			SecretsRedacted: sessRedactions.TotalRedacted,
		}

		manifest.Sessions = append(manifest.Sessions, ms)
		manifest.SessionCount++
		manifest.MessageCount += len(sess.Messages)
		manifest.ByAgent[sess.Agent]++
		manifest.TotalUsage.Add(sess.Usage)
		manifest.Redactions.TotalRedacted += sessRedactions.TotalRedacted
		for rule, n := range sessRedactions.ByRule {
			manifest.Redactions.ByRule[rule] += n
		}
	}

	if len(manifest.Redactions.ByRule) == 0 {
		manifest.Redactions.ByRule = nil
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := addZipEntry(zw, "manifest.json", append(manifestBytes, '\n')); err != nil {
		return nil, err
	}

	if opts.IncludeHTML {
		indexBytes, err := renderIndexHTML(manifest)
		if err != nil {
			return nil, fmt.Errorf("render index.html: %w", err)
		}
		if err := addZipEntry(zw, "index.html", indexBytes); err != nil {
			return nil, err
		}
	}

	readme := buildArchiveReadme(manifest)
	if err := addZipEntry(zw, "README.txt", []byte(readme)); err != nil {
		return nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finalize zip: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, opts.OutputPath); err != nil {
		return nil, fmt.Errorf("write zip %s: %w", opts.OutputPath, err)
	}
	cleanup = false

	return &Result{
		OutputPath: opts.OutputPath,
		SizeBytes:  info.Size(),
		Manifest:   manifest,
	}, nil
}

func cloneAndRedact(orig *model.Session, redact bool) (*model.Session, model.RedactionSummary) {
	summary := model.RedactionSummary{ByRule: make(map[string]int)}
	cp := *orig
	cp.RawBytes = nil
	cp.Messages = make([]model.Message, len(orig.Messages))

	redactText := func(s string) string {
		if !redact || s == "" {
			return s
		}
		masked := secrets.Redact(s)
		if masked != s {
			recordMatches(s, &summary)
		}
		return masked
	}
	redactJSON := func(s string) string {
		if !redact || s == "" {
			return s
		}
		trimmed := strings.TrimSpace(s)
		var masked string
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			masked = secrets.RedactJSON(s)
		} else {
			masked = secrets.Redact(s)
		}
		if masked != s {
			before := summary.TotalRedacted
			recordMatches(s, &summary)
			if summary.TotalRedacted == before {
				// Escaped JSON string masked by RedactJSON but hidden from raw Scan.
				summary.TotalRedacted++
				summary.ByRule["json-escaped-secret"]++
			}
		}
		return masked
	}

	cp.Title = redactText(orig.Title)

	for i, m := range orig.Messages {
		mc := m
		mc.Content = redactText(m.Content)
		mc.Thinking = redactText(m.Thinking)
		if len(m.ToolCalls) > 0 {
			mc.ToolCalls = make([]model.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.InputJSON = redactJSON(tc.InputJSON)
				mc.ToolCalls[j] = tc
			}
		}
		if len(m.ToolResults) > 0 {
			mc.ToolResults = make([]model.ToolResult, len(m.ToolResults))
			for j, tr := range m.ToolResults {
				tr.Content = redactJSON(tr.Content)
				mc.ToolResults[j] = tr
			}
		}
		cp.Messages[i] = mc
	}
	return &cp, summary
}

func recordMatches(s string, summary *model.RedactionSummary) {
	matches := secrets.Scan(s)
	if len(matches) == 0 {
		return
	}
	summary.TotalRedacted += len(matches)
	for _, m := range matches {
		summary.ByRule[m.Rule]++
	}
}

func encodeSessionJSONL(sess *model.Session) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	header := struct {
		Type            string           `json:"type"`
		ID              string           `json:"id"`
		Agent           model.AgentType  `json:"agent"`
		Title           string           `json:"title,omitempty"`
		Project         string           `json:"project,omitempty"`
		Cwd             string           `json:"cwd,omitempty"`
		GitBranch       string           `json:"git_branch,omitempty"`
		Model           string           `json:"model,omitempty"`
		ParentSessionID string           `json:"parent_session_id,omitempty"`
		StartedAt       time.Time        `json:"started_at,omitzero"`
		EndedAt         time.Time        `json:"ended_at,omitzero"`
		Usage           model.TokenUsage `json:"usage,omitzero"`
	}{
		Type:            "session_meta",
		ID:              sess.ID,
		Agent:           sess.Agent,
		Title:           sess.Title,
		Project:         sess.Project,
		Cwd:             sess.Cwd,
		GitBranch:       sess.GitBranch,
		Model:           sess.Model,
		ParentSessionID: sess.ParentSessionID,
		StartedAt:       sess.StartedAt,
		EndedAt:         sess.EndedAt,
		Usage:           sess.Usage,
	}
	if err := enc.Encode(header); err != nil {
		return nil, err
	}

	type msgLine struct {
		Type string `json:"type"`
		model.Message
	}
	for _, m := range sess.Messages {
		if err := enc.Encode(msgLine{Type: "message", Message: m}); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func addZipEntry(zw *zip.Writer, name string, data []byte) error {
	hdr := &zip.FileHeader{
		Name:     name,
		Method:   zip.Deflate,
		Modified: time.Now().UTC(),
	}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return fmt.Errorf("create zip entry %s: %w", name, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("write zip entry %s: %w", name, err)
	}
	return nil
}

var unsafeNameRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func uniqueSafeFilename(raw string, used map[string]int) string {
	clean := unsafeNameRe.ReplaceAllString(raw, "_")
	clean = strings.Trim(clean, "._-")
	if clean == "" {
		clean = "session"
	}
	if len(clean) > 96 {
		clean = clean[:96]
	}
	n := used[clean]
	used[clean] = n + 1
	if n == 0 {
		return clean
	}
	return fmt.Sprintf("%s_%d", clean, n+1)
}

func buildArchiveReadme(m model.Manifest) string {
	var b strings.Builder
	b.WriteString("HighCamp Hackathon Session Trace Bundle\n")
	b.WriteString("=======================================\n\n")
	if m.Team != "" {
		fmt.Fprintf(&b, "Team:        %s\n", m.Team)
	}
	if m.Participant != "" {
		fmt.Fprintf(&b, "Participant: %s\n", m.Participant)
	}
	fmt.Fprintf(&b, "Generated:   %s\n", m.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Sessions:    %d (%d messages)\n", m.SessionCount, m.MessageCount)
	fmt.Fprintf(&b, "Redactions:  %d secret-like spans masked automatically\n\n", m.Redactions.TotalRedacted)
	b.WriteString("Files inside this archive:\n")
	b.WriteString("- index.html      Open in any browser to search/filter and read all sessions.\n")
	b.WriteString("- manifest.json   Machine-readable metadata, counts, and SHA-256 checksums.\n")
	b.WriteString("- sessions/*.jsonl Normalized, secret-redacted transcripts (one JSON object per line).\n")
	b.WriteString("- sessions/*.html Standalone readable transcript for each session.\n")
	return b.String()
}
