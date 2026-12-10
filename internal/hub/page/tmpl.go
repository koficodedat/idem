package page

import "html/template"

// The templates are html/template: every value is escaped for the place it lands in. The only text that is not escaped is
// the template's own. There is no script, no form and no address that leaves the page.

const layout = `{{define "head"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
{{if .Refresh}}<meta http-equiv="refresh" content="{{.Refresh}}">{{end}}
<title>{{.Title}}</title>
<style>
body{font:14px/1.5 system-ui,sans-serif;margin:1.5rem auto;max-width:72rem;padding:0 1rem;color:#1b1f23;background:#fff}
h1{font-size:1.3rem;margin:0 0 .25rem}h2{font-size:1.05rem;margin:1.5rem 0 .4rem}
table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.25rem .6rem .25rem 0;vertical-align:top}
th{font-weight:600;border-bottom:1px solid #d0d7de}
pre{background:#f6f8fa;border:1px solid #d0d7de;padding:.6rem;overflow:auto;max-height:32rem;white-space:pre-wrap;word-break:break-word}
.muted{color:#656d76}.failure,.error,.not-tested{color:#cf222e}.pass{color:#1a7f37}
a{color:#0969da}code{font-family:ui-monospace,monospace}
@media (prefers-color-scheme:dark){body{background:#0d1117;color:#e6edf3}th{border-color:#30363d}
pre{background:#161b22;border-color:#30363d}.muted{color:#8b949e}a{color:#58a6ff}}
</style></head><body>
<p class="muted"><a href="/">idem hub</a> &middot; read-only, this machine only</p>
{{end}}
{{define "foot"}}</body></html>
{{end}}`

const indexText = `{{template "head" .}}
<h1>Queue</h1>
{{if .Paused}}<p class="error">{{.Paused}}</p>{{end}}
{{if .Empty}}<p>nothing is running or waiting</p>{{end}}
{{if .Running}}<h2>Running</h2>
<table><tr><th>Repo</th><th>Commit</th><th>Branch</th><th>State</th><th>Class</th><th>For</th></tr>
{{range .Running}}<tr><td>{{.Repo}}</td><td><a href="/r/{{.ID}}"><code>{{.Short}}</code></a></td><td>{{.Branch}}</td><td>{{.State}}</td><td>{{.Class}}</td><td>{{.For}}</td></tr>
{{end}}</table>{{end}}
{{if .Queued}}<h2>Waiting</h2>
<table><tr><th>Place</th><th>Repo</th><th>Commit</th><th>Branch</th><th>Class</th><th>Waiting</th><th>Expected</th></tr>
{{range .Queued}}<tr><td>{{.Place}}</td><td>{{.Repo}}</td><td><a href="/r/{{.ID}}"><code>{{.Short}}</code></a></td><td>{{.Branch}}</td><td>{{.Class}}</td><td>{{.For}}</td><td>{{.Expected}}</td></tr>
{{end}}</table>{{end}}
{{if .Outbox}}<p>{{.Outbox}} status post(s) waiting to reach GitHub</p>{{end}}
{{if .Recent}}<h2>Recently finished</h2>
<table><tr><th>Repo</th><th>Commit</th><th>Branch</th><th>Outcome</th><th>At</th></tr>
{{range .Recent}}<tr><td>{{.Repo}}</td><td><a href="/r/{{.ID}}"><code>{{.Short}}</code></a></td><td>{{.Branch}}</td><td class="{{.Outcome}}">{{.Outcome}}</td><td>{{.Ended}}</td></tr>
{{end}}</table>{{end}}
{{template "foot"}}`

const runText = `{{template "head" .}}
<h1>{{.Repo}} <code>{{.Short}}</code> {{.Branch}}</h1>
<p class="muted">run <code>{{.ID}}</code> &middot; commit <code>{{.Commit}}</code></p>
<table>
<tr><th>State</th><td>{{.State}}</td></tr>
{{if .Waits}}<tr><th>Waiting</th><td>{{.Waits}}</td></tr>{{end}}
<tr><th>Outcome</th><td class="{{.Outcome}}">{{if .Outcome}}{{.Outcome}}{{else}}not decided yet{{end}}</td></tr>
{{if .Detail}}<tr><th>Detail</th><td>{{.Detail}}</td></tr>{{end}}
{{if .Reason}}<tr><th>Reason</th><td>{{.Reason}}</td></tr>{{end}}
<tr><th>Class</th><td>{{.Class}}</td></tr>
<tr><th>Submitted</th><td>{{.Submitted}}</td></tr>
<tr><th>Started</th><td>{{.Started}}{{if .Waited}} <span class="muted">(after {{.Waited}} in the queue)</span>{{end}}</td></tr>
<tr><th>Ended</th><td>{{.Ended}}{{if .Ran}} <span class="muted">(ran {{.Ran}})</span>{{end}}</td></tr>
</table>
<h2>Jobs</h2>
{{if .Jobs}}<table><tr><th>Job</th><th>State</th><th>Started</th><th>Took</th><th></th></tr>
{{range .Jobs}}<tr><td><code>{{.Name}}</code></td><td>{{.State}}</td><td>{{.Started}}</td><td>{{.Took}}</td><td class="muted">{{.Why}}</td></tr>
{{end}}</table>{{else}}<p class="muted">no job has started</p>{{end}}
{{range .Tails}}<h2>Log of <code>{{.Job}}</code> <span class="muted">(the last {{$.LogKiB}} KiB)</span></h2>
<pre>{{.Text}}</pre>
{{end}}
{{if .NoLog}}<p class="muted">the log of a job could not be read: it is not on disk yet, or it was cleaned up</p>{{end}}
<h2>Progress</h2>
{{if .Events}}<table>
{{range .Events}}<tr><td class="muted">{{.At}}</td><td>{{.Text}}</td></tr>
{{end}}</table>{{else}}<p class="muted">nothing yet</p>{{end}}
{{template "foot"}}`

func parse(name, body string) *template.Template {
	return template.Must(template.Must(template.New(name).Parse(layout)).Parse(body))
}

var (
	indexTmpl = parse("index", indexText)
	runTmpl   = parse("run", runText)
)
