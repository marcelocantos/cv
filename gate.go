// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Human gates (DESIGN.md §12, "Human gates"). A rule annotated [gate: "<prompt>"] does
// not run its recipe when it becomes ready. cv opens a gate instead and
// holds the rule until one of these happens:
//
//   - its [until: <check>] succeeds: the work was detected as done;
//   - the user answers proceed or stop, on the gate's page or its
//     notification;
//   - the gate times out, which counts as stop.
//
// Proceed runs the recipe; stop fails the rule. Only the user answers a
// gate. That is a rule for agents, stated on the buttons and in the docs,
// not a lock: agents here are trusted, if sometimes over-eager, and every
// answer records where it came from, so one an agent gave would show.
//
// A gate is a JSON record in GatesHome, written by the cv that waits at
// it, beside an answer file written by cvd. The record's modification
// time is a heartbeat: a gate whose cv has stopped touching it is
// abandoned, not open.

const (
	defaultGateTimeout = 24 * time.Hour
	// How often the waiting cv looks for an answer.
	gatePollInterval = 500 * time.Millisecond
	// How often it runs the rule's [until:] check, and how long one run
	// may take.
	gateCheckInterval = 2 * time.Second
	gateCheckTimeout  = 30 * time.Second
	// How often the waiting cv touches its gate record, and how old the
	// touch may be before the gate counts as abandoned.
	gateHeartbeatInterval = 5 * time.Second
	gateStaleAfter        = 30 * time.Second

	GateProceed = "proceed"
	GateStop    = "stop"

	// Gate record states.
	gateOpen      = "open"
	gateProceeded = "proceeded"
	gateStopped   = "stopped"
	// Shown, never stored: an open gate whose cv has gone away.
	gateAbandoned = "abandoned"

	gateAnswerSuffix = ".answer"
	maxGateAnswer    = 4 << 10
)

// GateRecord is a gate as stored in GatesHome and shown on the pages.
type GateRecord struct {
	ID       string    `json:"id"`
	JobID    string    `json:"job_id,omitempty"`
	Rule     string    `json:"rule"`
	Prompt   string    `json:"prompt"`
	Until    string    `json:"until,omitempty"`
	Dir      string    `json:"dir"`
	Opened   time.Time `json:"opened"`
	Deadline time.Time `json:"deadline"`
	PID      int       `json:"pid"`
	// open, proceeded or stopped; abandoned when read back stale.
	State string `json:"state"`
	// How it resolved: "detected" (the [until:] check passed), "answered"
	// or "timeout"; Via says where an answer came from.
	How      string     `json:"how,omitempty"`
	Via      string     `json:"via,omitempty"`
	Resolved *time.Time `json:"resolved,omitempty"`
	// Page is where the gate is shown and answered.
	Page string `json:"page"`
}

// gateAnswer is what cvd writes beside a gate when the user answers.
type gateAnswer struct {
	Answer string    `json:"answer"`
	Via    string    `json:"via"` // where it came from: "page" or "notification"
	At     time.Time `json:"at"`
}

// Where an answer came from.
const (
	GateViaPage         = "page"
	GateViaNotification = "notification"
)

// GatesHome returns the directory holding gate records: $CV_STATE_HOME/gates,
// else $XDG_STATE_HOME/cv/gates, else ~/.local/state/cv/gates.
func GatesHome() (string, error) {
	jobs, err := JobsHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(jobs), "gates"), nil
}

// postGateNotice posts a gate's notification. Tests replace it, so a test
// run on a machine with the helper installed does not notify its owner.
var postGateNotice = notifyGate

func gatePath(id string) (string, error) {
	if !validGateID(id) {
		return "", fmt.Errorf("invalid gate id %q", id)
	}
	home, err := GatesHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, id+".json"), nil
}

var gateIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validGateID(id string) bool { return gateIDPattern.MatchString(id) }

// writeGate stores a gate record atomically.
func writeGate(rec *GateRecord) error {
	path, err := gatePath(rec.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadGate reads a gate record. An open gate whose cv has not touched it
// within gateStaleAfter comes back abandoned.
func ReadGate(id string) (*GateRecord, error) {
	path, err := gatePath(id)
	if err != nil {
		return nil, err
	}
	return readGateFile(path)
}

func readGateFile(path string) (*GateRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec GateRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if rec.State == gateOpen {
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > gateStaleAfter {
			rec.State = gateAbandoned
		}
	}
	return &rec, nil
}

// ListGates returns every gate record, oldest first.
func ListGates() ([]*GateRecord, error) {
	home, err := GatesHome()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(home)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var gates []*GateRecord
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || !validGateID(strings.TrimSuffix(name, ".json")) {
			continue
		}
		rec, err := readGateFile(filepath.Join(home, name))
		if err != nil {
			continue // being replaced, or not ours
		}
		gates = append(gates, rec)
	}
	sort.Slice(gates, func(i, j int) bool { return gates[i].Opened.Before(gates[j].Opened) })
	return gates, nil
}

// AnswerGate records the user's answer to an open gate. The first answer
// stands.
func AnswerGate(id, answer, via string) error {
	if answer != GateProceed && answer != GateStop {
		return fmt.Errorf("%w: answer must be %q or %q", ErrBadAnswer, GateProceed, GateStop)
	}
	if via != GateViaPage && via != GateViaNotification {
		return fmt.Errorf("%w: via must be %q or %q", ErrBadAnswer, GateViaPage, GateViaNotification)
	}
	rec, err := ReadGate(id)
	if err != nil {
		return err
	}
	if rec.State != gateOpen {
		return fmt.Errorf("%w: gate %s is %s", ErrGateClosed, id, rec.State)
	}
	path, _ := gatePath(id)
	data, err := json.Marshal(gateAnswer{Answer: answer, Via: via, At: time.Now()})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(strings.TrimSuffix(path, ".json")+gateAnswerSuffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return fmt.Errorf("%w: gate %s already has an answer", ErrGateClosed, id)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

var (
	// ErrBadAnswer is an answer that is neither proceed nor stop.
	ErrBadAnswer = errors.New("bad answer")
	// ErrGateClosed is an answer to a gate that is no longer open.
	ErrGateClosed = errors.New("gate is not open")
)

// gateAnchor is the fragment that names rule's gate on a job page.
func gateAnchor(rule string) string {
	var b strings.Builder
	for _, r := range rule {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return "gate-" + b.String()
}

// gateStepText is the gate's line in a job's checklist.
func gateStepText(rule, prompt string) string {
	return "Gate " + rule + ": " + prompt
}

// gatePageURL is where gate rec is shown: its job's page, or the gates
// page for a cv run outside a detached job.
func gatePageURL(jobID, rule, id string) string {
	addr := os.Getenv(MCPAddrEnv)
	if addr == "" {
		addr = DefaultMCPAddr
	}
	if jobID != "" {
		return JobPageURL(addr, jobID) + "#" + gateAnchor(rule)
	}
	return "http://" + addr + "/gates#gate-" + id
}

// expandRuleText expands variables in a gate's prompt or check the way a
// recipe's are, with $target, $input, $inputs and $stem set.
func (e *Executor) expandRuleText(rule *resolvedRule, s string) string {
	vars := e.vars.Clone()
	vars.Set("target", rule.target)
	if len(rule.prereqs) > 0 {
		vars.Set("input", rule.prereqs[0])
	}
	vars.Set("inputs", strings.Join(rule.prereqs, " "))
	if rule.stem != "" {
		vars.Set("stem", rule.stem)
	}
	return vars.Expand(s)
}

func (e *Executor) logf(format string, args ...any) {
	e.outputMu.Lock()
	defer e.outputMu.Unlock()
	fmt.Fprintf(os.Stderr, format, args...)
}

// PlanGates announces, in a detached job's log, the gated rules the build
// of targets can reach, so the job page lists them before they open.
func (e *Executor) PlanGates(targets []string) {
	if currentJobID == "" || e.dryRun {
		return
	}
	seen := map[string]bool{}
	var walk func(e *Executor, t string)
	walk = func(e *Executor, t string) {
		if name, configs, ok := e.graph.configuredRequest(t); ok {
			view, err := e.configured(configs)
			if err != nil {
				return
			}
			e, t = view, name
		}
		id := e.graph.qualified(t)
		if seen[id] {
			return
		}
		seen[id] = true
		rule, err := e.graph.Resolve(t)
		if err != nil {
			return
		}
		for _, p := range rule.prereqs {
			walk(e, p)
		}
		for _, p := range rule.orderOnlyPrereqs {
			walk(e, p)
		}
		if rule.gate != "" {
			e.logf("%s%s\n", planPrefix, gateStepText(rule.target, e.expandRuleText(rule, rule.gate)))
		}
	}
	for _, t := range targets {
		walk(e, t)
	}
}

// passGate holds a gated rule until its check passes, the user answers,
// or the gate times out. It returns nil to proceed.
func (e *Executor) passGate(rule *resolvedRule) error {
	prompt := e.expandRuleText(rule, rule.gate)
	until := ""
	if rule.until != "" {
		until = e.expandRuleText(rule, rule.until)
	}
	if e.dryRun {
		e.logf("cv: gate %q would wait for the user: %s\n", rule.target, prompt)
		if until != "" {
			e.logf("  or until: %s\n", until)
		}
		return nil
	}
	inJob := currentJobID != ""
	if inJob {
		e.logf("%s%s\n", stepPrefix, gateStepText(rule.target, prompt))
	}

	ctx := context.Background()
	if until != "" && runGateCheck(ctx, until, e.vars.Environ()) {
		e.logf("cv: gate %q passed: its check succeeded before it opened (%s)\n", rule.target, until)
		return nil
	}

	cwd, _ := os.Getwd()
	now := time.Now()
	rec := &GateRecord{
		ID:       newToken(),
		JobID:    currentJobID,
		Rule:     rule.target,
		Prompt:   prompt,
		Until:    until,
		Dir:      cwd,
		Opened:   now,
		Deadline: now.Add(rule.gateTimeout),
		PID:      os.Getpid(),
		State:    gateOpen,
	}
	rec.Page = gatePageURL(rec.JobID, rec.Rule, rec.ID)
	if err := writeGate(rec); err != nil {
		return fmt.Errorf("opening the gate for %q: %w", rule.target, err)
	}
	path, _ := gatePath(rec.ID)
	answerPath := strings.TrimSuffix(path, ".json") + gateAnswerSuffix

	e.logf("cv: gate %q is waiting for the user: %s\n  the user answers at %s (until %s); agents must not answer it\n", rule.target, prompt, rec.Page, rec.Deadline.Local().Format("2006-01-02 15:04"))
	if until != "" {
		e.logf("  it passes by itself once this succeeds: %s\n", until)
	}
	if err := postGateNotice(rec); err != nil {
		e.logf("cv: warning: no notification for the gate: %v\n", err)
	}

	resolve := func(state, how, via, format string, args ...any) {
		at := time.Now()
		rec.State, rec.How, rec.Via, rec.Resolved = state, how, via, &at
		if err := writeGate(rec); err != nil {
			e.logf("cv: warning: recording the gate's answer: %v\n", err)
		}
		e.logf("cv: gate %q %s at %s\n", rule.target, fmt.Sprintf(format, args...), at.Local().Format("15:04:05"))
	}

	poll := time.NewTicker(gatePollInterval)
	defer poll.Stop()
	nextCheck := time.Now().Add(gateCheckInterval)
	nextBeat := time.Now().Add(gateHeartbeatInterval)
	var rejected []byte // the last unreadable answer, so it is reported once
	for range poll.C {
		now := time.Now()
		if data, err := os.ReadFile(answerPath); err == nil && len(data) <= maxGateAnswer && string(data) != string(rejected) {
			var a gateAnswer
			switch err := json.Unmarshal(data, &a); {
			case err != nil || (a.Answer != GateProceed && a.Answer != GateStop):
				rejected = data
				e.logf("cv: gate %q ignored an unreadable answer\n", rule.target)
			case a.Answer == GateProceed:
				resolve(gateProceeded, "answered", a.Via, "proceeds: the user answered proceed (from the %s)", a.Via)
				return nil
			default:
				resolve(gateStopped, "answered", a.Via, "stops: the user answered stop (from the %s)", a.Via)
				return fmt.Errorf("the user stopped %q at its gate", rule.target)
			}
		}
		if until != "" && !now.Before(nextCheck) {
			if runGateCheck(ctx, until, e.vars.Environ()) {
				resolve(gateProceeded, "detected", "", "proceeds: its check succeeded (%s)", until)
				return nil
			}
			nextCheck = time.Now().Add(gateCheckInterval)
		}
		if !now.Before(rec.Deadline) {
			resolve(gateStopped, "timeout", "", "stops: nobody answered within %s", rule.gateTimeout)
			return fmt.Errorf("the gate for %q timed out after %s", rule.target, rule.gateTimeout)
		}
		if !now.Before(nextBeat) {
			_ = os.Chtimes(path, now, now)
			nextBeat = now.Add(gateHeartbeatInterval)
		}
	}
	return nil // unreachable: the ticker never closes
}

// runGateCheck runs a gate's [until:] check and reports whether it
// succeeded. Its output is discarded.
func runGateCheck(ctx context.Context, check string, env []string) bool {
	ctx, cancel := context.WithTimeout(ctx, gateCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", check)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}
