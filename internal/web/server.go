package web

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/myharness/harness/internal/store"
)

// Server serves a read-only local observability dashboard over the SQLite WAL event store.
type Server struct {
	Store *store.Store
}

// NewHandler returns an http.Handler exposing the dashboard UI and read-only JSON APIs.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/runs", s.handleRuns)
	mux.HandleFunc("/api/cost", s.handleCost)
	mux.HandleFunc("/api/runs/", s.handleRunSubpath)
	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(dashboardHTML))
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.Store.ListRuns(r.Context(), 50)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, runs)
}

func (s *Server) handleCost(w http.ResponseWriter, r *http.Request) {
	runID := r.URL.Query().Get("run_id")
	rows, err := s.Store.UsageByModel(r.Context(), runID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, rows)
}

func (s *Server) handleRunSubpath(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/runs/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	runID := parts[0]
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}

	switch sub {
	case "":
		run, err := s.Store.GetRun(r.Context(), runID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if run == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, run)
	case "events":
		evs, err := s.Store.ListEvents(r.Context(), runID, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, evs)
	case "files":
		files, err := s.Store.ListFilesTouched(r.Context(), runID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, files)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

const dashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>MyHarness — Cost & Trace Dashboard</title>
<style>
  :root { --bg:#0d1117; --card:#161b22; --border:#30363d; --fg:#e6edf3; --muted:#8b949e; --green:#3fb950; --yellow:#d29922; --red:#f85149; --blue:#58a6ff; }
  * { box-sizing:border-box; }
  body { margin:0; font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--fg); padding:24px; }
  h1 { margin:0 0 4px; font-size:20px; }
  .sub { color:var(--muted); margin-bottom:20px; font-size:13px; }
  .grid { display:grid; grid-template-columns:repeat(auto-fit,minmax(190px,1fr)); gap:12px; margin-bottom:20px; }
  .card { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px 16px; }
  .kpi-label { color:var(--muted); font-size:12px; text-transform:uppercase; letter-spacing:.04em; }
  .kpi-val { font-size:24px; font-weight:700; margin-top:4px; }
  .green { color:var(--green); } .yellow { color:var(--yellow); } .red { color:var(--red); } .blue { color:var(--blue); }
  table { width:100%; border-collapse:collapse; font-size:13px; }
  th, td { text-align:left; padding:8px 10px; border-bottom:1px solid var(--border); }
  th { color:var(--muted); font-weight:600; font-size:12px; text-transform:uppercase; }
  tr.clickable { cursor:pointer; }
  tr.clickable:hover { background:#1f2630; }
  .pill { display:inline-block; padding:2px 8px; border-radius:999px; font-size:11px; font-weight:600; background:#21262d; }
  .pill.completed { color:var(--green); } .pill.failed, .pill.budget_exceeded { color:var(--red); } .pill.running { color:var(--yellow); }
  .split { display:grid; grid-template-columns:1.2fr 1fr; gap:16px; margin-top:16px; }
  @media (max-width:960px) { .split { grid-template-columns:1fr; } }
  .ev { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12px; padding:6px 0; border-bottom:1px solid #21262d; word-break:break-word; }
  .ev-kind { color:var(--blue); font-weight:600; margin-right:8px; }
  .mono { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; }
</style>
</head>
<body>
  <h1>MyHarness — Read-Only Cost &amp; Trace Dashboard</h1>
  <div class="sub">Live view over SQLite WAL (.harness/harness.db) &bull; Click any run to inspect its canonical event timeline</div>

  <div class="grid" id="kpis"></div>

  <div class="card">
    <h3 style="margin:0 0 10px;font-size:14px;">Cost &amp; Prompt-Cache Savings by Model</h3>
    <table id="cost-table"><thead><tr><th>Model</th><th>Runs</th><th>Input</th><th>Cached</th><th>Cache Hit</th><th>Output</th><th>Cost USD</th><th>Cache Saved</th></tr></thead><tbody></tbody></table>
  </div>

  <div class="split">
    <div class="card">
      <h3 style="margin:0 0 10px;font-size:14px;">Recent Runs</h3>
      <table id="runs-table"><thead><tr><th>Run ID</th><th>Backend / Model</th><th>Status</th><th>Cache Hit</th><th>Cost</th></tr></thead><tbody></tbody></table>
    </div>
    <div class="card">
      <h3 id="trace-title" style="margin:0 0 10px;font-size:14px;">Event Timeline</h3>
      <div id="trace-files" style="color:var(--muted);font-size:12px;margin-bottom:8px;"></div>
      <div id="trace-body" style="max-height:520px;overflow:auto;">Select a run on the left to inspect events.</div>
    </div>
  </div>

<script>
const fmtTok = n => n >= 1e6 ? (n/1e6).toFixed(2)+'M' : n >= 1e3 ? (n/1e3).toFixed(1)+'k' : String(n||0);
const esc = s => String(s||'').replace(/[&<>]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]));

async function load() {
  const [runs, cost] = await Promise.all([
    fetch('/api/runs').then(r => r.json()),
    fetch('/api/cost').then(r => r.json()),
  ]);

  let totCost = 0, totSaved = 0, totIn = 0, totCached = 0, localRuns = 0;
  (cost || []).forEach(m => { totCost += m.cost_usd; totSaved += m.cache_savings_usd; totIn += m.input_tokens; totCached += m.cached_input_tokens; });
  (runs || []).forEach(r => { if ((r.model||'').startsWith('local/') || (r.model||'').startsWith('ollama/')) localRuns++; });
  const hitPct = totIn > 0 ? (100 * totCached / totIn).toFixed(1) : '0.0';

  document.getElementById('kpis').innerHTML = [
    ['Total Runs', (runs||[]).length, 'blue'],
    ['Local $0 Runs', localRuns, 'green'],
    ['Total Spend', '$' + totCost.toFixed(4), 'yellow'],
    ['Saved by Caching', '$' + totSaved.toFixed(4), 'green'],
    ['Overall Cache Hit', hitPct + '%', 'blue'],
  ].map(([l,v,c]) => '<div class="card"><div class="kpi-label">'+l+'</div><div class="kpi-val '+c+'">'+v+'</div></div>').join('');

  document.querySelector('#cost-table tbody').innerHTML = (cost||[]).map(m => {
    const h = m.input_tokens > 0 ? (100*m.cached_input_tokens/m.input_tokens).toFixed(1)+'%' : '0.0%';
    return '<tr><td class="mono">'+esc(m.model)+'</td><td>'+m.runs+'</td><td>'+fmtTok(m.input_tokens)+'</td><td>'+fmtTok(m.cached_input_tokens)+'</td><td class="blue">'+h+'</td><td>'+fmtTok(m.output_tokens)+'</td><td class="yellow">$'+m.cost_usd.toFixed(4)+'</td><td class="green">$'+m.cache_savings_usd.toFixed(4)+'</td></tr>';
  }).join('') || '<tr><td colspan="8" style="color:var(--muted)">No usage recorded yet.</td></tr>';

  document.querySelector('#runs-table tbody').innerHTML = (runs||[]).map(r => {
    const h = r.input_tokens > 0 ? (100*r.cached_input_tokens/r.input_tokens).toFixed(0)+'%' : '0%';
    return '<tr class="clickable" onclick="loadTrace(\''+esc(r.run_id)+'\')"><td class="mono">'+esc(r.run_id)+'</td><td class="mono">'+esc(r.backend)+' / '+esc(r.model)+'</td><td><span class="pill '+esc(r.status)+'">'+esc(r.status)+'</span></td><td>'+h+'</td><td class="yellow">$'+r.cost_usd.toFixed(4)+'</td></tr>';
  }).join('');
}

async function loadTrace(runId) {
  document.getElementById('trace-title').textContent = 'Event Timeline — ' + runId;
  const [evs, files] = await Promise.all([
    fetch('/api/runs/' + encodeURIComponent(runId) + '/events').then(r => r.json()),
    fetch('/api/runs/' + encodeURIComponent(runId) + '/files').then(r => r.json()),
  ]);
  document.getElementById('trace-files').textContent = (files && files.length) ? ('Files touched: ' + files.join(', ')) : 'No files modified.';
  document.getElementById('trace-body').innerHTML = (evs||[]).map(e => {
    let summary = JSON.stringify(e.payload);
    if (summary.length > 220) summary = summary.slice(0, 217) + '...';
    return '<div class="ev"><span class="ev-kind">#'+e.seq+' '+esc(e.kind)+'</span><span>'+esc(summary)+'</span></div>';
  }).join('');
}

load();
</script>
</body>
</html>
`
