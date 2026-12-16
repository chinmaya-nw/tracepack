# tracepack

Zero-dependency Go CLI that collects **Cursor**, **OpenAI Codex**, and **Claude Code** session traces for one or more user-specified project folders, **automatically masks secrets**, and bundles everything into a single form-ready `.zip` archive.

Built for hackathon trace submission via web forms (Google Forms, Tally, Typeform, Airtable, etc.). Secret redaction and Cursor/Codex log parsing are adapted from MIT-licensed [kenn-io/agentsview](https://github.com/kenn-io/agentsview) (`agentsview.io`).

---

## Quick Start (Participants)

### 0. Install (macOS / Linux / Git Bash)
```bash
curl -fsSL https://raw.githubusercontent.com/<OWNER>/<REPO>/main/install.sh | sh
```
*(Auto-detects Apple Silicon vs Intel macOS, Linux amd64/arm64, and Windows Git Bash, verifies SHA-256 against `checksums.txt`, and installs to `~/.local/bin/tracepack` without Gatekeeper quarantine.)*

### 1. Interactive mode (easiest)
Just run `tracepack` with no arguments:

```bash
./tracepack
```

It will prompt you for:
1. Optional team / participant name
2. One or more hackathon project folder paths (you can paste or drag-and-drop folders; press Enter when done)
3. Optional start date filter (`YYYY-MM-DD`)

It previews every matched session and asks for confirmation before creating the `.zip`.

### 2. One-line CLI mode
```bash
# Single or multiple project folders as positional arguments
./tracepack --team alpha --name "Aarav" --since 2026-12-10 ~/work/bench-fix ~/work/new-task

# Or with repeatable -f / --folder flags and explicit zip filename
./tracepack -f ~/work/bench-fix -f ~/work/new-task --team alpha -o alpha-traces.zip -y

# Preview matched sessions without creating a zip
./tracepack --dry-run ~/work/bench-fix

# Include only Cursor and Codex (skip Claude Code)
./tracepack --agents codex,cursor --team alpha ~/work/bench-fix
```

### 3. Direct trace folder input
If you already copied raw session files into a folder (or want to point directly at `~/.codex/sessions/2026/12/16` or an `agent-transcripts/` directory), you can pass that folder directly too:

```bash
./tracepack ~/.codex/sessions/2026/12/16 -o codex-day1.zip
```

---

## What Gets Packaged Inside the `.zip`

```text
<team>-traces-<timestamp>.zip
├── index.html                  # Self-contained HTML browser viewer (search + agent filters)
├── manifest.json               # Team metadata, folder list, token counts, redaction stats, SHA-256 hashes
├── README.txt                  # Quick guide for reviewers
├── sessions/
│   ├── codex__<id>.jsonl       # Normalized, secret-redacted transcript (1 JSON object per line)
│   ├── codex__<id>.html        # Standalone readable session page (collapsible thinking & tool calls)
│   ├── cursor-agent__<id>.jsonl
│   ├── cursor-ide__<id>.jsonl
│   └── ...
└── raw/                        # Optional (--include-raw): secret-redacted raw transcripts
```

### Privacy & Safety Guarantees
- **Strictly scoped to your folders:** Only sessions whose working directory / Cursor project slug matches your input folder(s) are included. Other personal or work repositories are never touched or packaged.
- **Read-only:** Never modifies your local Cursor, Codex, or Claude Code files.
- **Automatic secret masking:** Every prompt, response, thinking block, tool call argument, tool output, and optional raw file is scanned and masked before zipping (AWS, OpenAI, Anthropic, GitHub, GitLab, Hugging Face, PyPI, npm, Slack, Stripe, private keys, JWTs, basic-auth URLs, high-entropy assignments).
- **Form upload size check:** Uses maximum Deflate compression and warns if the `.zip` exceeds `--max-size-mb` (default `50` MB). Use `--no-html` for an even smaller JSONL-only archive.

---

## Supported Local Trace Stores

| Agent | Local Storage Read (Read-Only) |
| :--- | :--- |
| **OpenAI Codex** (CLI & VS Code extension) | `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl` & `~/.codex/archived_sessions/` (respects `$CODEX_HOME`) |
| **Cursor Agent** (CLI & IDE Agent) | `~/.cursor/projects/<encoded-path>/agent-transcripts/` (`.jsonl`, `.txt`, and `subagents/`) |
| **Cursor IDE** (Composer / Chat) | `globalStorage/state.vscdb` (`cursorDiskKV`) + `workspaceStorage/*/workspace.json` (macOS, Linux, Windows; pure-Go SQLite, no CGO) |
| **Claude Code** | `~/.claude/projects/<encoded-path>/*.jsonl` (respects `$CLAUDE_CONFIG_DIR`) |

---

## Building & Cross-Compiling (Organizers)

Requires Go 1.27+ (100% pure Go, `CGO_ENABLED=0` — cross-compiles cleanly from any OS):

```bash
# Build for current OS
make build

# Run all unit & end-to-end tests
make test

# Build release binaries for macOS (arm64/amd64), Linux (amd64/arm64), and Windows (amd64)
make dist
```

Distribute the `dist/tracepack-*` binaries to participants alongside your submission form link.
