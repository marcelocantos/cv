// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The job page shows a person what a detached job is doing and has done,
// in a browser, outside any agent app. It is served beside the MCP
// interface, on the same loopback address, and like it reads job
// directories and the ledger and changes neither.
//
// Steps come from the job's own output: a log line "::step <text>" starts
// a step and completes the one before it, and "::plan <text>" names a step
// still to come. They are read from the log at every render; nothing new
// is stored on disk. A log line carries no time: the first step starts with
// the job, and a later one at the moment this server first saw it, which is
// close while someone has the page open. A step already in the log when the
// server first looked at the job shows no time. Like the MCP interface, the page is built from an allowlist:
// a job's saved environment, tokens and notice target never reach it.

const (
	stepPrefix = "::step "
	planPrefix = "::plan "

	jobPageLogLines = 30
	// A page that refreshes while its job runs. Every two seconds keeps it
	// current without reading a busy log more often than that.
	jobPageRefreshSeconds = 2
	jobPageListLimit      = 50
	// The longest step text shown, so one runaway line cannot fill the page.
	maxStepText = 200
	// A log line longer than this is not a step line and is skipped.
	maxStepLineBytes = 4 << 10
)

// MCPAddrEnv names the address of cvd's loopback HTTP interface (the MCP
// endpoint and the job pages) for cv commands that link to it.
const MCPAddrEnv = "CV_MCP_ADDR"

// JobPageURL returns the address of job id's page on cvd's HTTP interface
// at addr (DefaultMCPAddr when empty).
func JobPageURL(addr, id string) string {
	if addr == "" {
		addr = DefaultMCPAddr
	}
	return "http://" + addr + "/jobs/" + id
}

// ProbeJobPage reports whether the server at addr serves job id's page. It
// asks for the page's JSON, which also records the job's first look.
func ProbeJobPage(addr, id string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(JobPageURL(addr, id) + "/status.json")
	if err != nil {
		return fmt.Errorf("cvd is not serving job pages: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if msg := strings.TrimSpace(string(body)); resp.StatusCode == http.StatusNotFound && strings.HasPrefix(msg, "no job ") {
		return fmt.Errorf("cvd has %s", msg)
	}
	if addr == "" {
		addr = DefaultMCPAddr
	}
	return fmt.Errorf("cvd at %s does not serve job pages (HTTP %d); a cvd older than the job page needs a restart", addr, resp.StatusCode)
}

// jobStep is one step of a job's checklist.
type jobStep struct {
	Text string `json:"text"`
	// done, current, failed or pending.
	State string `json:"state"`
	// Absent when unknown: see the top of this file.
	Started *time.Time `json:"started,omitempty"`
}

// jobPageData is everything a job page shows. Every field is allowlisted.
type jobPageData struct {
	Runner string     `json:"runner,omitempty"`
	Leg    *RunnerLeg `json:"leg,omitempty"`
	ID     string     `json:"id"`
	Label  string     `json:"label,omitempty"`
	About  string     `json:"about,omitempty"`
	Meta   []metaPair `json:"meta,omitempty"`
	// The cv job it was started from. The agent session that started it
	// is left to the MCP interface, with the rest of its notice target.
	ParentJob string     `json:"parent_job,omitempty"`
	State     string     `json:"state"`
	ExitCode  *int       `json:"exit_code,omitempty"`
	Command   []string   `json:"command"`
	Dir       string     `json:"dir"`
	Started   time.Time  `json:"started"`
	Finished  *time.Time `json:"finished,omitempty"`
	Attempts  int        `json:"attempts"`
	Steps     []jobStep  `json:"steps"`
	Log       []string   `json:"log"`
	// True while the job runs: the page reloads itself.
	Live bool `json:"live"`
	// The job's human gates, and how many gates wait on any job.
	Gates     []gateView `json:"gates,omitempty"`
	OpenGates int        `json:"open_gates"`
}

// metaPair is one -meta pair, in key order on the page.
type metaPair struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// parseSteps reads the step lines of a job's log. A resumed job runs its
// command again, so only lines after the last resume marker count.
func parseSteps(r io.Reader, jobID string) (started, planned []string, err error) {
	resumed := []byte("cv: job " + jobID + " resumed ")
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadSlice('\n')
		long := false
		for errors.Is(err, bufio.ErrBufferFull) {
			long = true
			_, err = br.ReadSlice('\n') // drop the rest of an overlong line
		}
		if !long && len(line) <= maxStepLineBytes {
			t := bytes.TrimRight(line, "\r\n")
			if bytes.HasPrefix(t, []byte("[")) {
				if _, content, found := bytes.Cut(t, []byte("] ")); found {
					t = content // cv prefixes output from each recipe with its rule name
				}
			}
			switch {
			case bytes.HasPrefix(t, resumed):
				started, planned = nil, nil
			case bytes.HasPrefix(t, []byte(stepPrefix)):
				if text := stepText(t[len(stepPrefix):]); text != "" {
					started = append(started, text)
				}
			case bytes.HasPrefix(t, []byte(planPrefix)):
				if text := stepText(t[len(planPrefix):]); text != "" {
					planned = append(planned, text)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return started, planned, nil
		}
		if err != nil {
			return started, planned, err
		}
	}
}

func stepText(b []byte) string {
	s := strings.TrimSpace(string(b))
	if r := []rune(s); len(r) > maxStepText {
		s = string(r[:maxStepText]) + "…"
	}
	return s
}

// checklist turns the step lines into the page's checklist. The last
// started step is current while the job runs, done when it succeeded and
// failed when it ended any other way. Planned steps not yet started follow
// as pending.
func checklist(started, planned []string, state JobState) []jobStep {
	steps := make([]jobStep, 0, len(started)+len(planned))
	for i, text := range started {
		s := jobStep{Text: text, State: "done"}
		if i == len(started)-1 {
			switch state {
			case JobRunning:
				s.State = "current"
			case JobDone:
				s.State = "done"
			default:
				s.State = "failed"
			}
		}
		steps = append(steps, s)
	}
	for _, text := range planned {
		if i := slices.Index(started, text); i >= 0 {
			started = slices.Delete(slices.Clone(started), i, i+1) // matched once
			continue
		}
		steps = append(steps, jobStep{Text: text, State: "pending"})
	}
	return steps
}

// stepTimes remembers when this server first saw each step of a job.
type stepTimes struct {
	mu   sync.Mutex
	jobs map[string]*seenSteps
}

type seenSteps struct {
	attempt int
	times   []time.Time
	// How many steps were already in the log on the first look; when
	// those began is unknown.
	firstLook int
}

// stamp sets the start times it knows: the first step's is the attempt's,
// and a later step's is when it was first seen, unless it was already
// there on the first look.
func (t *stepTimes) stamp(id string, attempt int, attemptStart time.Time, steps []jobStep, nStarted int) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := t.jobs[id]
	if seen == nil || seen.attempt != attempt {
		seen = &seenSteps{attempt: attempt, firstLook: nStarted}
		t.jobs[id] = seen
	}
	for len(seen.times) < nStarted {
		seen.times = append(seen.times, now)
	}
	for i := 0; i < nStarted; i++ {
		switch {
		case i == 0:
			at := attemptStart
			steps[i].Started = &at
		case i >= seen.firstLook:
			at := seen.times[i]
			steps[i].Started = &at
		}
	}
}

type jobPages struct {
	times *stepTimes
}

// NewJobPageHandler serves the job pages: GET /jobs, /jobs/{id} and
// /jobs/{id}/status.json. It answers loopback Host names only, so a page
// on another site cannot read job logs through DNS rebinding.
func NewJobPageHandler() http.Handler {
	p := &jobPages{times: &stepTimes{jobs: map[string]*seenSteps{}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jobs", p.list)
	mux.HandleFunc("GET /jobs/{id}", p.page)
	mux.HandleFunc("GET /jobs/{id}/status.json", p.status)
	mux.HandleFunc("GET /gates", p.gates)
	mux.HandleFunc("GET /gates/{id}/status.json", p.gateStatus)
	mux.HandleFunc("POST /gates/{id}/answer", p.answerGate)
	return loopbackHostOnly(mux)
}

func loopbackHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *jobPages) data(id string) (*jobPageData, int, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, http.StatusNotFound, err
	}
	st, err := jobStatusOf(id, false)
	if errors.Is(err, errJobNotClaimed) {
		return nil, http.StatusNotFound, fmt.Errorf("no job %s", id)
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	d := &jobPageData{
		Runner:   st.Runner,
		Leg:      st.Leg,
		ID:       st.ID,
		Label:    st.Label,
		About:    st.About,
		State:    string(st.State),
		Dir:      st.Dir,
		Started:  st.Created,
		Attempts: st.Attempts,
		Live:     st.State == JobRunning,
	}
	_, _, d.Command = describeArgs(st.Args)
	if st.Origin != nil {
		d.ParentJob = st.Origin.ParentJob
	}
	for k, v := range st.Meta {
		d.Meta = append(d.Meta, metaPair{Key: k, Value: v})
	}
	slices.SortFunc(d.Meta, func(a, b metaPair) int { return strings.Compare(a.Key, b.Key) })
	if st.State == JobDone || st.State == JobFailed {
		code := st.ExitCode
		d.ExitCode = &code
		if !st.Finished.IsZero() {
			finished := st.Finished
			d.Finished = &finished
		}
	}

	attemptStart := st.Created
	if ledger, err := OpenLedger(""); err == nil {
		launches, err := ledger.JobLaunches(st.ID)
		ledger.Close()
		if err == nil && len(launches) > 0 {
			if t, err := time.Parse(time.RFC3339Nano, launches[len(launches)-1].QueuedAt); err == nil {
				attemptStart = t
			}
		}
	}

	logPath := filepath.Join(dir, "log")
	var started, planned []string
	if st.Runner == "" {
		if f, err := os.Open(logPath); err == nil {
			started, planned, err = parseSteps(f, st.ID)
			f.Close()
			if err != nil {
				return nil, http.StatusInternalServerError, err
			}
		}
	}
	d.Steps = checklist(started, planned, st.State)
	p.times.stamp(st.ID, st.Attempts, attemptStart, d.Steps, len(started))

	tail, err := tailLog(logPath, jobPageLogLines)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	d.Log = tail.Lines
	d.Gates = jobGates(st.ID)
	d.OpenGates = openGateCount()
	return d, http.StatusOK, nil
}

func (p *jobPages) status(w http.ResponseWriter, r *http.Request) {
	d, code, err := p.data(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(d)
}

func (p *jobPages) page(w http.ResponseWriter, r *http.Request) {
	d, code, err := p.data(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	var buf bytes.Buffer
	if err := jobPageTemplate.Execute(&buf, d); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (p *jobPages) list(w http.ResponseWriter, r *http.Request) {
	all, err := listJobs(false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var rows []jobPageData
	for i := len(all) - 1; i >= 0 && len(rows) < jobPageListLimit; i-- { // newest first
		st := all[i]
		row := jobPageData{ID: st.ID, Label: st.Label, State: string(st.State), Started: st.Created}
		_, _, row.Command = describeArgs(st.Args)
		rows = append(rows, row)
	}
	var buf bytes.Buffer
	if err := jobListTemplate.Execute(&buf, map[string]any{"Rows": rows, "OpenGates": openGateCount()}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

var pageFuncs = template.FuncMap{
	"clock": func(t time.Time) string { return t.Local().Format("15:04:05") },
	"when":  func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
	"join":  func(s []string) string { return strings.Join(s, " ") },
	"mark": func(state string) string {
		switch state {
		case "done":
			return "✓"
		case "current":
			return "▸"
		case "failed":
			return "✗"
		}
		return "○"
	},
}

const pageStyle = `<style>
:root{--bg:#fff;--fg:#1d1d1f;--muted:#6e6e73;--line:#e5e5ea;--ok:#1a7f37;--bad:#cf222e;--cur:#0969da;--code:#f6f8fa}
@media (prefers-color-scheme:dark){:root{--bg:#161618;--fg:#f2f2f7;--muted:#98989d;--line:#2c2c2e;--ok:#3fb950;--bad:#f85149;--cur:#58a6ff;--code:#1f1f22}}
body{background:var(--bg);color:var(--fg);font:15px/1.45 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;margin:0;padding:24px 16px}
main{max-width:860px;margin:0 auto}
h1{font-size:22px;margin:0 0 4px}
.state{font-weight:600}.running{color:var(--cur)}.done{color:var(--ok)}.failed,.cancelled,.interrupted{color:var(--bad)}
dl{display:grid;grid-template-columns:max-content minmax(0,1fr);gap:2px 16px;margin:12px 0 20px;color:var(--muted)}
dd{margin:0;color:var(--fg);overflow-wrap:anywhere}
code,pre{font:13px/1.4 ui-monospace,SFMono-Regular,Menlo,monospace}
ol{list-style:none;padding:0;margin:0 0 24px}
li{display:grid;grid-template-columns:1.6em minmax(0,1fr) auto;gap:8px;padding:6px 0;border-bottom:1px solid var(--line)}
li .m{text-align:center;font-weight:700}
li.done .m{color:var(--ok)}li.failed .m{color:var(--bad)}li.current .m{color:var(--cur)}li.current{font-weight:600}
li.pending{color:var(--muted)}
li time{color:var(--muted);font-variant-numeric:tabular-nums}
h2{font-size:15px;margin:0 0 8px;color:var(--muted);font-weight:600}
pre{background:var(--code);padding:12px;border-radius:6px;overflow-x:auto;white-space:pre-wrap;overflow-wrap:anywhere;margin:0}
table{border-collapse:collapse;width:100%}td code{overflow-wrap:anywhere}td,th{text-align:left;padding:6px 8px;border-bottom:1px solid var(--line)}
a{color:var(--cur)}
.muted{color:var(--muted)}
.about{white-space:pre-wrap;overflow-wrap:anywhere;margin:0 0 16px}
</style>`

var jobPageTemplate = template.Must(template.Must(template.New("job").Funcs(pageFuncs).Parse(gateCards)).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="icon" href="data:,">
{{if .Live}}<meta http-equiv="refresh" content="` + fmt.Sprint(jobPageRefreshSeconds) + `">{{end}}
<title>cv job {{.ID}}{{with .Label}}: {{.}}{{end}} ({{.State}})</title>
` + pageStyle + gateStyle + `</head><body><main>
{{if .OpenGates}}<a class="banner" href="/gates">{{.OpenGates}} gate{{if gt .OpenGates 1}}s{{end}} waiting for you</a>{{end}}
<h1>Job {{.ID}}{{with .Label}}: {{.}}{{end}}</h1>
<div class="state {{.State}}">{{.State}}{{with .ExitCode}}, exit status {{.}}{{end}}{{if .Live}} <span class="muted">· updates every ` + fmt.Sprint(jobPageRefreshSeconds) + ` s</span>{{end}}</div>
{{with .About}}<p class="about">{{.}}</p>{{end}}
<dl>
<dt>Command</dt><dd><code>{{join .Command}}</code></dd>
<dt>Directory</dt><dd><code>{{.Dir}}</code></dd>
{{with .Runner}}<dt>Runner</dt><dd>{{.}}</dd>{{end}}
{{with .Leg}}<dt>Remote job</dt><dd>{{.State}}{{if .Snapshot}} · {{.SyncBytes}} bytes synced{{end}}</dd>{{end}}
<dt>Started</dt><dd>{{when .Started}}</dd>
{{with .Finished}}<dt>Ended</dt><dd>{{when .}}</dd>{{end}}
{{if gt .Attempts 1}}<dt>Attempts</dt><dd>{{.Attempts}}</dd>{{end}}
{{with .ParentJob}}<dt>Started from</dt><dd><a href="/jobs/{{.}}">job {{.}}</a></dd>{{end}}
{{range .Meta}}<dt>{{.Key}}</dt><dd>{{.Value}}</dd>{{end}}
</dl>
{{if .Gates}}<h2>Gates</h2>
{{template "gatecards" .Gates}}{{end}}
<h2>Steps</h2>
{{if .Steps}}<ol>{{range .Steps}}<li class="{{.State}}"><span class="m">{{mark .State}}</span><span>{{.Text}}</span><time>{{with .Started}}{{clock .}}{{end}}</time></li>{{end}}</ol>
{{else if .Runner}}<p class="muted">No steps: a runner job's log is the runner's word, so it marks none here.</p>
{{else}}<p class="muted">No steps reported. A line <code>::step &lt;text&gt;</code> in the job's output starts one.</p>{{end}}
<h2>Log (last {{len .Log}} lines)</h2>
<pre>{{range .Log}}{{.}}
{{end}}</pre>
<p class="muted"><a href="/jobs">All jobs</a></p>
</main></body></html>
`))

var jobListTemplate = template.Must(template.New("jobs").Funcs(pageFuncs).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="icon" href="data:,">
<title>cv jobs</title>
` + pageStyle + gateStyle + `</head><body><main>
{{if .OpenGates}}<a class="banner" href="/gates">{{.OpenGates}} gate{{if gt .OpenGates 1}}s{{end}} waiting for you</a>{{end}}
<h1>cv jobs</h1>
<table><tr><th>Job</th><th>Label</th><th>State</th><th>Started</th><th>Command</th></tr>
{{range .Rows}}<tr><td><a href="/jobs/{{.ID}}">{{.ID}}</a></td><td>{{.Label}}</td><td class="state {{.State}}">{{.State}}</td><td>{{when .Started}}</td><td><code>{{join .Command}}</code></td></tr>
{{end}}</table>
</main></body></html>
`))
