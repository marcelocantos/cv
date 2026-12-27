// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/cv"
)

// Target T81, with the real binary and a cvd of the test's own: `cv -d`
// from inside a sandbox shaped like safesh's is guarded, and from inside
// one shaped like Jevons's scripts/sandbox.py it is not. On 839af09 the
// second was guarded too.
func TestOnlyAJobFromUnderSafeshIsMarkedGuarded(t *testing.T) {
	if cv.SubmitterGuarded() {
		t.Skip("this test run is itself inside the guard, and macOS applies no second sandbox inside a first; run it outside it")
	}
	m := newMachine(t)
	shell, record := fakeGuardShell(t, m)
	_, sock := m.startDaemon("-guard-shell", shell)
	dir := m.project("")
	// What both sandboxes let a command write: the temporary folders,
	// which hold the test's job registry and the socket.
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writable := `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "/dev") (subpath "` + tmp + `") (subpath "/private/tmp"))`
	submit := func(profile string) (id, stderr string) {
		t.Helper()
		inner := m.cvWithSock(dir, sock, "-d", "--", "true")
		cmd := exec.Command("/usr/bin/sandbox-exec", append([]string{"-p", profile}, inner.Args...)...)
		cmd.Dir, cmd.Env = inner.Dir, inner.Env
		var errs strings.Builder
		cmd.Stderr = &errs
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("cv -d inside a sandbox: %v\n%s", err, errs.String())
		}
		id = strings.TrimSpace(string(out))
		if err := m.cvWithSock(dir, sock, "-wait", id).Run(); err != nil {
			t.Fatalf("cv -wait %s: %v", id, err)
		}
		return id, errs.String()
	}

	id, stderr := submit(writable +
		`(deny file-write* (literal "/private/var/db/.cv-sandbox-probe"))(allow file-write-create file-write-unlink (literal "/private/var/db/.safesh-guard"))`)
	if !strings.Contains(stderr, "is guarded") || !jobGuarded(t, m, dir, sock, id) || !strings.Contains(guardRecord(record), "guarded:") {
		t.Errorf("a job submitted from under safesh's guard is not guarded:\n%s\n%s", stderr, guardRecord(record))
	}

	before := guardRecord(record)
	id, stderr = submit(writable + `(deny appleevent-send)`)
	if strings.Contains(stderr, "does not say it marks its guard") {
		// A safesh from before the mark is installed for this account,
		// and cv guards every sandbox's jobs until it is updated.
		t.Skipf("the guard shell installed here is too old to tell from another sandbox, so the second half cannot be shown:\n%s", stderr)
	}
	if strings.Contains(stderr, "guarded") || jobGuarded(t, m, dir, sock, id) || guardRecord(record) != before {
		t.Errorf("a job submitted from another sandbox was marked guarded:\n%s\n%s", stderr, guardRecord(record))
	}
}
