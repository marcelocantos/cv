// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGateAnnotationsParse(t *testing.T) {
	f, err := Parse(strings.NewReader(`
!deploy [gate: "Ship build 1.4 to the store?"]: build
    echo deploy
!disk [gate: 'Grant [Full] Disk Access: then come back'] [until: [ -r "$$HOME/x" ]] [gate-timeout: 2h] [once]:
build:
    touch build
`))
	if err != nil {
		t.Fatal(err)
	}
	rules := map[string]Rule{}
	for _, n := range f.Stmts {
		if r, ok := n.(Rule); ok {
			rules[r.Targets[0]] = r
		}
	}
	d := rules["deploy"]
	if d.Gate != "Ship build 1.4 to the store?" || d.Until != "" || len(d.Targets) != 1 || len(d.Prereqs) != 1 || d.Prereqs[0] != "build" {
		t.Fatalf("deploy = %+v", d)
	}
	k := rules["disk"]
	if k.Gate != "Grant [Full] Disk Access: then come back" || k.Until != `[ -r "$$HOME/x" ]` || k.GateTimeout != "2h" || !k.Once || len(k.Targets) != 1 || len(k.Prereqs) != 0 {
		t.Fatalf("disk = %+v", k)
	}

	for _, bad := range []string{
		"!a [until: true]:\n",
		"!a [gate: \"\"]:\n",
		"!a [gate: \"x\"] [gate: \"y\"]:\n",
		"!a [gate: \"unclosed:\n",
	} {
		if _, err := Parse(strings.NewReader(bad)); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
	f, err = Parse(strings.NewReader("!a [gate: \"x\"] [gate-timeout: soon]:\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildGraph(f, NewVars(), &BuildState{Targets: map[string]*TargetState{}}, nil); err == nil || !strings.Contains(err.Error(), "gate-timeout") {
		t.Fatalf("a bad [gate-timeout:] gave %v", err)
	}
}

// gateHarness runs builds with a gate directory of its own and an owner
// key only the test holds.
type gateHarness struct {
	*onceHarness
	owner *ecdsa.PrivateKey
	srv   *httptest.Server
}

func newGateHarness(t *testing.T, cvfile string) *gateHarness {
	t.Helper()
	t.Setenv("CV_STATE_HOME", t.TempDir())
	owner, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := loadGateOwnerKey
	loadGateOwnerKey = func() (*ecdsa.PublicKey, error) { return &owner.PublicKey, nil }
	oldNotice := postGateNotice
	postGateNotice = func(*GateRecord) error { return nil }
	t.Cleanup(func() { loadGateOwnerKey, postGateNotice = old, oldNotice })
	srv := httptest.NewServer(NewJobPageHandler())
	t.Cleanup(srv.Close)
	return &gateHarness{onceHarness: newOnceHarness(t, cvfile), owner: owner, srv: srv}
}

// buildAsync starts a build and returns its result channel.
func (h *gateHarness) buildAsync(target string) chan error {
	done := make(chan error, 1)
	go func() { done <- h.build(target) }()
	return done
}

// openGate waits for the one open gate.
func (h *gateHarness) openGate() *GateRecord {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gates, _ := ListGates()
		for _, g := range gates {
			if g.State == gateOpen {
				return g
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("no gate opened")
	return nil
}

func sign(t *testing.T, key *ecdsa.PrivateKey, id, answer, prompt string) string {
	t.Helper()
	digest := sha256.Sum256(GateMessage(id, answer, prompt))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// post sends an answer to cvd's endpoint and returns the status.
func (h *gateHarness) post(id, contentType, body string) int {
	h.t.Helper()
	resp, err := http.Post(h.srv.URL+"/gates/"+id+"/answer", contentType, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func answerJSON(answer, sig string) string {
	b, _ := json.Marshal(gateAnswerRequest{Answer: answer, Signature: sig})
	return string(b)
}

func waitResult(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the build did not finish")
		return nil
	}
}

// Only a signature by the owner's key moves a gate. A scripted POST to the
// loopback endpoint, with or without whatever the page carries, is refused,
// and so is an answer written straight into the gate directory.
func TestGateWaitsForTheOwnersSignedAnswer(t *testing.T) {
	h := newGateHarness(t, `
version = 1.4
!deploy [gate: "Ship build $version?"]:
    echo deploy >> log.txt
`)
	done := h.buildAsync("deploy")
	g := h.openGate()
	if g.Prompt != "Ship build 1.4?" || g.Rule != "deploy" || g.PID != os.Getpid() {
		t.Fatalf("gate = %+v", g)
	}

	stranger, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	for _, c := range []struct {
		name, contentType, body string
		want                    int
	}{
		{"no signature", "application/json", answerJSON(GateProceed, ""), http.StatusForbidden},
		{"the page's own link as a signature", "application/json", answerJSON(GateProceed, base64.StdEncoding.EncodeToString([]byte("cvgate://answer?gate="+g.ID+"&answer=proceed"))), http.StatusForbidden},
		{"another key", "application/json", answerJSON(GateProceed, sign(t, stranger, g.ID, GateProceed, g.Prompt)), http.StatusForbidden},
		{"the owner's stop, sent as proceed", "application/json", answerJSON(GateProceed, sign(t, h.owner, g.ID, GateStop, g.Prompt)), http.StatusForbidden},
		{"the owner's signature over another prompt", "application/json", answerJSON(GateProceed, sign(t, h.owner, g.ID, GateProceed, "Something harmless?")), http.StatusForbidden},
		{"a form post", "application/x-www-form-urlencoded", "answer=proceed", http.StatusUnsupportedMediaType},
	} {
		if got := h.post(g.ID, c.contentType, c.body); got != c.want {
			t.Errorf("%s: HTTP %d, want %d", c.name, got, c.want)
		}
	}

	// Straight into the directory, past cvd: the waiting cv checks too.
	path, _ := gatePath(g.ID)
	forged, _ := json.Marshal(gateAnswer{Answer: GateProceed, Signature: sign(t, stranger, g.ID, GateProceed, g.Prompt), At: time.Now()})
	if err := os.WriteFile(strings.TrimSuffix(path, ".json")+gateAnswerSuffix, forged, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("the build ended on a forged answer: %v", err)
	case <-time.After(3 * gatePollInterval):
	}
	if h.runs("deploy") != 0 {
		t.Fatal("deploy ran without the owner")
	}
	os.Remove(strings.TrimSuffix(path, ".json") + gateAnswerSuffix)

	if got := h.post(g.ID, "application/json", answerJSON(GateProceed, sign(t, h.owner, g.ID, GateProceed, g.Prompt))); got != http.StatusOK {
		t.Fatalf("the owner's answer: HTTP %d", got)
	}
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	if h.runs("deploy") != 1 {
		t.Fatal("deploy did not run after proceed")
	}
	g, err := ReadGate(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if g.State != gateProceeded || g.How != "owner" || g.Resolved == nil {
		t.Fatalf("resolved gate = %+v", g)
	}
	if got := h.post(g.ID, "application/json", answerJSON(GateStop, sign(t, h.owner, g.ID, GateStop, g.Prompt))); got != http.StatusConflict {
		t.Fatalf("a second answer: HTTP %d, want 409", got)
	}
}

func TestGateStopFailsTheRuleAndItsDependents(t *testing.T) {
	h := newGateHarness(t, `
!all: deploy
    echo all >> log.txt
!deploy [gate: "Ship?"]:
    echo deploy >> log.txt
`)
	done := h.buildAsync("all")
	g := h.openGate()
	if got := h.post(g.ID, "application/json", answerJSON(GateStop, sign(t, h.owner, g.ID, GateStop, g.Prompt))); got != http.StatusOK {
		t.Fatalf("HTTP %d", got)
	}
	err := waitResult(t, done)
	if err == nil || !strings.Contains(err.Error(), "the owner stopped") {
		t.Fatalf("build = %v, want the owner's stop", err)
	}
	if h.runs("deploy")+h.runs("all") != 0 {
		t.Fatal("a stopped gate's rule or its dependent ran")
	}
	if g, _ := ReadGate(g.ID); g.State != gateStopped || g.How != "owner" {
		t.Fatalf("gate = %+v", g)
	}
}

// Detected completion needs no answer: the gate passes when its check does,
// and does not open at all when the work is already done.
func TestGatePassesWhenItsCheckDetectsTheWork(t *testing.T) {
	h := newGateHarness(t, `
!use-mail [gate: "Grant cv Full Disk Access"] [until: test -f granted]:
    echo used >> log.txt
`)
	done := h.buildAsync("use-mail")
	g := h.openGate()
	if g.Until != "test -f granted" {
		t.Fatalf("until = %q", g.Until)
	}
	os.WriteFile("granted", nil, 0o644)
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	if g, _ := ReadGate(g.ID); g.State != gateProceeded || g.How != "detected" {
		t.Fatalf("gate = %+v", g)
	}

	h.mustBuild("use-mail") // already granted: no gate opens
	if gates, _ := ListGates(); len(gates) != 1 {
		t.Fatalf("%d gates, want only the first", len(gates))
	}
	if h.runs("used") != 2 {
		t.Fatalf("the recipe ran %d times, want 2", h.runs("used"))
	}
}

func TestGateTimesOutAsStop(t *testing.T) {
	h := newGateHarness(t, `
!deploy [gate: "Ship?"] [gate-timeout: 1s]:
    echo deploy >> log.txt
`)
	err := h.build("deploy")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("build = %v, want a timeout", err)
	}
	gates, _ := ListGates()
	if len(gates) != 1 || gates[0].State != gateStopped || gates[0].How != "timeout" {
		t.Fatalf("gates = %+v", gates)
	}
	if h.runs("deploy") != 0 {
		t.Fatal("deploy ran after a timeout")
	}
}

// A [once] checkpoint the owner passed is not asked again for the same
// inputs; a dry run shows the gate and opens nothing.
func TestGateResumeAndDryRun(t *testing.T) {
	h := newGateHarness(t, `
!ship: approve
    echo ship >> log.txt
!approve [once] [gate: "Approve the release notes?"]:
`)
	f, _ := Parse(strings.NewReader(h.cvfile))
	vars := NewVars()
	graph, err := BuildGraph(f, vars, h.state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewExecutor(graph, h.state, vars, &ExecutorArgs{Jobs: 1, DryRun: true}).Build("ship"); err != nil {
		t.Fatal(err)
	}
	if gates, _ := ListGates(); len(gates) != 0 || h.runs("ship") != 0 {
		t.Fatalf("a dry run opened %d gates and ran ship %d times", len(gates), h.runs("ship"))
	}

	done := h.buildAsync("ship")
	g := h.openGate()
	h.post(g.ID, "application/json", answerJSON(GateProceed, sign(t, h.owner, g.ID, GateProceed, g.Prompt)))
	if err := waitResult(t, done); err != nil {
		t.Fatal(err)
	}
	h.mustBuild("ship")
	if gates, _ := ListGates(); len(gates) != 1 {
		t.Fatalf("the passed checkpoint was asked again: %d gates", len(gates))
	}
	if h.runs("ship") != 2 {
		t.Fatalf("ship ran %d times, want 2", h.runs("ship"))
	}
}

// The pages: /gates lists gates with links to the helper app, a job page
// shows its own under an anchor the notification opens, and a gate whose
// cv has gone is abandoned rather than waiting.
func TestGatePages(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	now := time.Now()
	open := &GateRecord{ID: newToken(), JobID: "7", Rule: "deploy", Prompt: "Ship <b>1.4</b>?", Opened: now, Deadline: now.Add(time.Hour), State: gateOpen}
	gone := &GateRecord{ID: newToken(), JobID: "8", Rule: "x", Prompt: "Old?", Opened: now.Add(-time.Hour), Deadline: now.Add(time.Hour), State: gateOpen}
	for _, g := range []*GateRecord{open, gone} {
		if err := writeGate(g); err != nil {
			t.Fatal(err)
		}
	}
	path, _ := gatePath(gone.ID)
	old := now.Add(-2 * gateStaleAfter)
	os.Chtimes(path, old, old)

	srv := httptest.NewServer(NewJobPageHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/gates")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(body)
	for _, want := range []string{
		"Ship &lt;b&gt;1.4&lt;/b&gt;?",
		`href="cvgate://answer?gate=` + open.ID + `&amp;answer=proceed"`,
		`id="gate-deploy"`,
		"Abandoned",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/gates lacks %q", want)
		}
	}
	if n := openGateCount(); n != 1 {
		t.Fatalf("open gates = %d, want 1 (the other is abandoned)", n)
	}
	if views := jobGates("7"); len(views) != 1 || views[0].Anchor != "gate-deploy" {
		t.Fatalf("job 7's gates = %+v", views)
	}

	resp, err = http.Get(srv.URL + "/gates/" + open.ID + "/status.json")
	if err != nil {
		t.Fatal(err)
	}
	var got GateRecord
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got.Prompt != open.Prompt || got.State != gateOpen {
		t.Fatalf("status.json = %+v", got)
	}
	if _, err := gatePath("../../etc/passwd"); err == nil {
		t.Fatal("a gate id may name a path")
	}
	if !strings.HasPrefix(filepath.Base(path), gone.ID) {
		t.Fatal(path)
	}
}

// The pinned key must be root's: a key file this user could write is no pin.
func TestGateOwnerKeyMustBeRootOwned(t *testing.T) {
	f := filepath.Join(t.TempDir(), "k.pem")
	os.WriteFile(f, nil, 0o644)
	if os.Getuid() != 0 {
		if err := checkRootOwned(f); err == nil {
			t.Fatal("a file this user owns passed as root-owned")
		}
	}
	if err := checkRootOwned("/"); err != nil {
		t.Fatalf("/: %v", err)
	}
}

// cvd serves the gate pages and the answer endpoint where it serves the
// job pages: the helper app and the notification reach them there.
func TestCvdServesGates(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	ln, err := ListenMCP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeMCP(ctx, ln, &MCPArgs{}) }()
	defer func() { cancel(); <-done }()
	base := "http://" + ln.Addr().String()
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/gates", http.StatusOK},
		{"GET", "/gates/" + newToken() + "/status.json", http.StatusNotFound},
		{"POST", "/gates/" + newToken() + "/answer", http.StatusUnsupportedMediaType},
	} {
		req, _ := http.NewRequest(c.method, base+c.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s %s: HTTP %d, want %d", c.method, c.path, resp.StatusCode, c.want)
		}
	}
}
