package parser

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
)

func TestDiscoverAllAdditionalAgents(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "work", "rl-bench")
	other := filepath.Join(tmp, "work", "other-proj")
	for _, d := range []string{repo, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Antigravity (conversation_summaries.db + brain/<uuid>/.system_generated/logs/transcript.jsonl)
	agyRoot := filepath.Join(tmp, "antigravity")
	seedAntigravityFixture(t, agyRoot, repo, other)

	// 2. Gemini CLI (~/.gemini/tmp/<sha256>/chats/session-1.json)
	geminiRoot := filepath.Join(tmp, "gemini")
	seedGeminiFixture(t, geminiRoot, repo, other)

	// 3. GitHub Copilot CLI (~/.copilot/session-state/sess-1.jsonl)
	copilotRoot := filepath.Join(tmp, "copilot")
	seedCopilotFixture(t, copilotRoot, repo, other)

	// 4. VS Code Copilot Chat (Code/User/workspaceStorage/<hash>/chatSessions/chat-1.json)
	vscodeUser := filepath.Join(tmp, "vscode-user")
	seedVSCodeCopilotFixture(t, vscodeUser, repo, other)

	// 5. OpenCode (opencode.db with session + message + part)
	opencodeDir := filepath.Join(tmp, "opencode")
	seedOpenCodeFixture(t, opencodeDir, repo, other)

	// 6. Cline CLI (~/.cline/data/sessions/<id>/<id>.json + .messages.json)
	clineDir := filepath.Join(tmp, "cline-sessions")
	seedClineFixture(t, clineDir, repo, other)

	// 7. Aider (<repo>/.aider.chat.history.md)
	aiderLog := "# aider chat started at 2026-12-15 14:00:00\n\n#### Fix unit test\n\n> Applied edit to main.py\nUpdated main.py to pass tests.\n"
	if err := os.WriteFile(filepath.Join(repo, ".aider.chat.history.md"), []byte(aiderLog), 0o644); err != nil {
		t.Fatal(err)
	}

	folderSet, err := matcher.NewSet([]string{repo})
	if err != nil {
		t.Fatalf("NewSet: %v", err)
	}

	res, err := Discover(context.Background(), DiscoverOptions{
		Folders:            folderSet,
		CodexDirs:          []string{filepath.Join(tmp, "none")},
		CursorProjectsDirs: []string{filepath.Join(tmp, "none")},
		CursorUserDirs:     []string{filepath.Join(tmp, "none")},
		ClaudeProjectsDirs: []string{filepath.Join(tmp, "none")},
		AntigravityDirs:    []string{agyRoot},
		GeminiDirs:         []string{geminiRoot},
		CopilotDirs:        []string{copilotRoot},
		VSCodeUserDirs:     []string{vscodeUser},
		OpenCodeDirs:       []string{opencodeDir},
		ClineDirs:          []string{clineDir},
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(res.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}

	gotByAgent := make(map[model.AgentType]*model.Session)
	for _, s := range res.Sessions {
		if strings.Contains(s.ID, "unrelated") || strings.Contains(s.Cwd, "other-proj") {
			t.Fatalf("unrelated session leaked: %+v", s)
		}
		gotByAgent[s.Agent] = s
	}

	wantAgents := []model.AgentType{
		model.AgentAntigravity,
		model.AgentGemini,
		model.AgentCopilot,
		model.AgentVSCodeCopilot,
		model.AgentOpenCode,
		model.AgentCline,
		model.AgentAider,
	}
	for _, a := range wantAgents {
		s, ok := gotByAgent[a]
		if !ok {
			t.Fatalf("missing expected session for agent %s (found: %v)", a, gotByAgent)
		}
		if len(s.Messages) < 2 {
			t.Fatalf("expected >=2 messages for %s, got %d", a, len(s.Messages))
		}
	}

	// Verify Antigravity paired its tool call + tool result and stripped timing lines.
	agy := gotByAgent[model.AgentAntigravity]
	if agy.Title != "Audit Harbor verifier" {
		t.Fatalf("expected Antigravity title from summaries DB, got %q", agy.Title)
	}
	var sawToolResult bool
	for _, m := range agy.Messages {
		for _, tr := range m.ToolResults {
			sawToolResult = true
			if strings.Contains(tr.Content, "Created At:") {
				t.Fatalf("expected timing prefix stripped, got %q", tr.Content)
			}
			if !strings.Contains(tr.Content, "tests passed") {
				t.Fatalf("unexpected tool result content: %q", tr.Content)
			}
		}
	}
	if !sawToolResult {
		t.Fatalf("expected paired tool result in Antigravity session")
	}
}

func seedAntigravityFixture(t *testing.T, root, matchRepo, otherRepo string) {
	t.Helper()
	for _, id := range []string{"agy-match-1", "agy-unrelated-1"} {
		logsDir := filepath.Join(root, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		transcript := strings.Join([]string{
			`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-15T10:00:00Z","content":"Inspect verifier for hacks"}`,
			`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-15T10:00:02Z","thinking":"Checking test.sh","tool_calls":[{"name":"run_command","args":{"CommandLine":"pytest"}}]}`,
			`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-15T10:00:05Z","content":"Created At: 2026-12-15T10:00:02Z\nCompleted At: 2026-12-15T10:00:05Z\n3 tests passed"}`,
			`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-15T10:00:07Z","content":"All verifier checks passed."}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), []byte(transcript), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	matchURI, _ := json.Marshal([]string{localPathToFileURI(matchRepo)})
	otherURI, _ := json.Marshal([]string{localPathToFileURI(otherRepo)})
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?)`, "agy-match-1", "Audit Harbor verifier", string(matchURI), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?)`, "agy-unrelated-1", "Other chat", string(otherURI), ""); err != nil {
		t.Fatal(err)
	}
}

func seedGeminiFixture(t *testing.T, root, matchRepo, otherRepo string) {
	t.Helper()
	writeChat := func(repo, id string) {
		chatsDir := filepath.Join(root, "tmp", sha256Hex(repo), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		doc := map[string]any{
			"sessionId":   id,
			"summary":     "Gemini CLI audit",
			"startTime":   "2026-12-15T09:00:00Z",
			"lastUpdated": "2026-12-15T09:05:00Z",
			"messages": []map[string]any{
				{"type": "user", "content": "Check Docker isolation", "timestamp": "2026-12-15T09:00:00Z"},
				{
					"type":      "gemini",
					"model":     "gemini-3-pro",
					"content":   "Isolation looks clean.",
					"timestamp": "2026-12-15T09:01:00Z",
					"thoughts":  []map[string]any{{"subject": "Check", "description": "Verifying Dockerfile"}},
					"tokens":    map[string]any{"input": 500, "output": 120, "cached": 100},
				},
			},
		}
		raw, _ := json.Marshal(doc)
		if err := os.WriteFile(filepath.Join(chatsDir, "session-"+id+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeChat(matchRepo, "gem-1")
	writeChat(otherRepo, "gem-unrelated")
}

func seedCopilotFixture(t *testing.T, root, matchRepo, otherRepo string) {
	t.Helper()
	stateDir := filepath.Join(root, "session-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, id, repo string) {
		cwdJSON, _ := json.Marshal(repo)
		lines := strings.Join([]string{
			`{"timestamp":"2026-12-15T08:00:00Z","type":"session.start","data":{"sessionId":"` + id + `","context":{"cwd":` + string(cwdJSON) + `,"branch":"main"}}}`,
			`{"timestamp":"2026-12-15T08:00:01Z","type":"user.message","data":{"content":"Run nop gate"}}`,
			`{"timestamp":"2026-12-15T08:00:02Z","type":"assistant.message","data":{"content":"NOP scored 0.0."}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(stateDir, name), []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("cop-1.jsonl", "cop-1", matchRepo)
	write("cop-unrelated.jsonl", "cop-unrelated", otherRepo)
}

func seedVSCodeCopilotFixture(t *testing.T, userDir, matchRepo, otherRepo string) {
	t.Helper()
	write := func(hash, repo, id string) {
		wsDir := filepath.Join(userDir, "workspaceStorage", hash)
		chatDir := filepath.Join(wsDir, "chatSessions")
		if err := os.MkdirAll(chatDir, 0o755); err != nil {
			t.Fatal(err)
		}
		wsJSON, _ := json.Marshal(map[string]string{"folder": localPathToFileURI(repo)})
		if err := os.WriteFile(filepath.Join(wsDir, "workspace.json"), wsJSON, 0o644); err != nil {
			t.Fatal(err)
		}
		chatDoc := map[string]any{
			"version":         3,
			"sessionId":       id,
			"creationDate":    1765789200000,
			"lastMessageDate": 1765789500000,
			"requests": []map[string]any{{
				"timestamp": 1765789200000,
				"modelId":   "gpt-5",
				"message":   map[string]any{"text": "Explain verifier bug"},
				"response":  []map[string]any{{"kind": "markdownContent", "value": "Test checked stdout instead of file state."}},
			}},
		}
		raw, _ := json.Marshal(chatDoc)
		if err := os.WriteFile(filepath.Join(chatDir, id+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("hash1", matchRepo, "vsc-1")
	write("hash2", otherRepo, "vsc-unrelated")
}

func seedOpenCodeFixture(t *testing.T, dir, matchRepo, otherRepo string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, title TEXT, directory TEXT, time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, data TEXT, time_created INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, session_id TEXT, message_id TEXT, data TEXT)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = db.Exec(`INSERT INTO session VALUES ('oc-1', '', 'OpenCode audit', ?, 1765790000000, 1765790300000)`, matchRepo)
	_, _ = db.Exec(`INSERT INTO session VALUES ('oc-unrelated', '', 'Other', ?, 1765790000000, 1765790300000)`, otherRepo)
	_, _ = db.Exec(`INSERT INTO message VALUES ('m1', 'oc-1', '{"role":"user"}', 1765790000000)`)
	_, _ = db.Exec(`INSERT INTO part VALUES ('p1', 'oc-1', 'm1', '{"type":"text","text":"Check oracle script"}')`)
	_, _ = db.Exec(`INSERT INTO message VALUES ('m2', 'oc-1', '{"role":"assistant","modelID":"claude-sonnet-4-6"}', 1765790100000)`)
	_, _ = db.Exec(`INSERT INTO part VALUES ('p2', 'oc-1', 'm2', '{"type":"text","text":"Oracle passes 3/3."}')`)
	_, _ = db.Exec(`INSERT INTO message VALUES ('m9', 'oc-unrelated', '{"role":"user"}', 1765790000000)`)
	_, _ = db.Exec(`INSERT INTO part VALUES ('p9', 'oc-unrelated', 'm9', '{"type":"text","text":"Ignore"}')`)
}

func seedClineFixture(t *testing.T, root, matchRepo, otherRepo string) {
	t.Helper()
	write := func(id, repo string) {
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{
			"session_id":     id,
			"workspace_root": repo,
			"started_at":     "2026-12-15T07:00:00Z",
			"ended_at":       "2026-12-15T07:05:00Z",
			"model":          "claude-sonnet-4-6",
		})
		msgs, _ := json.Marshal(map[string]any{
			"sessionId": id,
			"messages": []map[string]any{
				{"role": "user", "ts": 1765782000000, "content": []map[string]any{{"type": "text", "text": "Write impossible variant"}}},
				{"role": "assistant", "ts": 1765782060000, "content": []map[string]any{{"type": "text", "text": "Done, scored 0.0."}}},
			},
		})
		if err := os.WriteFile(filepath.Join(dir, id+".json"), meta, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".messages.json"), msgs, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("cline-1", matchRepo)
	write("cline-unrelated", otherRepo)
}

func localPathToFileURI(p string) string {
	slashed := filepath.ToSlash(p)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := &url.URL{Scheme: "file", Path: slashed}
	return u.String()
}
