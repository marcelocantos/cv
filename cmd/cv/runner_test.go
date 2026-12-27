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
	stdio := filepath.Join(bin, "stdio")
	if err := os.WriteFile(stdio, []byte(ssh), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexit 98\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SUBMITTER_MARKER", "kept-on-coordinator")

	dir := m.project(`
!remote [portable] [reads: data/*.txt .env]:
    test -f data/untracked.txt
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
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitDo := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write(".env", "fixture")
	write("data/untracked.txt", "declared, so it goes")
	// The project tracks its cvfile; cv's own state is not part of it.
	write(".gitignore", ".cv/\n")
	gitDo("init", "-q")
	gitDo("add", "cvfile", ".gitignore")
	physicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(m.root, "config", "runners.json")
	config, err := json.Marshal(map[string]any{"test-runner": map[string]any{
		"destination": "stdio-fixture", "command": stdio, "projects": []string{physicalDir},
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
	// Dispatch says what the goal's inputs name and it did not send.
	wait(first, 0, `snapshot leaves out ".env", which the declared inputs name`)
	if got := status(first); !strings.Contains(got, "test-runner") || !strings.Contains(got, "snapshot:") || strings.Contains(got, "sync:     0 bytes in") {
		t.Fatalf("first remote status:\n%s", got)
	}
	second := submit("remote", "marker=again")
	wait(second, 0, "remote again\n")
	if got := status(second); !strings.Contains(got, "0 bytes in") {
		t.Fatalf("unchanged tree transferred content:\n%s", got)
	}
	// An older boot hook could have already updated both device numbers.
	// A later dispatch must not delete a file on that evidence alone.
	records, err := filepath.Glob(filepath.Join(runner, "workspaces", "*", "tree.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("runner records %q: %v", records, err)
	}
	record := records[0]
	original, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(original, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "directory_birth_ns")
	delete(fields, "record_parent_birth_ns")
	legacy, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "data", "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	wait(submit("bad"), 1, "workspace record lacks directory creation times")
	if got, err := os.ReadFile(filepath.Join(filepath.Dir(record), "tree", "data", "untracked.txt")); err != nil || string(got) != "declared, so it goes" {
		t.Fatalf("runner changed an unverified tree: %q, %v", got, err)
	}
	if err := os.WriteFile(record, original, 0o600); err != nil {
		t.Fatal(err)
	}
	write("data/untracked.txt", "declared, so it goes")
	// The other goals declare nothing, so for them the file must be tracked.
	refused := submit("bad")
	wait(refused, 1, `"data/untracked.txt"`)
	gitDo("add", "-N", "data/untracked.txt")
	wait(submit("bad"), 1, "seeded-failure\n")
	// A file neither tracked nor declared stops the dispatch by name.
	write("stray.txt", "somebody's notes")
	refused = submit("bad")
	wait(refused, 1, `"stray.txt"`)
	wait(refused, 1, "git add -N")
	if err := os.Remove(filepath.Join(dir, "stray.txt")); err != nil {
		t.Fatal(err)
	}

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
