// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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
//   - the owner answers proceed or stop;
//   - the gate times out, which counts as stop.
//
// Proceed runs the recipe; stop fails the rule. Only the owner can
// answer. An answer is a signature, over the gate's id, the answer and
// the prompt, by a Secure Enclave key that signs only after Touch ID. Its
// public key is pinned in a root-owned file, so an agent on this machine
// can neither sign an answer nor swap the key. cvd checks the signature
// when an answer arrives, and the cv waiting at the gate checks it again,
// against the prompt it holds in memory, before acting on it, because the
// gate directory is writable by every process of this user.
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

	// The first line of every signed answer, so a signature over anything
	// else can never be taken for one.
	gateMessageTag = "cv-gate-v1"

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
	// How it resolved: "detected" (the [until:] check passed), "owner"
	// (a signed answer) or "timeout".
	How      string     `json:"how,omitempty"`
	Resolved *time.Time `json:"resolved,omitempty"`
	// Page is where the gate is shown and answered.
	Page string `json:"page"`
}

// gateAnswer is what cvd writes beside a gate once an answer's signature
// checks out.
type gateAnswer struct {
	Answer    string    `json:"answer"`
	Signature string    `json:"signature"` // base64 ASN.1 ECDSA P-256 over SHA-256
	At        time.Time `json:"at"`
}

// GatesHome returns the directory holding gate records: $CV_STATE_HOME/gates,
// else $XDG_STATE_HOME/cv/gates, else ~/.local/state/cv/gates.
func GatesHome() (string, error) {
	jobs, err := JobsHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(jobs), "gates"), nil
}

// GateMessage is the text an owner's answer signs.
func GateMessage(id, answer, prompt string) []byte {
	return []byte(gateMessageTag + "\n" + id + "\n" + answer + "\n" + prompt)
}

// VerifyGateAnswer checks that signature is the owner's answer to gate id
// with this prompt.
func VerifyGateAnswer(pub *ecdsa.PublicKey, id, prompt, answer, signature string) error {
	if answer != GateProceed && answer != GateStop {
		return fmt.Errorf("answer must be %q or %q", GateProceed, GateStop)
	}
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("signature is not base64: %w", err)
	}
	digest := sha256.Sum256(GateMessage(id, answer, prompt))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return errors.New("the signature is not the owner's")
	}
	return nil
}

// ParseGateOwnerKey reads a PEM P-256 public key.
func ParseGateOwnerKey(data []byte) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("the owner key is a %T, not an ECDSA key", key)
	}
	return pub, nil
}

// loadGateOwnerKey reads the owner's pinned public key. The file and its
// directory must belong to root and be writable by no one else; otherwise
// any process of this user could swap in a key of its own. Tests replace
// this function; nothing else can redirect it.
var loadGateOwnerKey = func() (*ecdsa.PublicKey, error) {
	path := GateOwnerKeyFile
	if err := checkRootOwned(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := checkRootOwned(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseGateOwnerKey(data)
}

// postGateNotice posts a gate's notification. Tests replace it, so a test
// run on a machine with the helper installed does not notify its owner.
var postGateNotice = notifyGate

// errNoOwnerKey explains how to enroll when no owner key is pinned.
func errNoOwnerKey(err error) error {
	return fmt.Errorf("no owner key is enrolled (%v); run cv -gate-enroll, which needs Touch ID and an administrator", err)
}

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

// AnswerGate records the owner's answer to an open gate, after checking
// its signature against the pinned owner key. The cv waiting at the gate
// checks it again before acting on it. The first answer stands.
func AnswerGate(id, answer, signature string) error {
	rec, err := ReadGate(id)
	if err != nil {
		return err
	}
	if rec.State != gateOpen {
		return fmt.Errorf("%w: gate %s is %s", ErrGateClosed, id, rec.State)
	}
	pub, err := loadGateOwnerKey()
	if err != nil {
		return errNoOwnerKey(err)
	}
	if err := VerifyGateAnswer(pub, id, rec.Prompt, answer, signature); err != nil {
		return fmt.Errorf("%w: %v", ErrNotOwner, err)
	}
	path, _ := gatePath(id)
	data, err := json.Marshal(gateAnswer{Answer: answer, Signature: signature, At: time.Now()})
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
	// ErrNotOwner is an answer whose signature is not the owner's.
	ErrNotOwner = errors.New("not the owner's answer")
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
	var walk func(t string)
	walk = func(t string) {
		if seen[t] {
			return
		}
		seen[t] = true
		rule, err := e.graph.Resolve(t)
		if err != nil {
			return
		}
		for _, p := range rule.prereqs {
			walk(p)
		}
		for _, p := range rule.orderOnlyPrereqs {
			walk(p)
		}
		if rule.gate != "" {
			e.logf("%s%s\n", planPrefix, gateStepText(rule.target, e.expandRuleText(rule, rule.gate)))
		}
	}
	for _, t := range targets {
		walk(t)
	}
}

// passGate holds a gated rule until its check passes, the owner answers,
// or the gate times out. It returns nil to proceed.
func (e *Executor) passGate(rule *resolvedRule) error {
	prompt := e.expandRuleText(rule, rule.gate)
	until := ""
	if rule.until != "" {
		until = e.expandRuleText(rule, rule.until)
	}
	if e.dryRun {
		e.logf("cv: gate %q would wait for the owner: %s\n", rule.target, prompt)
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

	e.logf("cv: gate %q is waiting for the owner: %s\n  answer at %s (until %s)\n", rule.target, prompt, rec.Page, rec.Deadline.Local().Format("2006-01-02 15:04"))
	if until != "" {
		e.logf("  it passes by itself once this succeeds: %s\n", until)
	}
	if _, err := loadGateOwnerKey(); err != nil {
		e.logf("cv: warning: %v; until then only the check or the timeout can resolve this gate\n", errNoOwnerKey(err))
	}
	if err := postGateNotice(rec); err != nil {
		e.logf("cv: warning: no notification for the gate: %v\n", err)
	}

	resolve := func(state, how, format string, args ...any) {
		at := time.Now()
		rec.State, rec.How, rec.Resolved = state, how, &at
		if err := writeGate(rec); err != nil {
			e.logf("cv: warning: recording the gate's answer: %v\n", err)
		}
		e.logf("cv: gate %q %s at %s\n", rule.target, fmt.Sprintf(format, args...), at.Local().Format("15:04:05"))
	}

	poll := time.NewTicker(gatePollInterval)
	defer poll.Stop()
	nextCheck := time.Now().Add(gateCheckInterval)
	nextBeat := time.Now().Add(gateHeartbeatInterval)
	var rejected []byte // the last answer refused, so it is reported once
	for range poll.C {
		now := time.Now()
		if data, err := os.ReadFile(answerPath); err == nil && len(data) <= maxGateAnswer && string(data) != string(rejected) {
			var a gateAnswer
			err := json.Unmarshal(data, &a)
			if err == nil {
				var pub *ecdsa.PublicKey
				if pub, err = loadGateOwnerKey(); err != nil {
					err = errNoOwnerKey(err)
				} else {
					err = VerifyGateAnswer(pub, rec.ID, prompt, a.Answer, a.Signature)
				}
			}
			if err != nil {
				rejected = data
				e.logf("cv: gate %q ignored an answer that is not the owner's: %v\n", rule.target, err)
			} else if a.Answer == GateProceed {
				resolve(gateProceeded, "owner", "proceeds: the owner answered proceed (Touch ID)")
				return nil
			} else {
				resolve(gateStopped, "owner", "stops: the owner answered stop (Touch ID)")
				return fmt.Errorf("the owner stopped %q at its gate", rule.target)
			}
		}
		if until != "" && !now.Before(nextCheck) {
			if runGateCheck(ctx, until, e.vars.Environ()) {
				resolve(gateProceeded, "detected", "proceeds: its check succeeded (%s)", until)
				return nil
			}
			nextCheck = time.Now().Add(gateCheckInterval)
		}
		if !now.Before(rec.Deadline) {
			resolve(gateStopped, "timeout", "stops: nobody answered within %s", rule.gateTimeout)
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
