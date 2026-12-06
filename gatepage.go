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
	"net/http"
	"net/url"
	"os"
)

// The gate pages: /gates lists every gate, and each job page shows its
// own. Answering is not done here. A page can only link to the helper
// app (cvgate://answer?…), which asks for Touch ID and signs the answer;
// POST /gates/{id}/answer accepts nothing but such a signature.

const maxGateAnswerBody = 8 << 10

// gateView is a gate as a page shows it.
type gateView struct {
	*GateRecord
	Anchor  string
	Proceed template.URL
	Stop    template.URL
}

func viewGate(g *GateRecord) gateView {
	q := "cvgate://answer?gate=" + url.QueryEscape(g.ID) + "&answer="
	return gateView{
		GateRecord: g,
		Anchor:     gateAnchor(g.Rule),
		Proceed:    template.URL(q + GateProceed),
		Stop:       template.URL(q + GateStop),
	}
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

// gateStatus is what the helper app reads before it asks for Touch ID:
// the prompt it shows, and the text it signs.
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

// gateAnswerRequest is the body of POST /gates/{id}/answer.
type gateAnswerRequest struct {
	Answer    string `json:"answer"`
	Signature string `json:"signature"`
}

func (p *jobPages) answerGate(w http.ResponseWriter, r *http.Request) {
	// JSON only: a form posted by some web page cannot reach this.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "the answer must be JSON", http.StatusUnsupportedMediaType)
		return
	}
	var req gateAnswerRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxGateAnswerBody)).Decode(&req); err != nil {
		http.Error(w, "bad answer: "+err.Error(), http.StatusBadRequest)
		return
	}
	err := AnswerGate(r.PathValue("id"), req.Answer, req.Signature)
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accepted":true}` + "\n"))
	case errors.Is(err, ErrNotOwner):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, ErrGateClosed):
		http.Error(w, err.Error(), http.StatusConflict)
	case os.IsNotExist(err):
		http.Error(w, "no such gate", http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	}
}

// gateCards renders a list of gates; shared by the job page and /gates.
const gateCards = `{{define "gatecards"}}{{range .}}<section class="gate {{.State}}" id="{{if .JobID}}{{.Anchor}}{{else}}gate-{{.ID}}{{end}}">
<div class="gtitle">{{if eq .State "open"}}Waiting for you{{else if eq .State "proceeded"}}Proceeded{{else if eq .State "stopped"}}Stopped{{else}}Abandoned{{end}} · <code>{{.Rule}}</code>{{with .JobID}} · <a href="/jobs/{{.}}">job {{.}}</a>{{end}}</div>
<p class="prompt">{{.Prompt}}</p>
{{if eq .State "open"}}<p><a class="btn go" href="{{.Proceed}}">Proceed</a> <a class="btn no" href="{{.Stop}}">Stop</a></p>
<p class="muted">Answering asks for your Touch ID. {{with .Until}}It also passes by itself once <code>{{.}}</code> succeeds. {{end}}It stops by itself at {{when .Deadline}}.</p>
{{else}}<p class="muted">Opened {{when .Opened}}{{with .Resolved}}, resolved {{when .}}{{end}}{{if eq .How "detected"}}: its check succeeded{{else if eq .How "owner"}}: answered by the owner (Touch ID){{else if eq .How "timeout"}}: nobody answered in time{{else if eq .State "abandoned"}}: the cv waiting at it has gone{{end}}.</p>{{end}}
</section>
{{end}}{{end}}`

const gateStyle = `<style>
.banner{display:block;background:var(--cur);color:#fff;padding:8px 12px;border-radius:6px;margin:0 0 16px;text-decoration:none;font-weight:600}
.gate{border:1px solid var(--line);border-left:4px solid var(--muted);border-radius:6px;padding:10px 14px;margin:0 0 12px}
.gate.open{border-left-color:var(--cur)}.gate.proceeded{border-left-color:var(--ok)}.gate.stopped{border-left-color:var(--bad)}
.gate:target{outline:3px solid var(--cur);outline-offset:2px;animation:flash 1.2s ease-out 2}
@keyframes flash{from{background:color-mix(in srgb,var(--cur) 25%,transparent)}to{background:transparent}}
.gtitle{font-weight:600}.prompt{font-size:17px;margin:6px 0}
.btn{display:inline-block;padding:6px 16px;border-radius:6px;text-decoration:none;font-weight:600;color:#fff;margin-right:8px}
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
