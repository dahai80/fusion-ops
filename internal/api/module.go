package api

import (
	"log/slog"
	"net/http"
)

// Module entry document (issue #39): the gateway shell proxy rewrites
// /shell/fusion-ops/ to the upstream root, so the upstream must serve a
// document at "/" — previously nothing was registered there and the proxy
// surfaced a 404 while the registry still reported online. This is a small
// self-contained HTML page (no external assets) listing the latest reports;
// bodies load client-side through the same gateway-fronted API path.
const moduleDocument = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Fusion Ops — Ops Reports</title>
<style>
:root { color-scheme: light dark; }
body { font-family: -apple-system, "Segoe UI", Roboto, sans-serif; margin: 0; background: #f4f4f5; color: #18181b; }
header { padding: 16px 24px; border-bottom: 1px solid #e4e4e7; background: #fff; }
h1 { font-size: 18px; margin: 0; }
.sub { font-size: 12px; color: #71717a; margin-top: 4px; }
main { max-width: 960px; margin: 24px auto; padding: 0 16px; }
.report { background: #fff; border: 1px solid #e4e4e7; border-radius: 12px; padding: 16px; margin-bottom: 12px; cursor: pointer; }
.report:hover { box-shadow: 0 1px 4px rgba(0,0,0,0.08); }
.kind { display: inline-block; font-size: 11px; padding: 2px 8px; border-radius: 999px; background: #eef2ff; color: #4f46e5; margin-right: 8px; }
.meta { font-size: 12px; color: #71717a; margin-top: 6px; }
#body { white-space: pre-wrap; font-size: 14px; line-height: 1.6; background: #fff; border: 1px solid #e4e4e7; border-radius: 12px; padding: 16px; display: none; }
#status { color: #71717a; font-size: 13px; }
a { color: #4f46e5; text-decoration: none; }
@media (prefers-color-scheme: dark) {
body { background: #09090b; color: #fafafa; }
header, .report, #body { background: #18181b; border-color: #27272a; }
.kind { background: #312e81; color: #c7d2fe; }
}
</style>
</head>
<body>
<header>
<h1>Fusion Ops</h1>
<div class="sub">Ops-data flywheel reports — served by fusion-ops upstream via fusion-gateway shell proxy</div>
</header>
<main>
<div id="status">Loading reports…</div>
<div id="list"></div>
<div id="body"></div>
</main>
<script>
const base = location.pathname.replace(/\/[^/]*$/, "/").replace(/\/$/, "");
const status = document.getElementById("status");
const list = document.getElementById("list");
const body = document.getElementById("body");
async function loadReports() {
	try {
		const resp = await fetch(base + "/api/reports?limit=20", {credentials: "same-origin"});
		if (!resp.ok) { status.textContent = "Reports API returned HTTP " + resp.status; return; }
		const data = await resp.json();
		if (!data.reports || data.reports.length === 0) { status.textContent = "No reports published yet."; return; }
		status.textContent = data.count + " report(s), newest first.";
		for (const r of data.reports) {
			const div = document.createElement("div");
			div.className = "report";
			const title = document.createElement("div");
			const kind = document.createElement("span");
			kind.className = "kind";
			kind.textContent = r.kind;
			title.appendChild(kind);
			title.appendChild(document.createTextNode(r.title || r.period));
			const meta = document.createElement("div");
			meta.className = "meta";
			meta.textContent = r.period + " · " + new Date(r.created_at).toLocaleString();
			div.appendChild(title);
			div.appendChild(meta);
			div.addEventListener("click", () => loadReport(r.id));
			list.appendChild(div);
		}
	} catch (err) {
		status.textContent = "Failed to load reports: " + err;
	}
}
async function loadReport(id) {
	try {
		const resp = await fetch(base + "/api/reports/" + id, {credentials: "same-origin"});
		if (!resp.ok) { status.textContent = "Report fetch returned HTTP " + resp.status; return; }
		const data = await resp.json();
		body.style.display = "block";
		body.textContent = data.body_md;
		body.scrollIntoView({behavior: "smooth"});
	} catch (err) {
		status.textContent = "Failed to load report: " + err;
	}
}
loadReports();
</script>
</body>
</html>
`

func (s *Server) handleModuleDocument(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write([]byte(moduleDocument)); err != nil {
		slog.Error("module document write failed", "error", err)
	}
}
