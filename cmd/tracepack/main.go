package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
	"tracepack/internal/packager"
	"tracepack/internal/parser"
	"tracepack/internal/secrets"
)

const version = "0.2.0"

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ", ") }
func (m *multiStringFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*m = append(*m, part)
		}
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	secrets.EnableFixtureDeny()

	fs := flag.NewFlagSet("tracepack", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		foldersFlag  multiStringFlag
		agentsFlag   string
		teamFlag     string
		userFlag     string
		sinceFlag    string
		untilFlag    string
		outFlag      string
		maxSizeMB    float64
		yesFlag      bool
		dryRunFlag   bool
		includeRaw   bool
		noHTML       bool
		noRedact     bool
		showVersion  bool
		codexDir       string
		cursorDir      string
		cursorUser     string
		claudeDir      string
		antigravityDir string
		geminiDir      string
		copilotDir     string
		vscodeUserDir  string
		opencodeDir    string
		clineDir       string
	)

	fs.Var(&foldersFlag, "folder", "Project folder path to match sessions for (repeatable or comma-separated)")
	fs.Var(&foldersFlag, "f", "Shorthand for --folder")
	fs.StringVar(&agentsFlag, "agents", "all", "Comma-separated agents: all, codex, cursor (cursor-agent,cursor-ide), claude, antigravity, gemini, copilot (copilot,vscode-copilot), opencode, cline, aider")
	fs.StringVar(&teamFlag, "team", "", "Team name (included in manifest.json and default zip filename)")
	fs.StringVar(&userFlag, "name", "", "Participant name or email (optional, included in manifest.json)")
	fs.StringVar(&sinceFlag, "since", "", "Include sessions active on/after date (YYYY-MM-DD or RFC3339)")
	fs.StringVar(&untilFlag, "until", "", "Include sessions started on/before date (YYYY-MM-DD or RFC3339)")
	fs.StringVar(&outFlag, "out", "", "Output .zip file path (default: <team>-traces-<timestamp>.zip)")
	fs.StringVar(&outFlag, "o", "", "Shorthand for --out")
	fs.Float64Var(&maxSizeMB, "max-size-mb", 50, "Warn if resulting zip exceeds this size in MB (helpful for form upload limits)")
	fs.BoolVar(&yesFlag, "yes", false, "Skip interactive confirmation prompt")
	fs.BoolVar(&yesFlag, "y", false, "Shorthand for --yes")
	fs.BoolVar(&dryRunFlag, "dry-run", false, "Preview matched sessions without writing a zip file")
	fs.BoolVar(&includeRaw, "include-raw", false, "Also include secret-redacted raw transcripts under raw/")
	fs.BoolVar(&noHTML, "no-html", false, "Skip generating HTML viewer pages (smaller zip, JSONL + manifest only)")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable automatic secret masking (NOT recommended)")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")

	// Advanced overrides for non-default local stores or testing.
	fs.StringVar(&codexDir, "codex-dir", "", "Override ~/.codex directory")
	fs.StringVar(&cursorDir, "cursor-projects-dir", "", "Override ~/.cursor/projects directory")
	fs.StringVar(&cursorUser, "cursor-user-dir", "", "Override Cursor User directory (containing globalStorage/state.vscdb)")
	fs.StringVar(&claudeDir, "claude-projects-dir", "", "Override ~/.claude/projects directory")
	fs.StringVar(&antigravityDir, "antigravity-dir", "", "Override ~/.gemini/antigravity directory")
	fs.StringVar(&geminiDir, "gemini-dir", "", "Override ~/.gemini directory (Gemini CLI)")
	fs.StringVar(&copilotDir, "copilot-dir", "", "Override ~/.copilot directory")
	fs.StringVar(&vscodeUserDir, "vscode-user-dir", "", "Override VS Code User directory")
	fs.StringVar(&opencodeDir, "opencode-dir", "", "Override ~/.local/share/opencode directory")
	fs.StringVar(&clineDir, "cline-dir", "", "Override ~/.cline/data/sessions directory")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `tracepack v%s — Package AI coding agent session traces into a form-ready .zip

Supported agents:
  codex, cursor-agent, cursor-ide, claude, antigravity, gemini,
  copilot, vscode-copilot, opencode, cline, aider

Usage:
  tracepack [flags] [folder1 folder2 ...]

Examples:
  # Interactive mode (prompts for folders, team name, and optional date filter):
  tracepack

  # Package traces for one or more hackathon project folders:
  tracepack --team alpha --since 2026-12-10 ~/work/bench-fix ~/work/new-task

  # Use -f flags and write directly to submission.zip:
  tracepack -f ./my-repo --team alpha --name "Aarav" -o alpha-traces.zip -y

  # Preview what would be packaged without creating a zip:
  tracepack --dry-run ~/work/bench-fix

Flags:
`, version)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if showVersion {
		fmt.Printf("tracepack v%s\n", version)
		return nil
	}

	folderInputs := append([]string{}, foldersFlag...)
	folderInputs = append(folderInputs, fs.Args()...)

	stdinReader := bufio.NewReader(os.Stdin)

	// Interactive prompt when the user launches tracepack without folder inputs.
	if len(folderInputs) == 0 {
		fmt.Printf("tracepack v%s — Hackathon Session Trace Packager\n", version)
		fmt.Println("------------------------------------------------")
		if teamFlag == "" {
			teamFlag = promptLine(stdinReader, "Team name (optional, press Enter to skip): ")
		}
		if userFlag == "" {
			userFlag = promptLine(stdinReader, "Participant name (optional, press Enter to skip): ")
		}
		cwd, _ := os.Getwd()
		fmt.Println("\nEnter your hackathon project folder path(s) (one per line, or drag-and-drop).")
		fmt.Printf("Press Enter on an empty line when done (default if empty: %s):\n", cwd)
		for {
			line := promptLine(stdinReader, fmt.Sprintf("  Folder #%d: ", len(folderInputs)+1))
			if line == "" {
				break
			}
			for _, part := range splitFolderLine(line) {
				folderInputs = append(folderInputs, part)
			}
		}
		if len(folderInputs) == 0 && cwd != "" {
			folderInputs = []string{cwd}
		}
		if sinceFlag == "" {
			sinceFlag = promptLine(stdinReader, "Start date filter YYYY-MM-DD (optional, Enter for all dates): ")
		}
		fmt.Println()
	}

	folderSet, err := matcher.NewSet(folderInputs)
	if err != nil {
		return err
	}

	agents, err := parseAgentsFlag(agentsFlag)
	if err != nil {
		return err
	}

	sinceTime, err := parseDateFlag(sinceFlag, false)
	if err != nil {
		return fmt.Errorf("invalid --since: %w", err)
	}
	untilTime, err := parseDateFlag(untilFlag, true)
	if err != nil {
		return fmt.Errorf("invalid --until: %w", err)
	}

	fmt.Println("Scanning local coding agent traces for folders:")
	for _, f := range folderSet.Folders {
		tag := ""
		if f.IsTraceStore {
			tag = " (direct trace folder)"
		}
		fmt.Printf("  - %s%s\n", f.Canonical, tag)
	}

	opts := parser.DiscoverOptions{
		Folders:    folderSet,
		Agents:     agents,
		Since:      sinceTime,
		Until:      untilTime,
		IncludeRaw: includeRaw,
	}
	if codexDir != "" {
		opts.CodexDirs = []string{codexDir}
	}
	if cursorDir != "" {
		opts.CursorProjectsDirs = []string{cursorDir}
	}
	if cursorUser != "" {
		opts.CursorUserDirs = []string{cursorUser}
	}
	if claudeDir != "" {
		opts.ClaudeProjectsDirs = []string{claudeDir}
	}
	if antigravityDir != "" {
		opts.AntigravityDirs = []string{antigravityDir}
	}
	if geminiDir != "" {
		opts.GeminiDirs = []string{geminiDir}
	}
	if copilotDir != "" {
		opts.CopilotDirs = []string{copilotDir}
	}
	if vscodeUserDir != "" {
		opts.VSCodeUserDirs = []string{vscodeUserDir}
	}
	if opencodeDir != "" {
		opts.OpenCodeDirs = []string{opencodeDir}
	}
	if clineDir != "" {
		opts.ClineDirs = []string{clineDir}
	}

	discovered, err := parser.Discover(context.Background(), opts)
	if err != nil {
		return err
	}

	for _, w := range discovered.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}

	if len(discovered.Sessions) == 0 {
		fmt.Println("\nNo matching sessions found.")
		fmt.Println("Tips:")
		fmt.Println("  - Check that you passed the exact project folder opened in Cursor or Codex.")
		fmt.Println("  - Try relaxing --since / --until, or pass a trace folder directly (e.g., ~/.codex/sessions/2026/12/16).")
		return nil
	}

	fmt.Printf("\nFound %d matching session(s):\n\n", len(discovered.Sessions))
	printPreviewTable(discovered.Sessions)

	if dryRunFlag {
		fmt.Println("\n--dry-run enabled: no zip file written.")
		return nil
	}

	outPath := outFlag
	if outPath == "" {
		outPath = defaultZipName(teamFlag, folderSet)
	}
	if !strings.HasSuffix(strings.ToLower(outPath), ".zip") {
		outPath += ".zip"
	}
	outPath, err = filepath.Abs(outPath)
	if err != nil {
		return err
	}

	if !yesFlag {
		fmt.Printf("\nSecret masking: %s\n", map[bool]string{true: "DISABLED (--no-redact)", false: "ENABLED (automatic)"}[noRedact])
		ans := strings.ToLower(promptLine(stdinReader, fmt.Sprintf("Create submission zip at %s? [Y/n]: ", outPath)))
		if ans != "" && ans != "y" && ans != "yes" {
			fmt.Println("Cancelled.")
			return nil
		}
	}

	folderDisplay := make([]string, 0, len(folderSet.Folders))
	for _, f := range folderSet.Folders {
		folderDisplay = append(folderDisplay, f.Canonical)
	}

	res, err := packager.WriteZip(discovered.Sessions, packager.Options{
		OutputPath:   outPath,
		Team:         teamFlag,
		Participant:  userFlag,
		ToolVersion:  version,
		InputFolders: folderDisplay,
		AgentsFilter: agents,
		Since:        sinceFlag,
		Until:        untilFlag,
		IncludeHTML:  !noHTML,
		IncludeRaw:   includeRaw,
		NoRedact:     noRedact,
	})
	if err != nil {
		return err
	}

	sizeMB := float64(res.SizeBytes) / (1024 * 1024)
	fmt.Printf("\nCreated submission zip: %s (%.2f MB)\n", res.OutputPath, sizeMB)
	fmt.Printf("  Sessions:         %d (%d messages)\n", res.Manifest.SessionCount, res.Manifest.MessageCount)
	fmt.Printf("  Secrets redacted: %d\n", res.Manifest.Redactions.TotalRedacted)
	if maxSizeMB > 0 && sizeMB > maxSizeMB {
		fmt.Fprintf(os.Stderr, "\nWARNING: zip size (%.2f MB) exceeds --max-size-mb (%.0f MB).\n", sizeMB, maxSizeMB)
		fmt.Fprintf(os.Stderr, "         Try re-running with --no-html or narrowing --since to shrink the file for form upload.\n")
	}
	fmt.Println("\nReady to upload this .zip file in the hackathon submission form!")
	return nil
}

func printPreviewTable(sessions []*model.Session) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tAGENT\tSTARTED (UTC)\tMSGS\tPROJECT\tTITLE")
	for i, s := range sessions {
		ts := "—"
		if !s.StartedAt.IsZero() {
			ts = s.StartedAt.UTC().Format("2006-01-02 15:04")
		}
		title := s.Title
		if len([]rune(title)) > 56 {
			title = string([]rune(title)[:55]) + "…"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\n", i+1, s.Agent, ts, len(s.Messages), s.Project, title)
	}
	_ = tw.Flush()
}

func parseAgentsFlag(raw string) ([]model.AgentType, error) {
	seen := make(map[model.AgentType]bool)
	var out []model.AgentType
	add := func(a model.AgentType) {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, tok := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(tok)) {
		case "":
		case "all":
			for _, a := range model.AllAgents {
				add(a)
			}
		case "codex":
			add(model.AgentCodex)
		case "cursor":
			add(model.AgentCursorAgent)
			add(model.AgentCursorIDE)
		case "cursor-agent":
			add(model.AgentCursorAgent)
		case "cursor-ide":
			add(model.AgentCursorIDE)
		case "claude", "claude-code":
			add(model.AgentClaude)
		case "antigravity", "agy":
			add(model.AgentAntigravity)
		case "gemini", "gemini-cli":
			add(model.AgentGemini)
		case "copilot":
			add(model.AgentCopilot)
			add(model.AgentVSCodeCopilot)
		case "copilot-cli":
			add(model.AgentCopilot)
		case "vscode-copilot", "vscode":
			add(model.AgentVSCodeCopilot)
		case "opencode":
			add(model.AgentOpenCode)
		case "cline":
			add(model.AgentCline)
		case "aider":
			add(model.AgentAider)
		default:
			return nil, fmt.Errorf("unknown agent %q (expected all, codex, cursor, cursor-agent, cursor-ide, claude, antigravity, gemini, copilot, vscode-copilot, opencode, cline, aider)", tok)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no agents selected")
	}
	return out, nil
}

func parseDateFlag(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond).UTC(), nil
		}
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("expected YYYY-MM-DD or RFC3339, got %q", raw)
}

var slugRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func defaultZipName(team string, folders *matcher.Set) string {
	prefix := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(team), "-"), "-")
	if prefix == "" && folders != nil && len(folders.Folders) > 0 {
		prefix = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(folders.Folders[0].BaseName), "-"), "-")
	}
	if prefix == "" {
		prefix = "hackathon"
	}
	return fmt.Sprintf("%s-traces-%s.zip", prefix, time.Now().Format("20060102-150405"))
}

func promptLine(r *bufio.Reader, label string) string {
	fmt.Print(label)
	line, _ := r.ReadString('\n')
	return strings.TrimSpace(line)
}

func splitFolderLine(line string) []string {
	// If the line is wrapped in quotes, keep it intact (paths may contain commas).
	trimmed := strings.TrimSpace(line)
	if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
		return []string{trimmed}
	}
	if !strings.Contains(trimmed, ",") {
		return []string{trimmed}
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
