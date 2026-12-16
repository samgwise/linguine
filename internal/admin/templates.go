package admin

import (
	"html/template"
	"strings"
	"time"

	"github.com/samgw/linguine/internal/alias"
	"github.com/samgw/linguine/internal/audit"
	"github.com/samgw/linguine/internal/auth"
)

// All dynamic dashboard pages render through html/template with structured
// data so the templating engine applies context-aware auto-escaping. The
// earlier design built page bodies with fmt.Sprintf and injected them via
// template.HTML, which disabled escaping and let attacker-controlled fields
// (a client's requested model on the audit page; a worker's active model or
// catalog on the node pages) execute script in the admin's session. This
// file is the fix for that stored-XSS vector.
//
// Templates use the stdlib html/template rather than templ so the build stays
// pure-Go with no external code generator required.

// Catalog and resource model cells render from resolved label slices
// (labels.go) so each entry can carry its own alias chip and tooltip.
var funcMap = template.FuncMap{
	"fmtTime": func(t time.Time) string { return t.Format(time.RFC3339) },
	"lower":   strings.ToLower,
	"orDash":  orDash,
	// truncate shortens long error messages for table cells; the full text
	// rides the title attribute.
	"truncate": truncate,
	// never reports whether a token's expiry is so far in the future that it
	// is effectively non-expiring (EnrollmentRepo stores 100 years out for
	// ttl == 0 rather than a NULL expiry).
	"never":   func(t time.Time) bool { return t.After(time.Now().AddDate(50, 0, 0)) },
	"shortID": shortID,
	// statusLabel appends a claim's rejection reason to the status badge
	// text (e.g. "connecting (auth_failed)").
	"statusLabel": statusLabel,
}

// baseSource is the shared page chrome. Each page defines a "content" block
// that the chrome renders via {{template "content" .}}. htmx is vendored and
// served locally (see static.go) so the page never loads third-party script.
const baseSource = `{{define "base"}}<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8"/>
<meta name="viewport" content="width=device-width, initial-scale=1"/>
<title>{{.Title}} — linguine admin</title>
<script src="/admin/static/htmx.min.js"></script>
<script src="/admin/static/copy.js" defer></script>
<style>
body { font: 14px/1.5 -apple-system, "Segoe UI", Roboto, sans-serif; margin: 0; color: #1f2328; background: #f6f8fa; }
header { background: #24292f; color: #fff; padding: 12px 24px; display: flex; gap: 20px; align-items: center; }
header a { color: #8b949e; text-decoration: none; }
header a:hover { color: #fff; }
header .brand { font-weight: 600; margin-right: auto; }
main { max-width: 1100px; margin: 0 auto; padding: 24px; }
h1 { margin: 0 0 16px; font-size: 22px; }
h2 { margin: 0 0 12px; font-size: 18px; }
table { border-collapse: collapse; width: 100%; background: #fff; box-shadow: 0 1px 3px rgba(0,0,0,.08); border-radius: 8px; overflow: hidden; }
th, td { padding: 10px 14px; text-align: left; border-bottom: 1px solid #d0d7de; }
th { background: #f6f8fa; font-size: 12px; text-transform: uppercase; letter-spacing: .04em; color: #57606a; }
td { font-variant-numeric: tabular-nums; }
.status { padding: 2px 8px; border-radius: 999px; font-size: 12px; font-weight: 600; }
.status.online { background: #dafbe1; color: #1a7f37; }
.status.stale { background: #fff8c5; color: #9a6700; }
.status.degraded { background: #fff8c5; color: #9a6700; }
.status.connecting { background: #ddf4ff; color: #0969da; }
.status.offline { background: #ffebe9; color: #cf222e; }
.status.active { background: #dafbe1; color: #1a7f37; }
.status.revoked { background: #ffebe9; color: #cf222e; }
.status.expired { background: #eff1f3; color: #57606a; }
/* Managed resource lifecycle states. */
.status.ready { background: #dafbe1; color: #1a7f37; }
.status.cold { background: #eff1f3; color: #57606a; }
.status.starting, .status.draining, .status.blocked { background: #fff8c5; color: #9a6700; }
.status.stopping, .status.failed { background: #ffebe9; color: #cf222e; }
.error { background: #ffebe9; border: 1px solid #ff818266; color: #cf222e; border-radius: 8px; padding: 10px 14px; margin-bottom: 16px; }
.key-reveal { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; background: #fff; border: 1px solid #d0d7de; border-radius: 8px; padding: 14px 16px; word-break: break-all; user-select: all; }
.card { background: #fff; border: 1px solid #d0d7de; border-radius: 8px; padding: 20px; margin-bottom: 20px; }
.metrics { display: flex; gap: 20px; }
.metric { background: #fff; border: 1px solid #d0d7de; border-radius: 8px; padding: 16px 20px; flex: 1; }
.metric .v { font-size: 28px; font-weight: 700; }
.metric .l { color: #57606a; font-size: 12px; text-transform: uppercase; letter-spacing: .04em; }
form { display: flex; flex-direction: column; gap: 12px; max-width: 320px; }
input, select { padding: 8px 10px; border: 1px solid #d0d7de; border-radius: 6px; font: inherit; background: #fff; }
.snippet { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; background: #fff; border: 1px solid #d0d7de; border-radius: 8px; padding: 14px 16px; overflow-x: auto; font-size: 13px; }
button { padding: 8px 16px; border: 0; border-radius: 6px; background: #1f6feb; color: #fff; font: inherit; font-weight: 600; cursor: pointer; }
.muted { color: #57606a; }
/* The alias chip marks a model shown under its public (alias) name; the
   title attribute carries the raw advertised name behind it. */
.alias-chip { background: #ddf4ff; color: #0969da; border-radius: 999px; padding: 1px 6px; font-size: 11px; font-weight: 600; }
a { color: #0969da; }
</style>
</head>
<body hx-boost="true">
<header>
<span class="brand">linguine</span>
<a href="/admin">Dashboard</a>
<a href="/admin/nodes">Nodes</a>
<a href="/admin/metrics">Metrics</a>
<a href="/admin/audit">Audit log</a>
<a href="/admin/keys">API keys</a>
<a href="/admin/users">Admin users</a>
<a href="/admin/aliases">Aliases</a>
<a href="/admin/worker-keys">Worker keys</a>
<form method="post" action="/admin/logout" style="display:inline"><button type="submit" style="background:#636c76">Sign out</button></form>
</header>
<main>
{{template "content" .}}
</main>
</body>
</html>{{end}}`

// base is the parsed chrome. Pages clone it and add their own "content" block.
var base = template.Must(template.New("base").Funcs(funcMap).Parse(baseSource))

// mustPage clones the chrome and parses a page's content block, panicking on a
// parse error (page sources are compile-time constants).
func mustPage(contentSrc string) *template.Template {
	return template.Must(template.Must(base.Clone()).Parse(contentSrc))
}

var (
	homeTmpl             = mustPage(homeSource)
	nodesTmpl            = mustPage(nodesSource)
	nodeDetailTmpl       = mustPage(nodeDetailSource)
	metricsTmpl          = mustPage(metricsSource)
	auditTmpl            = mustPage(auditSource)
	loginTmpl            = mustPage(loginSource)
	keysTmpl             = mustPage(keysSource)
	keyCreatedTmpl       = mustPage(keyCreatedSource)
	workerKeysTmpl       = mustPage(workerKeysSource)
	workerKeyCreatedTmpl = mustPage(workerKeyCreatedSource)
	usersTmpl            = mustPage(usersSource)
	usersCreatedTmpl     = mustPage(usersCreatedSource)
	aliasesTmpl          = mustPage(aliasesSource)
)

func renderPage(tmpl *template.Template, data any) string {
	var b strings.Builder
	if err := tmpl.ExecuteTemplate(&b, "base", data); err != nil {
		return "admin: render error: " + err.Error()
	}
	return b.String()
}

// pageData carries the title shared by every page's chrome.
type pageData struct {
	Title string
}

func loginPage() string {
	return renderPage(loginTmpl, pageData{Title: "Sign in"})
}

// homeData is the structured payload for the dashboard home page.
type homeData struct {
	pageData
	Nodes   []displayNode
	Online  int
	Total   int
	Offline int
}

func homePage(nodes []displayNode, online int) string {
	return renderPage(homeTmpl, homeData{
		pageData: pageData{Title: "Dashboard"},
		Nodes:    nodes,
		Online:   online,
		Total:    len(nodes),
		Offline:  len(nodes) - online,
	})
}

// nodesData is the structured payload for the node inventory page.
type nodesData struct {
	pageData
	Nodes []displayNode
}

func nodesPage(nodes []displayNode) string {
	return renderPage(nodesTmpl, nodesData{pageData: pageData{Title: "Nodes"}, Nodes: nodes})
}

// nodesFragment renders only the polling table, for the htmx every-5s
// self-poll (hx-swap="outerHTML"). Full pages stay reserved for navigation;
// a fragment response must not carry the page chrome or each poll would
// nest another header into the table.
func nodesFragment(nodes []displayNode) string {
	var b strings.Builder
	if err := nodesTmpl.ExecuteTemplate(&b, "nodes_table", nodesData{Nodes: nodes}); err != nil {
		return "admin: render error: " + err.Error()
	}
	return b.String()
}

// nodeDetailData is the structured payload for a single node's detail page.
type nodeDetailData struct {
	pageData
	N displayNode
}

func nodeDetailPage(n displayNode) string {
	return renderPage(nodeDetailTmpl, nodeDetailData{pageData: pageData{Title: n.ID}, N: n})
}

// statusLabel renders a displayNode's status, appending the rejection
// reason for connection claims (e.g. "connecting (auth_failed)").
func statusLabel(n displayNode) string {
	if n.ClaimReason == "" {
		return n.Status
	}
	return n.Status + " (" + n.ClaimReason + ")"
}

// keysData carries the key list plus an optional error flash (e.g. a
// rejected revoke or missing name) shown at the top of the page.
type keysData struct {
	pageData
	Keys  []auth.APIKey
	Error string
}

func keysPage(keys []auth.APIKey, errFlash string) string {
	return renderPage(keysTmpl, keysData{
		pageData: pageData{Title: "API keys"},
		Keys:     keys,
		Error:    errFlash,
	})
}

func keyCreatedPage(raw string) string {
	return renderPage(keyCreatedTmpl, struct {
		pageData
		RawKey string
	}{pageData: pageData{Title: "Key created"}, RawKey: raw})
}

// workerKeysData carries the enrolment token list plus an optional error
// flash (e.g. a missing node name) shown at the top of the page.
type workerKeysData struct {
	pageData
	Tokens []auth.EnrollmentToken
	TTLs   []workerKeyTTLChoice
	Error  string
}

func workerKeysPage(toks []auth.EnrollmentToken, errFlash string) string {
	return renderPage(workerKeysTmpl, workerKeysData{
		pageData: pageData{Title: "Worker keys"},
		Tokens:   toks,
		TTLs:     workerKeyTTLs,
		Error:    errFlash,
	})
}

// workerKeyCreatedData carries the single-use reveal: the raw PASETO, the
// node name it was minted for (echoed back through the redirect so the
// config snippet can prefill node_id), and the matching TOML snippet.
type workerKeyCreatedData struct {
	pageData
	NodeName string
	RawToken string
}

func workerKeyCreatedPage(nodeName, raw string) string {
	return renderPage(workerKeyCreatedTmpl, workerKeyCreatedData{
		pageData: pageData{Title: "Worker key created"},
		NodeName: nodeName,
		RawToken: raw,
	})
}

// usersData is the structured payload for the admin users page: the
// admin-role keys only, plus an optional error flash (a refused self-revoke
// or an unknown id) shown at the top of the page.
type usersData struct {
	pageData
	Users []auth.APIKey
	Error string
}

func adminUsersPage(users []auth.APIKey, errFlash string) string {
	return renderPage(usersTmpl, usersData{
		pageData: pageData{Title: "Admin users"},
		Users:    users,
		Error:    errFlash,
	})
}

// userCreatedData carries the single-use reveal: the raw key for the named
// operator, shown once and never retrievable again.
type userCreatedData struct {
	pageData
	Name   string
	RawKey string
}

func adminUserCreatedPage(name, raw string) string {
	return renderPage(usersCreatedTmpl, userCreatedData{
		pageData: pageData{Title: "Admin user created"},
		Name:     name,
		RawKey:   raw,
	})
}

// aliasesData is the structured payload for the model aliases page: the
// alias → model mappings in creation order, plus an optional error flash
// (charset rejection, duplicate alias) shown at the top of the page.
type aliasesData struct {
	pageData
	Entries []alias.Entry
	Error   string
}

func modelAliasesPage(entries []alias.Entry, errFlash string) string {
	return renderPage(aliasesTmpl, aliasesData{
		pageData: pageData{Title: "Model aliases"},
		Entries:  entries,
		Error:    errFlash,
	})
}

// metricsData is the structured payload for the metrics page: windowed
// totals with the error rate precomputed, plus the per-model, per-node,
// per-error and daily aggregates. ByModel rows carry their models resolved
// to public (alias) labels.
type metricsData struct {
	pageData
	Summary   audit.Summary
	ErrorPct  float64
	ByModel   []modelRowDisplay
	ByNode    []audit.NodeRow
	TopErrors []audit.ErrorRow
	Daily     []audit.DailyRow
}

func metricsPage(summary audit.Summary, byModel []modelRowDisplay, byNode []audit.NodeRow, topErrors []audit.ErrorRow, daily []audit.DailyRow) string {
	var errPct float64
	if summary.Requests > 0 {
		errPct = float64(summary.Errors) / float64(summary.Requests) * 100
	}
	return renderPage(metricsTmpl, metricsData{
		pageData:  pageData{Title: "Metrics"},
		Summary:   summary,
		ErrorPct:  errPct,
		ByModel:   byModel,
		ByNode:    byNode,
		TopErrors: topErrors,
		Daily:     daily,
	})
}

// metricsPanels renders the metrics cards and tables without page chrome —
// the fragment the 30s htmx self-poll swaps in. Defined as a separate
// template embedded in the full page so poll and page stay in sync.
func metricsPanels(summary audit.Summary, byModel []modelRowDisplay, byNode []audit.NodeRow, topErrors []audit.ErrorRow, daily []audit.DailyRow) string {
	var b strings.Builder
	tmpl := template.Must(template.Must(base.Clone()).Parse(metricsPanelsSource))
	var errPct float64
	if summary.Requests > 0 {
		errPct = float64(summary.Errors) / float64(summary.Requests) * 100
	}
	if err := tmpl.ExecuteTemplate(&b, "metrics_panels", metricsData{
		pageData:  pageData{Title: "Metrics"},
		Summary:   summary,
		ErrorPct:  errPct,
		ByModel:   byModel,
		ByNode:    byNode,
		TopErrors: topErrors,
		Daily:     daily,
	}); err != nil {
		return "admin: render error: " + err.Error()
	}
	return b.String()
}

// metricsPanelsSource is the live region: cards plus the three aggregate
// tables. The wrapping div carries the 30s poll trigger; outerHTML swap
// replaces the whole region each tick.
const metricsPanelsSource = `{{define "metrics_panels"}}
<div id="metrics-panels" hx-trigger="every 30s" hx-get="/admin/metrics" hx-target="this" hx-swap="outerHTML">
<div class="metrics">
<div class="metric"><div class="v">{{.Summary.Requests}}</div><div class="l">Requests (24h)</div></div>
<div class="metric"><div class="v">{{.Summary.PromptTokens}}</div><div class="l">Prompt tokens (24h)</div></div>
<div class="metric"><div class="v">{{.Summary.CompletionTokens}}</div><div class="l">Completion tokens (24h)</div></div>
<div class="metric"><div class="v">{{printf "%.1f%%" .ErrorPct}}</div><div class="l">Error rate (24h)</div></div>
</div>
<h2>By model (24h)</h2>
<table><thead><tr><th>Model</th><th>Requests</th><th>Errors</th><th>Prompt tok</th><th>Completion tok</th><th>Avg TTFT (ms)</th><th>Avg (ms)</th><th>Max (ms)</th><th>Tokens/s</th></tr></thead><tbody>
{{- if not .ByModel}}
<tr><td colspan="9" class="muted">No requests recorded in this window.</td></tr>
{{- end}}
{{range .ByModel}}
<tr><td>{{.Label.Name}}{{if .Label.Raw}} <span class="alias-chip" title="alias for {{.Label.Raw}}">alias</span>{{end}}</td><td>{{.Requests}}</td><td>{{.Errors}}</td><td>{{.PromptTokens}}</td><td>{{.CompletionTokens}}</td><td>{{printf "%.0f" .AvgTTFTMs}}</td><td>{{printf "%.0f" .AvgDurationMs}}</td><td>{{.MaxDurationMs}}</td><td>{{printf "%.1f" .RealizedTPS}}</td></tr>
{{- end}}
</tbody></table>
<h2>By node (24h)</h2>
<table><thead><tr><th>Node</th><th>Requests</th><th>Errors</th><th>Prompt tok</th><th>Completion tok</th><th>Avg TTFT (ms)</th><th>Avg (ms)</th><th>Max (ms)</th><th>Tokens/s</th></tr></thead><tbody>
{{- if not .ByNode}}
<tr><td colspan="9" class="muted">No requests recorded in this window.</td></tr>
{{- end}}
{{range .ByNode}}
<tr><td>{{.Node | orDash}}</td><td>{{.Requests}}</td><td>{{.Errors}}</td><td>{{.PromptTokens}}</td><td>{{.CompletionTokens}}</td><td>{{printf "%.0f" .AvgTTFTMs}}</td><td>{{printf "%.0f" .AvgDurationMs}}</td><td>{{.MaxDurationMs}}</td><td>{{printf "%.1f" .RealizedTPS}}</td></tr>
{{- end}}
</tbody></table>
<h2>Top errors (24h)</h2>
<table><thead><tr><th>Error</th><th>Requests</th><th>Last seen</th></tr></thead><tbody>
{{- if not .TopErrors}}
<tr><td colspan="3" class="muted">No errors recorded in this window.</td></tr>
{{- end}}
{{range .TopErrors}}
<tr><td class="muted" title="{{.Message}}">{{.Message | truncate}}</td><td>{{.Requests}}</td><td>{{.LastSeen}}</td></tr>
{{- end}}
</tbody></table>
<h2>Daily volume (14 days)</h2>
<table><thead><tr><th>Day (UTC)</th><th>Requests</th><th>Errors</th><th>Prompt tok</th><th>Completion tok</th></tr></thead><tbody>
{{- if not .Daily}}
<tr><td colspan="5" class="muted">No requests recorded yet.</td></tr>
{{- end}}
{{range .Daily}}
<tr><td>{{.Day}}</td><td>{{.Requests}}</td><td>{{.Errors}}</td><td>{{.PromptTokens}}</td><td>{{.CompletionTokens}}</td></tr>
{{- end}}
</tbody></table>
</div>
{{end}}`

const metricsSource = `{{define "content"}}
<h1>Usage metrics</h1>
{{template "metrics_panels" .}}
{{end}}` + metricsPanelsSource

// auditData is the structured payload for the audit page: recent request
// audit log entries (served models resolved to public labels) plus recent
// admin auth events.
type auditData struct {
	pageData
	Entries     []auditEntryDisplay
	AdminEvents []audit.AdminEvent
}

func auditPage(entries []auditEntryDisplay, adminEvents []audit.AdminEvent) string {
	return renderPage(auditTmpl, auditData{
		pageData:    pageData{Title: "Audit log"},
		Entries:     entries,
		AdminEvents: adminEvents,
	})
}

// truncate shortens s to 100 runes for a table cell, appending an ellipsis
// when cut. Rune-safe: engine error bodies may carry any bytes.
func truncate(s string) string {
	runes := []rune(s)
	if len(runes) > 100 {
		return string(runes[:100]) + "…"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8] + "…"
	}
	return s
}

const loginSource = `{{define "content"}}
<h1>Sign in</h1>
<form method="post" action="/admin/login">
<label>Admin API key <input type="password" name="password" placeholder="sk-mesh-…" autofocus/></label>
<button type="submit">Sign in</button>
</form>
<p class="muted">Use <code>linguine admin create-key --name &lt;label&gt; --role admin</code> to create an admin key.</p>
{{end}}`

const homeSource = `{{define "content"}}
<div class="metrics">
<div class="metric"><div class="v">{{.Total}}</div><div class="l">Nodes total</div></div>
<div class="metric"><div class="v">{{.Online}}</div><div class="l">Online</div></div>
<div class="metric"><div class="v">{{.Offline}}</div><div class="l">Offline / stale</div></div>
</div>
<h2>Fleet</h2>
<table><thead><tr><th>Node</th><th>Status</th><th>Active model</th><th>Active requests</th><th>Last heartbeat</th></tr></thead><tbody>
{{- if not .Nodes}}
<tr><td colspan="5" class="muted">No workers enrolled.</td></tr>
{{- end}}
{{range .Nodes}}
<tr><td><a href="/admin/nodes/{{.ID}}">{{.ID}}</a></td><td><span class="status {{.Status | lower}}">{{statusLabel .}}</span></td><td>{{.Active.Name | orDash}}{{if .Active.Raw}} <span class="alias-chip" title="alias for {{.Active.Raw}}">alias</span>{{end}}</td><td>{{.ActiveRequests}}</td><td>{{.LastHeartbeat | fmtTime}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

// nodesTableSource is the fragment polled by htmx; it is also embedded in the
// full nodes page via the "content" block below, so the two always stay in sync.
const nodesTableSource = `{{define "nodes_table"}}
<table hx-trigger="every 5s" hx-get="/admin/nodes" hx-target="this" hx-swap="outerHTML"><thead><tr><th>Node</th><th>Status</th><th>Active model</th><th>VRAM free / total (MB)</th><th>Active reqs</th><th>Queued tok</th><th>Measured TPS</th><th>Catalog</th><th>Last heartbeat</th></tr></thead><tbody>
{{- if not .Nodes}}
<tr><td colspan="9" class="muted">No workers enrolled.</td></tr>
{{- end}}
{{range .Nodes}}
<tr><td><a href="/admin/nodes/{{.ID}}">{{.ID}}</a></td><td><span class="status {{.Status | lower}}">{{statusLabel .}}</span></td><td>{{.Active.Name | orDash}}{{if .Active.Raw}} <span class="alias-chip" title="alias for {{.Active.Raw}}">alias</span>{{end}}</td><td>{{.VRAMFreeMB}} / {{.VRAMTotalMB}}</td><td>{{.ActiveRequests}}</td><td>{{.QueuedTokens}}</td><td>{{if .MeasuredTPS}}{{printf "%.1f" .MeasuredTPS}}{{else}}—{{end}}</td><td>{{range $i, $e := .Catalog}}{{if $i}}, {{end}}{{$e.Name}}{{if $e.Provider}} ({{$e.Provider}}){{end}}{{if $e.Raw}} <span class="alias-chip" title="alias for {{$e.Raw}}">alias</span>{{end}}{{end}}</td><td>{{.LastHeartbeat | fmtTime}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

const nodesSource = `{{define "content"}}
<h1>Node inventory</h1>
{{template "nodes_table" .}}
{{end}}` + nodesTableSource

const nodeDetailSource = `{{define "content"}}
<h1>{{.N.ID}}</h1>
<div class="card"><h2>State</h2>
<table><tbody>
<tr><th>Status</th><td><span class="status {{.N.Status | lower}}">{{.N.Status}}</span></td></tr>
<tr><th>Active model</th><td>{{.N.Active.Name | orDash}}{{if .N.Active.Raw}} <span class="alias-chip" title="alias for {{.N.Active.Raw}}">alias</span> <span class="muted">{{.N.Active.Raw}}</span>{{end}}</td></tr>
<tr><th>VRAM free / total (MB)</th><td>{{.N.VRAMFreeMB}} / {{.N.VRAMTotalMB}}</td></tr>
<tr><th>Active requests</th><td>{{.N.ActiveRequests}}</td></tr>
<tr><th>Queued tokens</th><td>{{.N.QueuedTokens}}</td></tr>
<tr><th>Measured TPS</th><td>{{if .N.MeasuredTPS}}{{printf "%.1f" .N.MeasuredTPS}}{{else}}—{{end}}</td></tr>
<tr><th>Last heartbeat</th><td>{{.N.LastHeartbeat | fmtTime}}</td></tr>
</tbody></table></div>
<div class="card"><h2>Catalog</h2><p>{{range $i, $e := .N.Catalog}}{{if $i}}, {{end}}{{$e.Name}}{{if $e.Provider}} ({{$e.Provider}}){{end}}{{if $e.Raw}} <span class="alias-chip" title="alias for {{$e.Raw}}">alias</span> <span class="muted">{{$e.Raw}}</span>{{end}}{{end}}</p></div>
<div class="card"><h2>Managed resources</h2>
{{- if not .N.Resources}}
<p class="muted">No managed resources advertised.</p>
{{- end}}
{{- if .N.Resources}}
<table><thead><tr><th>Resource</th><th>State</th><th>Provider</th><th>Models</th><th>Activations</th><th>Evictions</th><th>Preemptions</th><th>Failures</th><th>Activation last / avg</th><th>Detail</th></tr></thead><tbody>
{{range .N.Resources}}
<tr><td>{{.Name}}</td><td><span class="status {{.State}}">{{.State}}{{if .Warm}} · warm{{end}}</span></td><td>{{.Provider | orDash}}</td><td>{{range $j, $m := .Models}}{{if $j}}, {{end}}{{$m.Name}}{{if $m.Raw}} <span class="alias-chip" title="alias for {{$m.Raw}}">alias</span>{{end}}{{end}}</td><td>{{.Activations}}</td><td>{{.Evictions}}</td><td>{{.Preemptions}}</td><td>{{.Failures}}</td><td>{{if .LastActivationMs}}{{.LastActivationMs}} ms{{else}}—{{end}}{{if .AvgActivationMs}} <span class="muted">avg {{.AvgActivationMs}} ms</span>{{end}}</td><td>{{.Detail | orDash}}</td></tr>
{{- end}}
</tbody></table>
{{- end}}</div>
{{end}}`

const auditSource = `{{define "content"}}
<h1>Request audit log</h1>
<table><thead><tr><th>Time</th><th>API key</th><th>Node</th><th>Model req / served</th><th>Streamed</th><th>Status</th><th>Error</th><th>Duration (ms)</th></tr></thead><tbody>
{{- if not .Entries}}
<tr><td colspan="8" class="muted">No requests recorded yet.</td></tr>
{{- end}}
{{range .Entries}}
<tr><td>{{.CreatedAt | fmtTime}}</td><td class="muted" title="{{.APIKeyID}}">{{if .KeyName}}{{.KeyName}}{{else}}{{.APIKeyID | shortID}}{{end}}</td><td>{{.NodeID | orDash}}</td><td>{{.ModelRequested | orDash}} / {{if .Served.Raw}}{{.Served.Name}} <span class="alias-chip" title="alias for {{.Served.Raw}}">alias</span>{{else}}{{.Served.Name | orDash}}{{end}}</td><td>{{.WasStreamed}}</td><td>{{.StatusCode}}</td><td class="muted" title="{{.ErrorMessage}}">{{.ErrorMessage | truncate | orDash}}</td><td>{{.TotalDurationMs}}</td></tr>
{{- end}}
</tbody></table>
<h2>Admin auth events</h2>
<table><thead><tr><th>Time</th><th>Event</th><th>API key</th><th>Detail</th><th>Remote IP</th><th>Status</th></tr></thead><tbody>
{{- if not .AdminEvents}}
<tr><td colspan="6" class="muted">No admin events recorded yet.</td></tr>
{{- end}}
{{range .AdminEvents}}
<tr><td>{{.CreatedAt | fmtTime}}</td><td>{{.Event}}</td><td class="muted">{{.APIKeyID | shortID}}</td><td>{{.Detail | orDash}}</td><td>{{.RemoteIP | orDash}}</td><td>{{.StatusCode}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

const keysSource = `{{define "content"}}
{{- if .Error}}
<div class="error">{{.Error}}</div>
{{- end}}
<h1>API keys</h1>
<div class="card">
<h2>Create a client key</h2>
<form method="post" action="/admin/keys">
<label>Name <input type="text" name="name" placeholder="e.g. prod-app" required/></label>
<button type="submit">Create key</button>
</form>
<p class="muted">The raw key is shown once, immediately after creation. Client keys only — create admin keys with the CLI.</p>
</div>
<table><thead><tr><th>Name</th><th>Prefix</th><th>Role</th><th>Status</th><th>Created</th><th>Expires</th><th></th></tr></thead><tbody>
{{- if not .Keys}}
<tr><td colspan="7" class="muted">No API keys yet.</td></tr>
{{- end}}
{{range .Keys}}
<tr><td>{{.Name}}</td><td class="muted">{{.Prefix}}…</td><td>{{.Role}}</td><td><span class="status {{.Status | lower}}">{{.Status}}</span></td><td>{{.CreatedAt | fmtTime}}</td><td>{{if .ExpiresAt.Valid}}{{.ExpiresAt.Time | fmtTime}}{{else}}—{{end}}</td><td>{{if eq .Status "active"}}<form method="post" action="/admin/keys/{{.ID}}/revoke" style="display:inline;max-width:none"><button type="submit" style="background:#cf222e;padding:4px 10px;font-size:12px">Revoke</button></form>{{end}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

const keyCreatedSource = `{{define "content"}}
<h1>Key created</h1>
<p>Store this key securely now — it is shown <strong>only this once</strong> and cannot be retrieved again.</p>
<div class="key-reveal" id="key-reveal">{{.RawKey}}</div>
<button type="button" data-copy="#key-reveal">Copy key to clipboard</button>
<p><a href="/admin/keys">Back to API keys</a></p>
{{end}}`

const workerKeysSource = `{{define "content"}}
{{- if .Error}}
<div class="error">{{.Error}}</div>
{{- end}}
<h1>Worker keys</h1>
<div class="card">
<h2>Create a worker enrolment token</h2>
<form method="post" action="/admin/worker-keys">
<label>Node name <input type="text" name="node" placeholder="e.g. gpu-melbourne-01" required/></label>
<label>Expires in <select name="ttl">
{{range .TTLs}}<option value="{{.Value}}"{{if eq .Value "none"}} selected{{end}}>{{.Label}}</option>
{{end}}</select></label>
<button type="submit">Create token</button>
</form>
<p class="muted">The raw token is shown once, immediately after creation, with a ready-to-paste worker config. Worker keys enrol machines on the mesh — client keys for <code>/v1</code> requests live on the API keys page.</p>
</div>
<table><thead><tr><th>Node</th><th>Status</th><th>Created</th><th>Expires</th><th></th></tr></thead><tbody>
{{- if not .Tokens}}
<tr><td colspan="5" class="muted">No worker keys yet.</td></tr>
{{- end}}
{{range .Tokens}}
<tr><td>{{.NodeName}}</td><td><span class="status {{.Status | lower}}">{{.Status}}</span></td><td>{{.CreatedAt | fmtTime}}</td><td>{{if .ExpiresAt.Valid}}{{if never .ExpiresAt.Time}}never{{else}}{{.ExpiresAt.Time | fmtTime}}{{end}}{{else}}—{{end}}</td><td>{{if eq .Status "active"}}<form method="post" action="/admin/worker-keys/{{.ID}}/revoke" style="display:inline;max-width:none"><button type="submit" style="background:#cf222e;padding:4px 10px;font-size:12px">Revoke</button></form>{{end}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

// aliasesSource is the model aliases page: a create form above the
// alias → model table. No secret is ever shown (neither side is a
// credential), so there is no reveal page.
const aliasesSource = `{{define "content"}}
{{- if .Error}}
<div class="error">{{.Error}}</div>
{{- end}}
<h1>Model aliases</h1>
<div class="card">
<h2>Create an alias</h2>
<form method="post" action="/admin/aliases">
<label>Alias <input type="text" name="alias" placeholder="e.g. qwen-flash" required/></label>
<label>Model <input type="text" name="model" placeholder="e.g. /Users/mluser/models/Qwen3.8-Flash-Next-4bit" required/></label>
<button type="submit">Create alias</button>
</form>
<p class="muted">The alias is the public name clients call (shown on <code>/v1/models</code>); the model is the advertised name behind it — a worker's filesystem path, for example. Alias names are reserved: workers cannot claim them publicly, and requests for an alias only ever route to nodes serving the model behind it.</p>
</div>
<table><thead><tr><th>Alias</th><th>Model</th><th>Created</th><th></th></tr></thead><tbody>
{{- if not .Entries}}
<tr><td colspan="4" class="muted">No model aliases defined.</td></tr>
{{- end}}
{{range .Entries}}
<tr><td>{{.Alias}}</td><td>{{.Model}}</td><td>{{.CreatedAt | fmtTime}}</td><td><form method="post" action="/admin/aliases/{{.Alias}}/remove" style="display:inline;max-width:none"><button type="submit" style="background:#cf222e;padding:4px 10px;font-size:12px">Remove</button></form></td></tr>
{{- end}}
</tbody></table>
{{end}}`

// usersSource is the admin users page: a mint form above the admin-key
// table. No expiry column — admin keys match the CLI's semantics (no TTL).
const usersSource = `{{define "content"}}
{{- if .Error}}
<div class="error">{{.Error}}</div>
{{- end}}
<h1>Admin users</h1>
<div class="card">
<h2>Create an admin user</h2>
<form method="post" action="/admin/users">
<label>Name <input type="text" name="name" placeholder="e.g. sam" required/></label>
<button type="submit">Create admin user</button>
</form>
<p class="muted">The raw key is shown once, immediately after creation. An admin user signs in to this dashboard with their key; revoking it kills their session on the next request. Client keys for <code>/v1</code> requests live on the API keys page.</p>
</div>
<table><thead><tr><th>Name</th><th>Prefix</th><th>Status</th><th>Created</th><th></th></tr></thead><tbody>
{{- if not .Users}}
<tr><td colspan="5" class="muted">No admin users yet.</td></tr>
{{- end}}
{{range .Users}}
<tr><td>{{.Name}}</td><td class="muted">{{.Prefix}}…</td><td><span class="status {{.Status | lower}}">{{.Status}}</span></td><td>{{.CreatedAt | fmtTime}}</td><td>{{if eq .Status "active"}}<form method="post" action="/admin/users/{{.ID}}/revoke" style="display:inline;max-width:none"><button type="submit" style="background:#cf222e;padding:4px 10px;font-size:12px">Revoke</button></form>{{end}}</td></tr>
{{- end}}
</tbody></table>
{{end}}`

// usersCreatedSource is the single-use reveal for a freshly minted admin
// user's key — the only time the raw credential is ever shown.
const usersCreatedSource = `{{define "content"}}
<h1>Admin user created</h1>
<p>Key for <strong>{{.Name}}</strong>. Store it securely now — it is shown <strong>only this once</strong> and cannot be retrieved again.</p>
<div class="key-reveal" id="key-reveal">{{.RawKey}}</div>
<button type="button" data-copy="#key-reveal">Copy key to clipboard</button>
<p><a href="/admin/users">Back to admin users</a></p>
{{end}}`

const workerKeyCreatedSource = `{{define "content"}}
<h1>Worker key created</h1>
<p>Enrolment token for <strong>{{.NodeName}}</strong>. Store it securely now — it is shown <strong>only this once</strong> and cannot be retrieved again.</p>
<div class="key-reveal" id="key-reveal">{{.RawToken}}</div>
<button type="button" data-copy="#key-reveal">Copy token to clipboard</button>
<h2>Worker config</h2>
<p class="muted">Paste into the worker's TOML, set <code>router.nng_addr</code> to this router's mesh address, then start the worker:</p>
<pre class="snippet">node_id = "{{.NodeName}}"
enrollment_token = "{{.RawToken}}"

[router]
nng_addr = "wss://&lt;router-host&gt;:9000/mesh"

[engine]
url = "http://127.0.0.1:8080/v1/chat/completions"</pre>
<p><a href="/admin/worker-keys">Back to worker keys</a></p>
{{end}}`
