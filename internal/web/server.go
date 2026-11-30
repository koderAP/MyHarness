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
  :root { --bg:#0b0f17; --card:#131923; --card2:#18202c; --border:#263041; --fg:#e6edf3; --muted:#8b9bb4; --green:#3fb950; --yellow:#e3b341; --red:#f85149; --blue:#58a6ff; --purple:#bc8cff; }
  * { box-sizing:border-box; }
  body { margin:0; font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--fg); padding:24px; max-width:1440px; margin-inline:auto; }
  .topbar { display:flex; align-items:center; justify-content:space-between; gap:12px; margin-bottom:20px; flex-wrap:wrap; }
  h1 { margin:0; font-size:20px; letter-spacing:-.01em; }
  .sub { color:var(--muted); font-size:12px; margin-top:2px; }
  .btn { background:var(--card2); color:var(--fg); border:1px solid var(--border); border-radius:8px; padding:6px 12px; font-size:12px; cursor:pointer; font-weight:600; }
  .btn:hover { border-color:var(--blue); }
  .btn.active { background:#1c2d42; border-color:var(--blue); color:var(--blue); }
  .grid { display:grid; grid-template-columns:repeat(auto-fit,minmax(190px,1fr)); gap:12px; margin-bottom:18px; }
  .card { background:var(--card); border:1px solid var(--border); border-radius:12px; padding:16px; }
  .kpi-label { color:var(--muted); font-size:11px; text-transform:uppercase; letter-spacing:.05em; }
  .kpi-val { font-size:24px; font-weight:700; margin-top:4px; }
  .green { color:var(--green); } .yellow { color:var(--yellow); } .red { color:var(--red); } .blue { color:var(--blue); } .purple { color:var(--purple); }
  table { width:100%; border-collapse:collapse; font-size:13px; }
  th, td { text-align:left; padding:8px 10px; border-bottom:1px solid var(--border); }
  th { color:var(--muted); font-weight:600; font-size:11px; text-transform:uppercase; letter-spacing:.04em; }
  tr.clickable { cursor:pointer; transition:background .12s; }
  tr.clickable:hover, tr.selected { background:#1b2433; }
  .pill { display:inline-block; padding:2px 8px; border-radius:999px; font-size:11px; font-weight:600; background:#212836; }
  .pill.completed { color:var(--green); } .pill.failed, .pill.budget_exceeded { color:var(--red); } .pill.running, .pill.interrupted { color:var(--yellow); }
  .bar-wrap { display:flex; align-items:center; gap:8px; margin:6px 0; font-size:12px; }
  .bar-track { flex:1; height:10px; background:#1c2331; border-radius:999px; overflow:hidden; display:flex; }
  .bar-spend { background:var(--yellow); height:100%; }
  .bar-saved { background:var(--green); height:100%; }
  .split { display:grid; grid-template-columns:1.1fr 1fr; gap:16px; margin-top:16px; }
  @media (max-width:980px) { .split { grid-template-columns:1fr; } }
  .filters { display:flex; gap:6px; flex-wrap:wrap; margin-bottom:10px; }
  .ev { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12px; padding:7px 8px; border-bottom:1px solid #1d2533; display:flex; gap:10px; align-items:flex-start; }
  .ev-badge { min-width:86px; font-weight:700; font-size:11px; padding:1px 6px; border-radius:6px; text-align:center; background:#1c2331; }
  .ev-badge.tool { color:var(--blue); } .ev-badge.edit { color:var(--green); } .ev-badge.usage { color:var(--yellow); } .ev-badge.err { color:var(--red); } .ev-badge.msg { color:var(--purple); }
  .mono { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; }
  select { background:var(--card2); color:var(--fg); border:1px solid var(--border); border-radius:6px; padding:5px 8px; font-size:12px; }
</style>
</head>
<body>
  <div class="topbar">
    <div>
      <h1>MyHarness — Cost &amp; Trace Dashboard</h1>
      <div class="sub">Read-only observability over SQLite WAL (.harness/harness.db)</div>
    </div>
    <div style="display:flex;gap:8px;align-items:center;">
      <button id="live-btn" class="btn" onclick="toggleLive()">Live Auto-Refresh: OFF</button>
      <button class="btn" onclick="load()">Refresh Now</button>
    </div>
  </div>

  <div class="grid" id="kpis"></div>

  <div class="split" style="margin-top:0;">
    <div class="card">
      <h3 style="margin:0 0 10px;font-size:14px;">Cost &amp; Prompt-Cache Savings by Model</h3>
      <table id="cost-table"><thead><tr><th>Model</th><th>Runs</th><th>In / Cached</th><th>Hit %</th><th>Cost</th><th>Saved</th></tr></thead><tbody></tbody></table>
      <div id="savings-bars" style="margin-top:12px;"></div>
    </div>
    <div class="card">
      <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:10px;gap:8px;flex-wrap:wrap;">
        <h3 style="margin:0;font-size:14px;">Side-by-Side Run Diff</h3>
        <div style="display:flex;gap:6px;">
          <select id="diff-a" onchange="renderDiff()"></select>
          <select id="diff-b" onchange="renderDiff()"></select>
        </div>
      </div>
      <table id="diff-table"><thead><tr><th>Metric</th><th id="diff-ha">Run A</th><th id="diff-hb">Run B</th></tr></thead><tbody></tbody></table>
    </div>
  </div>

  <div class="split">
    <div class="card">
      <h3 style="margin:0 0 10px;font-size:14px;">Recent Runs</h3>
      <table id="runs-table"><thead><tr><th>Run ID</th><th>Backend / Model</th><th>Status</th><th>Hit %</th><th>Cost</th></tr></thead><tbody></tbody></table>
    </div>
    <div class="card">
      <h3 id="trace-title" style="margin:0 0 8px;font-size:14px;">Event Timeline</h3>
      <div id="trace-files" style="color:var(--muted);font-size:12px;margin-bottom:8px;"></div>
      <div class="filters">
        <button class="btn active" data-f="all" onclick="setFilter('all')">All</button>
        <button class="btn" data-f="tool" onclick="setFilter('tool')">Tools</button>
        <button class="btn" data-f="edit" onclick="setFilter('edit')">Edits</button>
        <button class="btn" data-f="usage" onclick="setFilter('usage')">Usage</button>
        <button class="btn" data-f="err" onclick="setFilter('err')">Errors</button>
      </div>
      <div id="trace-body" style="max-height:480px;overflow:auto;">Select a run on the left to inspect events.</div>
    </div>
  </div>

<script>
const fmtTok = n => n >= 1e6 ? (n/1e6).toFixed(2)+'M' : n >= 1e3 ? (n/1e3).toFixed(1)+'k' : String(n||0);
const esc = s => String(s||'').replace(/[&<>]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]));

let allRuns = [], activeRunId = '', activeEvents = [], activeFilter = 'all', liveTimer = null;

function toggleLive() {
  const btn = document.getElementById('live-btn');
  if (liveTimer) {
    clearInterval(liveTimer); liveTimer = null;
    btn.textContent = 'Live Auto-Refresh: OFF'; btn.classList.remove('active');
  } else {
    liveTimer = setInterval(load, 3000);
    btn.textContent = 'Live Auto-Refresh: ON (3s)'; btn.classList.add('active');
    load();
  }
}

function setFilter(f) {
  activeFilter = f;
  document.querySelectorAll('.filters .btn').forEach(b => b.classList.toggle('active', b.dataset.f === f));
  renderEvents();
}

async function load() {
  const [runs, cost] = await Promise.all([
    fetch('/api/runs').then(r => r.json()),
    fetch('/api/cost').then(r => r.json()),
  ]);
  allRuns = runs || [];

  let totCost = 0, totSaved = 0, totIn = 0, totCached = 0, localRuns = 0;
  (cost || []).forEach(m => { totCost += m.cost_usd; totSaved += m.cache_savings_usd; totIn += m.input_tokens; totCached += m.cached_input_tokens; });
  allRuns.forEach(r => { if ((r.model||'').startsWith('local/') || (r.model||'').startsWith('ollama/')) localRuns++; });
  const hitPct = totIn > 0 ? (100 * totCached / totIn).toFixed(1) : '0.0';

  document.getElementById('kpis').innerHTML = [
    ['Total Runs', allRuns.length, 'blue'],
    ['Local $0 Runs', localRuns, 'green'],
    ['Total Spend', '$' + totCost.toFixed(4), 'yellow'],
    ['Saved by Caching', '$' + totSaved.toFixed(4), 'green'],
    ['Overall Cache Hit', hitPct + '%', 'blue'],
  ].map(([l,v,c]) => '<div class="card"><div class="kpi-label">'+l+'</div><div class="kpi-val '+c+'">'+v+'</div></div>').join('');

  document.querySelector('#cost-table tbody').innerHTML = (cost||[]).map(m => {
    const h = m.input_tokens > 0 ? (100*m.cached_input_tokens/m.input_tokens).toFixed(1)+'%' : '0.0%';
    return '<tr><td class="mono">'+esc(m.model)+'</td><td>'+m.runs+'</td><td>'+fmtTok(m.input_tokens)+' / '+fmtTok(m.cached_input_tokens)+'</td><td class="blue">'+h+'</td><td class="yellow">$'+m.cost_usd.toFixed(4)+'</td><td class="green">$'+m.cache_savings_usd.toFixed(4)+'</td></tr>';
  }).join('') || '<tr><td colspan="6" style="color:var(--muted)">No usage recorded yet.</td></tr>';

  const maxGross = Math.max(0.0001, ...(cost||[]).map(m => m.cost_usd + m.cache_savings_usd));
  document.getElementById('savings-bars').innerHTML = (cost||[]).filter(m => m.cost_usd + m.cache_savings_usd > 0).map(m => {
    const sp = (100 * m.cost_usd / maxGross).toFixed(1);
    const sv = (100 * m.cache_savings_usd / maxGross).toFixed(1);
    return '<div class="bar-wrap"><span class="mono" style="width:140px;overflow:hidden;text-overflow:ellipsis;">'+esc(m.model)+'</span><div class="bar-track"><div class="bar-spend" style="width:'+sp+'%"></div><div class="bar-saved" style="width:'+sv+'%"></div></div><span style="color:var(--muted);width:120px;text-align:right;">$'+m.cost_usd.toFixed(3)+' / <span class="green">+$'+m.cache_savings_usd.toFixed(3)+'</span></span></div>';
  }).join('');

  document.querySelector('#runs-table tbody').innerHTML = allRuns.map(r => {
    const h = r.input_tokens > 0 ? (100*r.cached_input_tokens/r.input_tokens).toFixed(0)+'%' : '0%';
    const sel = r.run_id === activeRunId ? ' selected' : '';
    return '<tr class="clickable'+sel+'" onclick="loadTrace(\''+esc(r.run_id)+'\')"><td class="mono">'+esc(r.run_id)+'</td><td class="mono">'+esc(r.backend)+' / '+esc(r.model)+'</td><td><span class="pill '+esc(r.status)+'">'+esc(r.status)+'</span></td><td>'+h+'</td><td class="yellow">$'+r.cost_usd.toFixed(4)+'</td></tr>';
  }).join('');

  const selA = document.getElementById('diff-a'), selB = document.getElementById('diff-b');
  const prevA = selA.value, prevB = selB.value;
  const opts = allRuns.map(r => '<option value="'+esc(r.run_id)+'">'+esc(r.run_id)+' ('+esc(r.model||r.backend)+')</option>').join('');
  selA.innerHTML = opts; selB.innerHTML = opts;
  if (prevA) selA.value = prevA; else if (allRuns[0]) selA.value = allRuns[0].run_id;
  if (prevB) selB.value = prevB; else if (allRuns[1]) selB.value = allRuns[1].run_id;
  renderDiff();
  if (activeRunId) loadTrace(activeRunId);
}

function renderDiff() {
  const a = allRuns.find(r => r.run_id === document.getElementById('diff-a').value);
  const b = allRuns.find(r => r.run_id === document.getElementById('diff-b').value);
  if (!a || !b) return;
  document.getElementById('diff-ha').textContent = a.run_id;
  document.getElementById('diff-hb').textContent = b.run_id;
  const hit = r => r.input_tokens > 0 ? (100*r.cached_input_tokens/r.input_tokens).toFixed(1)+'%' : '0.0%';
  const rows = [
    ['Model', a.model || a.backend, b.model || b.backend],
    ['Status', a.status, b.status],
    ['Input / Cached', fmtTok(a.input_tokens)+' / '+fmtTok(a.cached_input_tokens), fmtTok(b.input_tokens)+' / '+fmtTok(b.cached_input_tokens)],
    ['Cache Hit', hit(a), hit(b)],
    ['Output Tokens', fmtTok(a.output_tokens), fmtTok(b.output_tokens)],
    ['Cost USD', '$'+a.cost_usd.toFixed(4), '$'+b.cost_usd.toFixed(4)],
    ['Cache Saved', '$'+a.cache_savings_usd.toFixed(4), '$'+b.cache_savings_usd.toFixed(4)],
  ];
  document.querySelector('#diff-table tbody').innerHTML = rows.map(([k,va,vb]) => '<tr><td style="color:var(--muted)">'+k+'</td><td class="mono">'+esc(va)+'</td><td class="mono">'+esc(vb)+'</td></tr>').join('');
}

async function loadTrace(runId) {
  activeRunId = runId;
  document.getElementById('trace-title').textContent = 'Event Timeline — ' + runId;
  const [evs, files] = await Promise.all([
    fetch('/api/runs/' + encodeURIComponent(runId) + '/events').then(r => r.json()),
    fetch('/api/runs/' + encodeURIComponent(runId) + '/files').then(r => r.json()),
  ]);
  activeEvents = evs || [];
  document.getElementById('trace-files').textContent = (files && files.length) ? ('Files touched: ' + files.join(', ')) : 'No files modified.';
  renderEvents();
}

function classifyEv(e) {
  const p = e.payload || {};
  if (e.kind === 'usage') return ['usage', 'usage', (p.model||'')+' in='+fmtTok(p.input_tokens)+' cached='+fmtTok(p.cached_input_tokens)+' out='+fmtTok(p.output_tokens)+' $'+(p.cost_usd||0).toFixed(4)];
  if (e.kind === 'tool.result' && p.files && p.files.length) return ['edit', 'edit', p.files.join(', ')];
  if (e.kind === 'tool.result' && p.status === 'failed') return ['err', 'fail', (p.name||'tool')+': '+(p.output||'failed')];
  if (e.kind === 'run.ended' && p.status !== 'completed') return ['err', p.status||'ended', p.error || ('cost=$'+(p.total_cost_usd||0).toFixed(4))];
  if (e.kind === 'tool.call') return ['tool', p.name||'tool', p.command || JSON.stringify(p.args||'')];
  if (e.kind === 'msg.final') return ['msg', 'agent', p.text || ''];
  return ['all', e.kind, JSON.stringify(p)];
}

function renderEvents() {
  const html = activeEvents.map(e => {
    const [cat, label, text] = classifyEv(e);
    if (activeFilter !== 'all' && cat !== activeFilter) return '';
    const short = text.length > 220 ? text.slice(0, 217) + '...' : text;
    return '<div class="ev"><span class="ev-badge '+cat+'">#'+e.seq+' '+esc(label)+'</span><span>'+esc(short)+'</span></div>';
  }).filter(Boolean).join('');
  document.getElementById('trace-body').innerHTML = html || '<div style="color:var(--muted);padding:8px;">No matching events.</div>';
}

load();
</script>
</body>
</html>
`
