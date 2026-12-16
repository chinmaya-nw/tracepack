package packager

import (
	"bytes"
	"html/template"
	"time"

	"tracepack/internal/model"
)

var indexTmpl = template.Must(template.New("index").Funcs(template.FuncMap{
	"fmtTime": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
}).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Hackathon Session Traces{{if .Team}} — {{.Team}}{{end}}</title>
<style>
  :root { --bg:#0f172a; --card:#1e293b; --muted:#94a3b8; --text:#e2e8f0; --border:#334155; --accent:#38bdf8; --green:#34d399; --amber:#fbbf24; }
  * { box-sizing:border-box; }
  body { margin:0; font-family:ui-sans-serif,system-ui,-apple-system,sans-serif; background:var(--bg); color:var(--text); line-height:1.5; }
  .wrap { max-width:1180px; margin:0 auto; padding:28px 20px 60px; }
  h1 { margin:0 0 6px; font-size:24px; }
  .sub { color:var(--muted); font-size:14px; margin-bottom:20px; }
  .stats { display:grid; grid-template-columns:repeat(auto-fit,minmax(160px,1fr)); gap:12px; margin-bottom:20px; }
  .stat { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px 16px; }
  .stat .k { font-size:12px; color:var(--muted); text-transform:uppercase; letter-spacing:.05em; }
  .stat .v { font-size:22px; font-weight:700; margin-top:4px; }
  .controls { display:flex; gap:10px; flex-wrap:wrap; margin-bottom:16px; align-items:center; }
  input[type=search] { flex:1; min-width:220px; background:var(--card); color:var(--text); border:1px solid var(--border); border-radius:8px; padding:9px 12px; font-size:14px; }
  .pill { background:var(--card); color:var(--text); border:1px solid var(--border); border-radius:999px; padding:6px 12px; font-size:13px; cursor:pointer; }
  .pill.active { background:var(--accent); color:#0f172a; border-color:var(--accent); font-weight:600; }
  table { width:100%; border-collapse:collapse; background:var(--card); border:1px solid var(--border); border-radius:10px; overflow:hidden; font-size:13px; }
  th, td { text-align:left; padding:10px 12px; border-bottom:1px solid var(--border); vertical-align:top; }
  th { color:var(--muted); font-weight:600; background:#162033; }
  tr:last-child td { border-bottom:none; }
  .badge { display:inline-block; padding:2px 8px; border-radius:999px; font-size:11px; font-weight:600; background:#334155; color:#e2e8f0; white-space:nowrap; }
  .badge-codex { background:#065f46; color:#a7f3d0; }
  .badge-cursor-agent, .badge-cursor-ide { background:#1e3a8a; color:#bfdbfe; }
  .badge-claude { background:#7c2d12; color:#fed7aa; }
  .badge-antigravity, .badge-gemini { background:#4c1d95; color:#ddd6fe; }
  .badge-copilot, .badge-vscode-copilot { background:#134e4a; color:#99f6e4; }
  .badge-opencode, .badge-cline, .badge-aider { background:#713f12; color:#fef08a; }
  a { color:var(--accent); text-decoration:none; }
  a:hover { text-decoration:underline; }
  .mono { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12px; }
  .muted { color:var(--muted); }
</style>
</head>
<body>
<div class="wrap">
  <h1>Session Traces Bundle{{if .Team}} — {{.Team}}{{end}}</h1>
  <div class="sub">
    {{if .Participant}}Participant: <strong>{{.Participant}}</strong> · {{end}}
    Generated {{fmtTime .GeneratedAt}} · Tool {{.ToolVersion}} ·
    <a href="manifest.json">manifest.json</a>
  </div>

  <div class="stats">
    <div class="stat"><div class="k">Sessions</div><div class="v">{{.SessionCount}}</div></div>
    <div class="stat"><div class="k">Messages</div><div class="v">{{.MessageCount}}</div></div>
    <div class="stat"><div class="k">Total Tokens</div><div class="v">{{.TotalUsage.TotalTokens}}</div></div>
    <div class="stat"><div class="k">Secrets Redacted</div><div class="v" style="color:var(--green)">{{.Redactions.TotalRedacted}}</div></div>
  </div>

  <div class="controls">
    <input id="q" type="search" placeholder="Filter by title, project, model, or session ID...">
    <button class="pill active" data-agent="all">All ({{.SessionCount}})</button>
    {{range $agent, $cnt := .ByAgent}}
    <button class="pill" data-agent="{{$agent}}">{{$agent}} ({{$cnt}})</button>
    {{end}}
  </div>

  <table>
    <thead>
      <tr>
        <th>Agent</th>
        <th>Started (UTC)</th>
        <th>Project</th>
        <th>Title / First Prompt</th>
        <th>Msgs / Tools</th>
        <th>Files</th>
      </tr>
    </thead>
    <tbody id="rows">
      {{range .Sessions}}
      <tr data-agent="{{.Agent}}" data-search="{{.Agent}} {{.Project}} {{.Title}} {{.Model}} {{.ID}}">
        <td><span class="badge badge-{{.Agent}}">{{.Agent}}</span></td>
        <td class="mono" style="white-space:nowrap">{{fmtTime .StartedAt}}</td>
        <td><strong>{{.Project}}</strong>{{if .GitBranch}}<div class="muted mono">{{.GitBranch}}</div>{{end}}</td>
        <td>
          {{if .HTMLPath}}<a href="{{.HTMLPath}}"><strong>{{if .Title}}{{.Title}}{{else}}(untitled){{end}}</strong></a>{{else}}<strong>{{.Title}}</strong>{{end}}
          <div class="muted mono">{{.ID}}{{if .Model}} · {{.Model}}{{end}}</div>
        </td>
        <td class="mono" style="white-space:nowrap">{{.MessageCount}} / {{.ToolCallCount}}</td>
        <td class="mono" style="white-space:nowrap">
          {{if .HTMLPath}}<a href="{{.HTMLPath}}">HTML</a> · {{end}}<a href="{{.JSONLPath}}">JSONL</a>{{if .RawPath}} · <a href="{{.RawPath}}">RAW</a>{{end}}
        </td>
      </tr>
      {{end}}
    </tbody>
  </table>
</div>
<script>
(function(){
  var active = 'all';
  var q = document.getElementById('q');
  var rows = Array.from(document.querySelectorAll('#rows tr'));
  function apply(){
    var term = (q.value || '').toLowerCase();
    rows.forEach(function(r){
      var okAgent = (active === 'all' || r.dataset.agent === active);
      var okText = (!term || r.dataset.search.toLowerCase().indexOf(term) !== -1);
      r.style.display = (okAgent && okText) ? '' : 'none';
    });
  }
  q.addEventListener('input', apply);
  document.querySelectorAll('.pill').forEach(function(btn){
    btn.addEventListener('click', function(){
      document.querySelectorAll('.pill').forEach(function(b){ b.classList.remove('active'); });
      btn.classList.add('active');
      active = btn.dataset.agent;
      apply();
    });
  });
})();
</script>
</body>
</html>
`))

var sessionTmpl = template.Must(template.New("session").Funcs(template.FuncMap{
	"fmtTime": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	},
}).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Agent}} — {{.ID}}</title>
<style>
  :root { --bg:#0f172a; --card:#1e293b; --muted:#94a3b8; --text:#e2e8f0; --border:#334155; --accent:#38bdf8; }
  * { box-sizing:border-box; }
  body { margin:0; font-family:ui-sans-serif,system-ui,-apple-system,sans-serif; background:var(--bg); color:var(--text); line-height:1.55; }
  .wrap { max-width:980px; margin:0 auto; padding:24px 20px 60px; }
  a { color:var(--accent); text-decoration:none; }
  .meta { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px 16px; margin:12px 0 22px; font-size:13px; color:var(--muted); }
  .meta strong { color:var(--text); }
  .msg { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px 16px; margin-bottom:14px; }
  .msg.role-user { border-left:4px solid #38bdf8; }
  .msg.role-assistant { border-left:4px solid #34d399; }
  .msg.role-system { border-left:4px solid #fbbf24; opacity:.9; }
  .hdr { display:flex; justify-content:space-between; gap:10px; font-size:12px; color:var(--muted); margin-bottom:8px; }
  .role { font-weight:700; text-transform:uppercase; color:var(--text); letter-spacing:.04em; }
  pre { white-space:pre-wrap; word-break:break-word; margin:0; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12.5px; }
  .body { white-space:pre-wrap; word-break:break-word; font-size:14px; }
  details { margin-top:10px; background:#141e30; border:1px solid var(--border); border-radius:8px; padding:8px 10px; }
  summary { cursor:pointer; font-size:12.5px; color:var(--accent); font-weight:600; }
  details pre { margin-top:8px; color:#cbd5e1; max-height:420px; overflow:auto; }
</style>
</head>
<body>
<div class="wrap">
  <div><a href="../index.html">← Back to all sessions</a></div>
  <h2 style="margin:10px 0 4px">{{if .Title}}{{.Title}}{{else}}{{.ID}}{{end}}</h2>
  <div class="meta">
    Agent: <strong>{{.Agent}}</strong> ·
    Session ID: <strong>{{.ID}}</strong>
    {{if .Project}} · Project: <strong>{{.Project}}</strong>{{end}}
    {{if .GitBranch}} · Branch: <strong>{{.GitBranch}}</strong>{{end}}
    {{if .Model}} · Model: <strong>{{.Model}}</strong>{{end}}
    {{if not .StartedAt.IsZero}} · Started: <strong>{{fmtTime .StartedAt}}</strong>{{end}}
    {{if .Usage.TotalTokens}} · Tokens: <strong>{{.Usage.TotalTokens}}</strong>{{end}}
  </div>
  {{range .Messages}}
  <div class="msg role-{{.Role}}">
    <div class="hdr">
      <span class="role">#{{.Ordinal}} {{.Role}}{{if .Model}} ({{.Model}}){{end}}</span>
      <span>{{fmtTime .Timestamp}}</span>
    </div>
    {{if .Thinking}}
    <details>
      <summary>Thinking</summary>
      <pre>{{.Thinking}}</pre>
    </details>
    {{end}}
    {{if .Content}}
    <div class="body">{{.Content}}</div>
    {{end}}
    {{range .ToolCalls}}
    <details>
      <summary>Tool Call: {{.Name}}{{if .ID}} ({{.ID}}){{end}}</summary>
      <pre>{{.InputJSON}}</pre>
    </details>
    {{end}}
    {{range .ToolResults}}
    <details>
      <summary>Tool Result{{if .ToolCallID}} ({{.ToolCallID}}){{end}}{{if .IsError}} [ERROR]{{end}}</summary>
      <pre>{{.Content}}</pre>
    </details>
    {{end}}
  </div>
  {{end}}
</div>
</body>
</html>
`))

func renderIndexHTML(m model.Manifest) ([]byte, error) {
	var buf bytes.Buffer
	if err := indexTmpl.Execute(&buf, m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderSessionHTML(s *model.Session) ([]byte, error) {
	var buf bytes.Buffer
	if err := sessionTmpl.Execute(&buf, s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
