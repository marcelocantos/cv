// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/cv"
)

// fakeGuardShell is a stand-in for safesh: it appends the script it was
// handed to a record file and then runs it under sh, as the real one
// would run it under its guard. It guards nothing; these tests are about
// which shell cv starts, and safesh's own tests are about the guard.
func fakeGuardShell(t *testing.T, m *machine) (shell, record string) {
	t.Helper()
	shell, record = filepath.Join(m.root, "guard-shell"), filepath.Join(m.root, "guard-record")
	// --may-write is the one question cv asks the guard shell without a
	// script: may a command write this folder? The stand-in says yes.
	script := "#!/bin/sh\nif [ \"$1\" = --may-write ]; then exit 0; fi\n" +
		"printf 'guarded: %s\\n' \"$2\" >> '" + record + "'\nexec /bin/sh \"$@\"\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shell, record
}

func jobGuarded(t *testing.T, m *machine, dir, sock, id string) bool {
	t.Helper()
	out, err := m.cvWithSock(dir, sock, "-status", "-json", id).Output()
	if err != nil {
		t.Fatalf("cv -status -json %s: %v", id, err)
	}
	var jobs []struct {
		Guarded bool `json:"guarded"`
	}
	if err := json.Unmarshal(out, &jobs); err != nil || len(jobs) != 1 {
		t.Fatalf("cv -status -json %s: %v\n%s", id, err, out)
	}
	return jobs[0].Guarded
}

// A job submitted from inside a sandbox is handed to cvd, which runs
// outside every sandbox. Its recipes and ad-hoc commands are started
// through the guard shell cvd was given, not through sh, and the job's
// record says so. A job submitted from outside one runs as before.
func TestAGuardedJobRunsItsCommandsThroughTheGuardShell(t *testing.T) {
	m := newMachine(t)
	shell, record := fakeGuardShell(t, m)
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project(`
!build:
    echo recipe-ran > SHARED/out
`)
	submit := func(guarded bool, args ...string) (id, stderr string) {
		t.Helper()
		cmd := m.cvWithSock(dir, sock, append([]string{"-d"}, args...)...)
		if guarded {
			cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
		}
		// The submitter's own idea of a guard shell counts for nothing.
		cmd.Env = append(cmd.Env, "CV_GUARD_SHELL=/nonexistent/chosen-by-the-submitter")
		var errs strings.Builder
		cmd.Stderr = &errs
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("cv -d %q: %v\n%s", args, err, errs.String())
		}
		id = strings.TrimSpace(string(out))
		if err := m.cvWithSock(dir, sock, "-wait", id).Run(); err != nil {
			t.Fatalf("cv -wait %s: %v", id, err)
		}
		return id, errs.String()
	}
	recorded := func() string {
		data, _ := os.ReadFile(record)
		return string(data)
	}

	id, stderr := submit(true, "build")
	if !strings.Contains(stderr, "is guarded") {
		t.Errorf("cv -d did not say the job is guarded:\n%s", stderr)
	}
	if !m.exists("out") {
		t.Fatal("the guarded job's recipe did not run")
	}
	if !strings.Contains(recorded(), "echo recipe-ran") {
		t.Errorf("the recipe did not go through the guard shell; it recorded:\n%s", recorded())
	}
	if !jobGuarded(t, m, dir, sock, id) {
		t.Errorf("job %s is not recorded as guarded", id)
	}
	detail, _ := m.cvWithSock(dir, sock, "-status", id).Output()
	if !strings.Contains(string(detail), "guard") {
		t.Errorf("cv -status %s does not show the guard:\n%s", id, detail)
	}

	// An ad-hoc command keeps its words apart on the way through.
	before := recorded()
	id, _ = submit(true, "--", "sh", "-c", "echo \"$1\" > \"$0\"", m.shared("adhoc"), "two words")
	if data, _ := os.ReadFile(m.shared("adhoc")); string(data) != "two words\n" {
		t.Errorf("the guarded ad-hoc command wrote %q", data)
	}
	if recorded() == before {
		t.Errorf("the ad-hoc command of guarded job %s did not go through the guard shell", id)
	}

	if cv.SubmitterGuarded() {
		t.Log("this test run is itself inside the guard, so every job it submits is guarded; the unguarded half is skipped")
		return
	}
	before = recorded()
	os.Remove(m.shared("out"))
	id, stderr = submit(false, "build")
	if !m.exists("out") || recorded() != before || strings.Contains(stderr, "guarded") || jobGuarded(t, m, dir, sock, id) {
		t.Errorf("a job submitted from outside a sandbox went through the guard shell, or says it did:\n%s\n%s", stderr, recorded())
	}
}

// A guarded job that cannot be guarded does not start, and leaves no
// job behind: running it unguarded is the fault this exists to stop.
func TestAGuardedJobWithNoGuardShellDoesNotStart(t *testing.T) {
	m := newMachine(t)
	_, sock := m.startDaemon("-guard-shell", filepath.Join(m.root, "no-such-guard-shell"))
	dir := m.project(`
!build:
    touch SHARED/ran-unguarded
`)
	cmd := m.cvWithSock(dir, sock, "-d", "build")
	cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
	var errs strings.Builder
	cmd.Stderr = &errs
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("cv -d started job %s with no guard shell", strings.TrimSpace(string(out)))
	}
	if !strings.Contains(errs.String(), "Nothing was started") || !strings.Contains(errs.String(), "no-such-guard-shell") {
		t.Errorf("the refusal does not say what is missing:\n%s", errs.String())
	}
	out, _ := m.cvWithSock(dir, sock, "-status", "-json").Output()
	if s := strings.TrimSpace(string(out)); s != "[]" && s != "null" && s != "" {
		t.Errorf("a job was recorded:\n%s", out)
	}
	if m.exists("ran-unguarded") {
		t.Error("the recipe ran")
	}
}

// A cvd from before the guard would drop the mark and run the job
// unguarded. The client asks first and refuses.
func TestAGuardedJobIsNotHandedToACvdThatWouldDropTheMark(t *testing.T) {
	m := newMachine(t)
	sock := filepath.Join("/tmp", "cvd-old-"+filepath.Base(m.root)+".sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sock) })
	started := false
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"pid":1,"version":"old","runner_protocol":1}`))
	})
	mux.HandleFunc("/jobs/start", func(w http.ResponseWriter, r *http.Request) {
		started = true
		w.Write([]byte(`{"id":"1","dir":"/","args":[],"env":[]}`))
	})
	server := &http.Server{Handler: mux}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })

	dir := m.project(`
!build:
    true
`)
	cmd := m.cvWithSock(dir, sock, "-d", "build")
	cmd.Env = append(cmd.Env, cv.GuardedEnv+"=1")
	var errs strings.Builder
	cmd.Stderr = &errs
	if _, err := cmd.Output(); err == nil {
		t.Fatal("cv -d handed a guarded job to a cvd that does not know the mark")
	}
	if started || !strings.Contains(errs.String(), "updated cvd") {
		t.Errorf("started=%v; cv said:\n%s", started, errs.String())
	}
}
