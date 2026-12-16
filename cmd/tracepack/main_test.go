package main

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"tracepack/internal/matcher"
	"tracepack/internal/model"
	"tracepack/internal/packager"
	"tracepack/internal/parser"
)

func TestEndToEndDiscoveryRedactionAndZip(t *testing.T) {
	tmp := t.TempDir()

	// Create two hackathon repos + one unrelated personal repo.
	repoA := filepath.Join(tmp, "work", "bench-fix")
	repoB := filepath.Join(tmp, "work", "new-task")
	repoOther := filepath.Join(tmp, "work", "personal-notes")
	for _, d := range []string{repoA, repoB, repoOther} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	fakeOpenAIKey := "sk-proj-k7M2pQ9vX4nR8wL1zB6cT3yF5hJ0dG9sA2eU7mW4qK8xN1"
	fakeRealAWSKey := "AKIAQ7M4N9P2R5T8W3XZ"
	fakeHFToken := "hf_m8K3pQ9vX4nR7wL2zB6cT1yF5hJ0dG9sA4eU"

	// 1. Seed fake Codex sessions (one matching repoA, one unrelated repoOther).
	codexRoot := filepath.Join(tmp, "codex-home")
	codexDayDir := filepath.Join(codexRoot, "sessions", "2026", "12", "15")
	if err := os.MkdirAll(codexDayDir, 0o755); err != nil {
		t.Fatal(err)
	}

	codexMatchJSONL := strings.Join([]string{
		`{"timestamp":"2026-12-15T10:00:00Z","type":"session_meta","payload":{"id":"codex-sess-1","cwd":` + jsonQuote(repoA) + `,"git":{"branch":"fix/verifier"}}}`,
		`{"timestamp":"2026-12-15T10:00:01Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`,
		`{"timestamp":"2026-12-15T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Audit verifier reward hack. My key is ` + fakeOpenAIKey + `"}]}}`,
		`{"timestamp":"2026-12-15T10:00:03Z","type":"response_item","payload":{"type":"reasoning","summary":[{"text":"Inspecting test.sh for test leakage."}]}}`,
		`{"timestamp":"2026-12-15T10:00:04Z","type":"response_item","payload":{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"export AWS_ACCESS_KEY_ID=` + fakeRealAWSKey + ` && pytest\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"HF_TOKEN=` + fakeHFToken + `\n1 failed"}}`,
		`{"timestamp":"2026-12-15T10:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Found the reward hack in test.sh."}]}}`,
		`{"timestamp":"2026-12-15T10:00:07Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"output_tokens":350,"cached_input_tokens":400,"total_tokens":1550}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(codexDayDir, "rollout-2026-12-15-codex-sess-1.jsonl"), []byte(codexMatchJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	codexOtherJSONL := strings.Join([]string{
		`{"timestamp":"2026-12-15T11:00:00Z","type":"session_meta","payload":{"id":"codex-unrelated","cwd":` + jsonQuote(repoOther) + `}}`,
		`{"timestamp":"2026-12-15T11:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Top secret personal diary"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(codexDayDir, "rollout-2026-12-15-codex-unrelated.jsonl"), []byte(codexOtherJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Seed fake Cursor Agent transcripts (matching repoB + subagent, plus unrelated).
	cursorProjectsRoot := filepath.Join(tmp, "cursor-projects")
	slugB := matcher.EncodeCursorSlug(repoB)
	slugOther := matcher.EncodeCursorSlug(repoOther)

	cursorBDir := filepath.Join(cursorProjectsRoot, slugB, "agent-transcripts", "cursor-sess-1")
	cursorSubDir := filepath.Join(cursorBDir, "subagents")
	cursorOtherDir := filepath.Join(cursorProjectsRoot, slugOther, "agent-transcripts")
	for _, d := range []string{cursorSubDir, cursorOtherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cursorJSONL := strings.Join([]string{
		`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Tuesday, Dec 15, 2026, 2:30 PM (UTC+0)</timestamp>\n<user_query>Build a hard Harbor task for repoB</user_query>"}]}}`,
		`{"role":"assistant","message":{"model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"Checking task.toml requirements"},{"type":"tool_use","id":"tu_1","name":"Write","input":{"path":"task.toml","token":"` + fakeOpenAIKey + `"}},{"type":"text","text":"Drafted task.toml and oracle solve.sh."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cursorBDir, "cursor-sess-1.jsonl"), []byte(cursorJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	cursorPlainSub := "user:\nRun blind QA check\nassistant:\n[Thinking]\n  Validating oracle script\n[Tool call] Shell\n  harbor run -a oracle\nAll checks passed.\n"
	if err := os.WriteFile(filepath.Join(cursorSubDir, "sub-1.txt"), []byte(cursorPlainSub), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(cursorOtherDir, "unrelated.jsonl"), []byte(`{"role":"user","message":{"content":"ignore me"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Seed fake Cursor IDE state.vscdb (one composer for repoA, one for repoOther).
	cursorUserDir := filepath.Join(tmp, "cursor-user")
	globalStorageDir := filepath.Join(cursorUserDir, "globalStorage")
	if err := os.MkdirAll(globalStorageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedCursorIDEDB(t, filepath.Join(globalStorageDir, "state.vscdb"), repoA, repoOther, fakeHFToken)

	// Run discovery across repoA + repoB.
	folderSet, err := matcher.NewSet([]string{repoA, repoB})
	if err != nil {
		t.Fatalf("NewSet failed: %v", err)
	}

	disc, err := parser.Discover(context.Background(), parser.DiscoverOptions{
		Folders:            folderSet,
		CodexDirs:          []string{codexRoot},
		CursorProjectsDirs: []string{cursorProjectsRoot},
		CursorUserDirs:     []string{cursorUserDir},
		ClaudeProjectsDirs: []string{filepath.Join(tmp, "no-claude")},
		IncludeRaw:         true,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(disc.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", disc.Warnings)
	}

	// Expect exactly 4 sessions: 1 codex (repoA), 2 cursor-agent (repoB + subagent), 1 cursor-ide (repoA).
	if len(disc.Sessions) != 4 {
		t.Fatalf("expected 4 sessions, got %d: %+v", len(disc.Sessions), disc.Sessions)
	}

	// Verify none of the unrelated sessions leaked in.
	for _, s := range disc.Sessions {
		if strings.Contains(s.ID, "unrelated") || strings.Contains(s.Cwd, "personal-notes") {
			t.Fatalf("unrelated session leaked into results: %+v", s)
		}
	}

	// Verify subagent linkage on cursor-agent sub-1.
	var foundSub bool
	for _, s := range disc.Sessions {
		if s.ID == "sub-1" {
			foundSub = true
			if s.ParentSessionID != "cursor-sess-1" {
				t.Fatalf("expected subagent parent cursor-sess-1, got %q", s.ParentSessionID)
			}
		}
	}
	if !foundSub {
		t.Fatalf("expected cursor subagent session sub-1")
	}

	// Package into zip and inspect every entry.
	outZip := filepath.Join(tmp, "submission.zip")
	res, err := packager.WriteZip(disc.Sessions, packager.Options{
		OutputPath:   outZip,
		Team:         "alpha",
		Participant:  "Aarav",
		ToolVersion:  version,
		InputFolders: []string{repoA, repoB},
		AgentsFilter: []model.AgentType{model.AgentCodex, model.AgentCursorAgent, model.AgentCursorIDE},
		IncludeHTML:  true,
		IncludeRaw:   true,
	})
	if err != nil {
		t.Fatalf("WriteZip failed: %v", err)
	}
	if res.Manifest.SessionCount != 4 {
		t.Fatalf("expected manifest session_count=4, got %d", res.Manifest.SessionCount)
	}
	if res.Manifest.Redactions.TotalRedacted < 4 {
		t.Fatalf("expected >=4 secrets redacted, got %d (%+v)", res.Manifest.Redactions.TotalRedacted, res.Manifest.Redactions)
	}

	// Verify zip integrity, required files, and zero leaked secrets anywhere in the zip.
	zr, err := zip.OpenReader(outZip)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zr.Close()

	files := make(map[string]string)
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", zf.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", zf.Name, err)
		}
		content := string(b)
		files[zf.Name] = content

		// Assert ZERO secret leaks anywhere inside any file in the zip!
		for _, secret := range []string{fakeOpenAIKey, fakeRealAWSKey, fakeHFToken} {
			if strings.Contains(content, secret) {
				t.Fatalf("SECRET LEAKED in zip entry %s: found %s", zf.Name, secret)
			}
		}
	}

	for _, required := range []string{"manifest.json", "index.html", "README.txt"} {
		if _, ok := files[required]; !ok {
			t.Fatalf("missing required zip entry %s", required)
		}
	}

	var parsedManifest model.Manifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &parsedManifest); err != nil {
		t.Fatalf("invalid manifest.json: %v", err)
	}
	if parsedManifest.Team != "alpha" || parsedManifest.SessionCount != 4 {
		t.Fatalf("unexpected manifest: %+v", parsedManifest)
	}
	for _, ms := range parsedManifest.Sessions {
		if _, ok := files[ms.JSONLPath]; !ok {
			t.Fatalf("manifest references missing jsonl %s", ms.JSONLPath)
		}
		if _, ok := files[ms.HTMLPath]; !ok {
			t.Fatalf("manifest references missing html %s", ms.HTMLPath)
		}
	}
}

func TestCLIRunFlagMode(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "my-bench")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(tmp, "codex")
	dayDir := filepath.Join(codexDir, "sessions", "2026", "12", "16")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := strings.Join([]string{
		`{"timestamp":"2026-12-16T05:00:00Z","type":"session_meta","payload":{"id":"cli-test-1","cwd":` + jsonQuote(repo) + `}}`,
		`{"timestamp":"2026-12-16T05:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix flaky Docker test"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dayDir, "rollout-cli-test-1.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	outZip := filepath.Join(tmp, "out.zip")
	err := run([]string{
		"--team", "beta",
		"--codex-dir", codexDir,
		"--cursor-projects-dir", filepath.Join(tmp, "none1"),
		"--cursor-user-dir", filepath.Join(tmp, "none2"),
		"--claude-projects-dir", filepath.Join(tmp, "none3"),
		"--since", "2026-12-16",
		"-o", outZip,
		"-y",
		repo,
	})
	if err != nil {
		t.Fatalf("run() failed: %v", err)
	}
	if _, err := os.Stat(outZip); err != nil {
		t.Fatalf("expected zip at %s: %v", outZip, err)
	}
}

func seedCursorIDEDB(t *testing.T, dbPath, matchRepo, otherRepo, secretToken string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`)
	if err != nil {
		t.Fatal(err)
	}

	matchComposer := map[string]any{
		"name":          "Fix harness isolation",
		"createdAt":     1765800000000,
		"lastUpdatedAt": 1765800600000,
		"workspaceIdentifier": map[string]any{
			"uri": map[string]any{"fsPath": matchRepo},
		},
		"fullConversationHeadersOnly": []map[string]any{
			{"bubbleId": "b1", "type": 1},
			{"bubbleId": "b2", "type": 2},
		},
	}
	otherComposer := map[string]any{
		"name":          "Unrelated chat",
		"createdAt":     1765800000000,
		"lastUpdatedAt": 1765800600000,
		"workspaceIdentifier": map[string]any{
			"uri": map[string]any{"fsPath": otherRepo},
		},
		"fullConversationHeadersOnly": []map[string]any{
			{"bubbleId": "b9", "type": 1},
		},
	}
	b1 := map[string]any{
		"type":      1,
		"text":      "Please check Dockerfile for test leaks.",
		"createdAt": "2026-12-15T12:00:00Z",
	}
	b2 := map[string]any{
		"type":      2,
		"text":      "Updated Dockerfile to isolate verifier tests.",
		"createdAt": "2026-12-15T12:01:00Z",
		"modelInfo": map[string]any{"modelName": "claude-sonnet-4-6"},
		"toolFormerData": map[string]any{
			"toolCallId": "tc-ide-1",
			"name":       "run_terminal_cmd",
			"rawArgs":    `{"command":"echo ` + secretToken + `"}`,
			"result":     `"exit 0"`,
		},
	}
	b9 := map[string]any{"type": 1, "text": "Personal note"}

	insert := func(k string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, raw); err != nil {
			t.Fatal(err)
		}
	}

	insert("composerData:ide-sess-1", matchComposer)
	insert("composerData:ide-unrelated", otherComposer)
	insert("bubbleId:ide-sess-1:b1", b1)
	insert("bubbleId:ide-sess-1:b2", b2)
	insert("bubbleId:ide-unrelated:b9", b9)
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
