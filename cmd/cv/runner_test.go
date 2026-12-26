// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortableGoalThroughDetachedRunner(t *testing.T) {
	m := newMachine(t)
	runner := t.TempDir()
	bin := t.TempDir()
	// Replace only the SSH hop. Both endpoints run the real CLI on distinct
	// ledgers, and the runner reads and writes files in its own workspace.
	shQuote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	ssh := "#!/bin/sh\nexec " + shQuote(cvBin) + " -runner-stdio " + shQuote(runner) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SUBMITTER_MARKER", "kept-on-coordinator")

	dir := m.project(`
!remote [portable]:
    test -z "$$SUBMITTER_MARKER"
    test ! -e .env
    printf 'remote %s\n' "$marker"
!bad [portable]:
    echo seeded-failure
    false
!blocked [portable]: local
!local:
    echo local-only
!long [portable]:
    echo waiting-for-cancel
    sleep 60
`)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	physicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(m.root, "config", "runners.json")
	config, err := json.Marshal(map[string]any{"test-runner": map[string]any{
		"destination": "stdio-fixture", "command": "ignored-by-test-ssh", "projects": []string{physicalDir},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		t.Fatal(err)
	}

	_, socket := m.startDaemon()
	submit := func(goal string, args ...string) string {
		t.Helper()
		argv := append([]string{"-d", "-on", "test-runner", goal}, args...)
		out, err := m.cvWithSock(dir, socket, argv...).Output()
		if err != nil {
			t.Fatalf("submit %s: %v", goal, err)
		}
		return strings.TrimSpace(string(out))
	}
	status := func(id string) string {
		t.Helper()
		out, err := m.cvWithSock(dir, socket, "-status", id).CombinedOutput()
		if err != nil {
			t.Fatalf("status %s: %v\n%s", id, err, out)
		}
		return string(out)
	}
	wait := func(id string, code int, wantLog string) {
		t.Helper()
		out, err := m.cvWithSock(dir, socket, "-wait", id).CombinedOutput()
		gotCode := 0
		if err != nil {
			exit, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			gotCode = exit.ExitCode()
		}
		log, err := m.cvWithSock(dir, socket, "-log", id).CombinedOutput()
		if err != nil || gotCode != code || !strings.Contains(string(log), wantLog) {
			t.Fatalf("job %s: exit %d, want %d, wait %s, log (%v) %s", id, gotCode, code, out, err, log)
		}
	}

	ungranted := m.project("!remote [portable]:\n    echo never\n")
	if out, err := m.cvWithSock(ungranted, socket, "-d", "-on", "test-runner", "remote").CombinedOutput(); err == nil || !strings.Contains(string(out), "has no grant") {
		t.Fatalf("ungranted directory: %v\n%s", err, out)
	}
	wait(submit("blocked"), 1, `rule "local" cannot run on a runner`)
	first := submit("remote", "marker=explicit")
	wait(first, 0, "remote explicit\n")
	if got := status(first); !strings.Contains(got, "test-runner") || !strings.Contains(got, "snapshot:") || strings.Contains(got, "sync:     0 bytes in") {
		t.Fatalf("first remote status:\n%s", got)
	}
	second := submit("remote", "marker=again")
	wait(second, 0, "remote again\n")
	if got := status(second); !strings.Contains(got, "0 bytes in") {
		t.Fatalf("unchanged tree transferred content:\n%s", got)
	}
	wait(submit("bad"), 1, "seeded-failure\n")

	id := submit("long")
	t.Cleanup(func() { _ = m.cvWithSock(dir, socket, "-cancel", id).Run() })
	waitFor(t, "runner recipe to start", func() bool {
		log, _ := m.cvWithSock(dir, socket, "-log", id).Output()
		return strings.Contains(string(log), "waiting-for-cancel")
	})
	if out, err := m.cvWithSock(dir, socket, "-cancel", id).CombinedOutput(); err != nil {
		t.Fatalf("cancel: %v\n%s", err, out)
	}
	waitFor(t, "runner to confirm cancellation", func() bool {
		return strings.Contains(status(id), "job "+id+": cancelled")
	})
}
