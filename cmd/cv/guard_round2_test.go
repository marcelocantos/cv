// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/cv"
)

// Canaries for round 2 of the guard's security review (27 December
// 2026). Each failed on 38d9b1c. Every daemon is a private one on a
// private socket, every guard shell a stand-in, and every file one the
// test made under its own temporary directory.

func guardRecord(record string) string {
	data, _ := os.ReadFile(record)
	return string(data)
}

func skipInsideSandbox(t *testing.T) {
	t.Helper()
	if cv.SubmitterGuarded() {
		t.Skip("this test run is itself inside the guard, so everything it submits is guarded; run it outside it")
	}
}

// Finding 2: a resume carries its requester's sandbox state, and the
// mark sticks. On 38d9b1c a job submitted from outside a sandbox and
// resumed from inside one ran its commands through sh.
func TestAResumeFromInsideASandboxRunsTheJobGuarded(t *testing.T) {
	skipInsideSandbox(t)
	m := newMachine(t)
	shell, record := fakeGuardShell(t, m)
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project(`
!build:
    echo ran >> SHARED/out
`)
	run := func(guarded bool, args ...string) (stdout, stderr string) {
		t.Helper()
		cmd := m.cvWithSock(dir, sock, args...)
		if guarded {
			cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
		}
		var errs strings.Builder
		cmd.Stderr = &errs
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("cv %q: %v\n%s", args, err, errs.String())
		}
		return strings.TrimSpace(string(out)), errs.String()
	}
	id, _ := run(false, "-d", "build")
	run(false, "-wait", id)
	if guardRecord(record) != "" || jobGuarded(t, m, dir, sock, id) {
		t.Fatalf("a job submitted from outside a sandbox is guarded:\n%s", guardRecord(record))
	}

	// Resumed from inside a sandbox: guarded, and recorded as such.
	run(true, "-resume", id)
	run(false, "-wait", id)
	first := guardRecord(record)
	if !strings.Contains(first, "echo ran") {
		t.Errorf("the job resumed from inside a sandbox did not go through the guard shell:\n%s", first)
	}
	if !jobGuarded(t, m, dir, sock, id) {
		t.Errorf("job %s is not recorded as guarded after the resume", id)
	}

	// Resumed again from outside one: the mark does not come off.
	run(false, "-resume", id)
	run(false, "-wait", id)
	if guardRecord(record) == first || !jobGuarded(t, m, dir, sock, id) {
		t.Errorf("the guarded job lost its guard when resumed from outside a sandbox:\n%s", guardRecord(record))
	}
	if data, _ := os.ReadFile(m.shared("out")); string(data) != "ran\nran\nran\n" {
		t.Errorf("the job ran %q, want three runs", data)
	}

	// Without ids, from inside a sandbox, with a cvd that cannot take the
	// requester's state: refused, not handed over.
	old := oldDaemon(t, m, `{"ok":true,"pid":1,"version":"old","guard":1}`, nil)
	cmd := m.cvWithSock(dir, old, "-resume", id)
	cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "updated cvd") {
		t.Errorf("a resume from inside a sandbox was handed to a cvd from before the resume mark: %v\n%s", err, out)
	}
}

// oldDaemon is a stand-in cvd that answers /health with health and
// counts what it is asked to start or resume.
func oldDaemon(t *testing.T, m *machine, health string, asked *int) string {
	t.Helper()
	sock := filepath.Join("/tmp", "cvd-r2-"+filepath.Base(m.root)+".sock")
	os.Remove(sock)
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sock) })
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(health)) })
	count := func(w http.ResponseWriter, r *http.Request) {
		if asked != nil {
			*asked++
		}
		w.Write([]byte(`{"resumed":[]}`))
	}
	mux.HandleFunc("/jobs/start", count)
	mux.HandleFunc("/jobs/resume", count)
	server := &http.Server{Handler: mux}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return sock
}

// Finding 5: cvd fails closed. A request that does not carry the guard
// protocol comes from a cv that cannot say whether its caller is inside
// a sandbox (an older cv on PATH, or a program speaking to the socket
// in a cv's place). On 38d9b1c cvd started the job, unguarded.
func TestCvdRefusesARequestWithoutTheGuardProtocol(t *testing.T) {
	m := newMachine(t)
	shell, _ := fakeGuardShell(t, m)
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project(`
!build:
    touch SHARED/ran
`)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	post := func(path, body string) (int, string) {
		t.Helper()
		resp, err := client.Post("http://cvd"+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		text, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(text)
	}
	start := `{"dir":"` + dir + `","args":["build"],"env":["PATH=/usr/bin:/bin"]`
	for name, body := range map[string]string{
		"no protocol":           start + `}`,
		"the protocol before":   start + `,"guard":1}`,
		"guarded, no protocol":  start + `,"guarded":true}`,
		"a protocol not yet in": start + `,"guard":99}`,
	} {
		status, text := post("/jobs/start", body)
		if status == http.StatusOK || !strings.Contains(text, "Nothing was started") || !strings.Contains(text, "which -a cv") {
			t.Errorf("start with %s: HTTP %d\n%s", name, status, text)
		}
	}
	for name, body := range map[string]string{"no protocol": `{"ids":["1"]}`, "all, no protocol": `{}`} {
		if status, text := post("/jobs/resume", body); status == http.StatusOK || !strings.Contains(text, "Nothing was started") {
			t.Errorf("resume with %s: HTTP %d\n%s", name, status, text)
		}
	}
	out, _ := m.cvWithSock(dir, sock, "-status", "-json").Output()
	if s := strings.TrimSpace(string(out)); s != "[]" && s != "null" && s != "" {
		t.Errorf("a job was recorded:\n%s", out)
	}
	if m.exists("ran") {
		t.Error("the recipe ran")
	}
	// The cv of this build is taken as before.
	id, err := m.cvWithSock(dir, sock, "-d", "build").Output()
	if err != nil {
		t.Fatalf("cv -d against the same cvd: %v", err)
	}
	if err := m.cvWithSock(dir, sock, "-wait", strings.TrimSpace(string(id))).Run(); err != nil || !m.exists("ran") {
		t.Errorf("the current cv's job did not run: %v", err)
	}
}

// Finding 3: in a guarded job the supervisor's own file operations go
// through the guard shell. Here the stand-in guard refuses removals, as
// the real one refuses a protected path: the failed target stays, and
// the log says so. On 38d9b1c the supervisor removed it with its own
// hands, and made the target's folder the same way.
func TestAGuardedJobsSupervisorActsThroughTheGuardShell(t *testing.T) {
	m := newMachine(t)
	shell, record := filepath.Join(m.root, "guard-shell"), filepath.Join(m.root, "guard-record")
	script := "#!/bin/sh\nif [ \"$1\" = --may-write ]; then exit 0; fi\n" +
		"printf 'guarded: %s\\n' \"$2\" >> '" + record + "'\n" +
		"case \"$2\" in *'/bin/rm '*) echo 'stand-in guard: REFUSED' >&2; exit 126;; esac\n" +
		"exec /bin/sh \"$@\"\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project(`
SHARED/made/canary:
    echo half-written > SHARED/made/canary
    exit 1
`)
	cmd := m.cvWithSock(dir, sock, "-d", m.shared("made/canary"))
	cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if err := m.cvWithSock(dir, sock, "-wait", id).Run(); err == nil {
		t.Fatal("the job with a failing recipe succeeded")
	}
	log, _ := m.cvWithSock(dir, sock, "-log", id).Output()
	recorded := guardRecord(record)
	if !strings.Contains(recorded, "/bin/mkdir -p") {
		t.Errorf("the target's folder was not made through the guard shell:\n%s\n%s", recorded, log)
	}
	if !strings.Contains(recorded, "/bin/rm -f") {
		t.Errorf("the failed target's removal did not go through the guard shell:\n%s\n%s", recorded, log)
	}
	if data, _ := os.ReadFile(m.shared("made/canary")); string(data) != "half-written\n" {
		t.Errorf("the guard refused the removal, and the target is %q", data)
	}
	if !strings.Contains(string(log), "left in place") {
		t.Errorf("the job's log does not say the target was left:\n%s", log)
	}
}

// The nit on the client's probe: safesh's guard is still safesh's guard
// when the owner's folder list happens to allow writes where the probe
// file goes. Here cv runs inside one that denies writes everywhere but
// under /private (where the probe file, the test's files and the socket
// are), and its job must be guarded. On 38d9b1c the probe answered "not
// inside" and the job ran through sh. Since target T81 the guard says so
// itself: its profile denies the probe file and allows the mark,
// whatever the folder list opens. A sandbox of this shape without those
// two rules is not safesh's, and is no longer marked.
func TestTheClientKnowsItIsInsideASandboxThatAllowsTheProbe(t *testing.T) {
	skipInsideSandbox(t)
	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skip("no sandbox-exec on this system")
	}
	m := newMachine(t)
	shell, record := fakeGuardShell(t, m)
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project(`
!build:
    echo recipe-ran > SHARED/out
`)
	inner := m.cvWithSock(dir, sock, "-d", "build")
	// safesh's guard with a folder list that opens /private, which holds
	// the folder both of cv's questions are asked in. The guard's last
	// two rules about creating still answer them.
	const profile = `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "/private") (subpath "/dev"))` +
		`(deny file-write* (literal "/private/var/db/.cv-sandbox-probe"))(allow file-write-create file-write-unlink (literal "/private/var/db/.safesh-guard"))`
	cmd := exec.Command("/usr/bin/sandbox-exec", append([]string{"-p", profile, inner.Path}, inner.Args[1:]...)...)
	cmd.Dir, cmd.Env = inner.Dir, inner.Env
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d inside a sandbox: %v\n%s", err, errs.String())
	}
	id := strings.TrimSpace(string(out))
	if err := m.cvWithSock(dir, sock, "-wait", id).Run(); err != nil {
		t.Fatalf("cv -wait %s: %v", id, err)
	}
	if !strings.Contains(errs.String(), "is guarded") || !strings.Contains(guardRecord(record), "echo recipe-ran") || !jobGuarded(t, m, dir, sock, id) {
		t.Errorf("a job submitted from inside a guard whose folder list opens the probe's own folder is not guarded:\n%s\n%s", errs.String(), guardRecord(record))
	}
}
