// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// The gate pages: /gates lists every gate, and each job page shows its
// own, with Proceed and Stop buttons for the user. POST /gates/{id}/answer
// takes the page's form and the notification helper's JSON. It refuses a
// request that a web page on another site made the browser send.

const maxGateAnswerBody = 8 << 10

// GateUserOnly is the rule printed beside every gate's buttons.
const GateUserOnly = "Only the user may answer this gate. Agents must not press it, call it, or write its answer."

// gateView is a gate as a page shows it.
type gateView struct {
	*GateRecord
	Anchor string
}

func viewGate(g *GateRecord) gateView {
	return gateView{GateRecord: g, Anchor: gateAnchor(g.Rule)}
}

// openGateCount is how many gates are waiting, for the banner.
func openGateCount() int {
	gates, _ := ListGates()
	n := 0
	for _, g := range gates {
		if g.State == gateOpen {
			n++
		}
	}
	return n
}

// jobGates returns the gates of job id, oldest first. A rule's gate opened
// again by a later attempt replaces the earlier one.
func jobGates(id string) []gateView {
	gates, _ := ListGates()
	var views []gateView
	index := map[string]int{}
	for _, g := range gates {
		if g.JobID != id {
			continue
		}
		if i, ok := index[g.Rule]; ok {
			views[i] = viewGate(g)
			continue
		}
		index[g.Rule] = len(views)
		views = append(views, viewGate(g))
	}
	return views
}

func (p *jobPages) gates(w http.ResponseWriter, r *http.Request) {
	gates, err := ListGates()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var open, closed []gateView
	for i := len(gates) - 1; i >= 0; i-- { // newest first
		if gates[i].State == gateOpen {
			open = append(open, viewGate(gates[i]))
		} else if len(closed) < jobPageListLimit {
			closed = append(closed, viewGate(gates[i]))
		}
	}
	var buf bytes.Buffer
	if err := gateListTemplate.Execute(&buf, map[string]any{"Open": open, "Closed": closed}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// gateStatus is what the helper app reads to post a gate's notification.
func (p *jobPages) gateStatus(w http.ResponseWriter, r *http.Request) {
	g, err := ReadGate(r.PathValue("id"))
	if err != nil {
		code := http.StatusInternalServerError
		if os.IsNotExist(err) {
			code = http.StatusNotFound
		}
		http.Error(w, "no such gate", code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(g)
}

// gateAnswerRequest is the JSON body of POST /gates/{id}/answer.
type gateAnswerRequest struct {
	Answer string `json:"answer"`
	Via    string `json:"via"`
}

// crossSite reports whether a browser sent r on behalf of a page on another
// site: its Origin is not this loopback server, or Sec-Fetch-Site says so.
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" {
		return true
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host != "localhost" && (ip == nil || !ip.IsLoopback())
}

func (p *jobPages) answerGate(w http.ResponseWriter, r *http.Request) {
	if crossSite(r) {
		http.Error(w, "a gate is answered from cv's own page", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	var req gateAnswerRequest
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	form := mt == "application/x-www-form-urlencoded"
	switch {
	case form:
		r.Body = http.MaxBytesReader(w, r.Body, maxGateAnswerBody)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad answer: "+err.Error(), http.StatusBadRequest)
			return
		}
		req = gateAnswerRequest{Answer: r.PostForm.Get("answer"), Via: GateViaPage}
	case mt == "application/json":
		if err := json.NewDecoder(io.LimitReader(r.Body, maxGateAnswerBody)).Decode(&req); err != nil {
			http.Error(w, "bad answer: "+err.Error(), http.StatusBadRequest)
			return
		}
	default:
		http.Error(w, "the answer must be a form or JSON", http.StatusUnsupportedMediaType)
		return
	}
	err := AnswerGate(id, req.Answer, req.Via)
	switch {
	case err == nil && form:
		// Back to where the user answered, which now shows the outcome.
		back := "/gates#gate-" + id
		if g, err := ReadGate(id); err == nil && g.JobID != "" {
			back = "/jobs/" + g.JobID + "#" + gateAnchor(g.Rule)
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}` + "\n"))
	case errors.Is(err, ErrBadAnswer):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrGateClosed):
		http.Error(w, err.Error(), http.StatusConflict)
	case os.IsNotExist(err) || strings.Contains(err.Error(), "invalid gate id"):
		http.Error(w, "no such gate", http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// gateCards renders a list of gates; shared by the job page and /gates.
const gateCards = `{{define "gatecards"}}{{range .}}<section class="gate {{.State}}" id="{{if .JobID}}{{.Anchor}}{{else}}gate-{{.ID}}{{end}}">
<div class="gtitle">{{if eq .State "open"}}Waiting for you{{else if eq .State "proceeded"}}Proceeded{{else if eq .State "stopped"}}Stopped{{else}}Abandoned{{end}} · <code>{{.Rule}}</code>{{with .JobID}} · <a href="/jobs/{{.}}">job {{.}}</a>{{end}}</div>
<p class="prompt">{{.Prompt}}</p>
{{if eq .State "open"}}<form method="post" action="/gates/{{.ID}}/answer"><button class="btn go" name="answer" value="proceed">Proceed</button> <button class="btn no" name="answer" value="stop">Stop</button></form>
<p class="rule">` + GateUserOnly + `</p>
<p class="muted">{{with .Until}}It also passes by itself once <code>{{.}}</code> succeeds. {{end}}It stops by itself at {{when .Deadline}}.</p>
{{else}}<p class="muted">Opened {{when .Opened}}{{with .Resolved}}, resolved {{when .}}{{end}}{{if eq .How "detected"}}: its check succeeded{{else if eq .How "answered"}}: the user answered from the {{.Via}}{{else if eq .How "timeout"}}: nobody answered in time{{else if eq .State "abandoned"}}: the cv waiting at it has gone{{end}}.</p>{{end}}
</section>
{{end}}{{end}}`

const gateStyle = `<style>
.banner{display:block;background:var(--cur);color:#fff;padding:8px 12px;border-radius:6px;margin:0 0 16px;text-decoration:none;font-weight:600}
.gate{border:1px solid var(--line);border-left:4px solid var(--muted);border-radius:6px;padding:10px 14px;margin:0 0 12px}
.gate.open{border-left-color:var(--cur)}.gate.proceeded{border-left-color:var(--ok)}.gate.stopped{border-left-color:var(--bad)}
.gate:target{outline:3px solid var(--cur);outline-offset:2px;animation:flash 1.2s ease-out 2}
@keyframes flash{from{background:color-mix(in srgb,var(--cur) 25%,transparent)}to{background:transparent}}
.gtitle{font-weight:600}.prompt{font-size:17px;margin:6px 0}
.btn{display:inline-block;padding:6px 16px;border:0;border-radius:6px;font:inherit;font-weight:600;color:#fff;margin-right:8px;cursor:pointer}
.rule{font-weight:600;margin:8px 0 4px}
.btn.go{background:var(--ok)}.btn.no{background:var(--bad)}
</style>`

var gateListTemplate = template.Must(template.Must(template.New("gatelist").Funcs(pageFuncs).Parse(gateCards)).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="icon" href="data:,">
<meta http-equiv="refresh" content="5">
<title>cv gates</title>
` + pageStyle + gateStyle + `</head><body><main>
<h1>cv gates</h1>
<h2>Waiting for you</h2>
{{if .Open}}{{template "gatecards" .Open}}{{else}}<p class="muted">No gate is waiting.</p>{{end}}
{{if .Closed}}<h2>Recent</h2>{{template "gatecards" .Closed}}{{end}}
<p class="muted"><a href="/jobs">All jobs</a></p>
</main></body></html>
`))
