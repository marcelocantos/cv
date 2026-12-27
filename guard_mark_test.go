// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func guardStateName(s guardState) string {
	return map[guardState]string{noGuard: "no guard", safeshGuard: "safesh's guard", otherSandbox: "another sandbox"}[s]
}

// Target T81: only a job submitted from under safesh is marked guarded.
// The profiles here have the shape of the sandboxes on the owner's
// machine. Each is applied to this test binary, which then asks the
// kernel exactly as cv does. The real ones (safesh, Jevons's
// scripts/sandbox.py, `codex sandbox`) were tried by hand on macOS
// 27.2.1 and gave the same answers.
//
// Before this, every one of the sandboxes below marked a job, and so did
// the one that denies only the network: a job from a sandbox.py target,
// or from Codex with its own sandbox on, was guarded by a shell whose
// folder list was never meant for it.
func TestOnlySafeshsGuardIsTakenForTheGuard(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the kernel guard is seatbelt, on macOS")
	}
	if state := kernelGuardState(); state != noGuard {
		t.Skipf("this test run is itself inside %s, and macOS applies no second sandbox inside a first; run it outside one", guardStateName(state))
	}
	if os.Geteuid() == 0 {
		t.Skip("root can create both files, so the kernel refuses neither")
	}
	tmp := t.TempDir()
	lit := func(path string) string { return `(literal "` + path + `")` }
	mark := "(deny file-write* " + lit(guardProbePath) + ")(allow file-write-create file-write-unlink " + lit(guardMarkPath) + ")"
	denyDefault := "(version 1)(deny default)(allow process-exec)(allow process-fork)(allow signal (target same-sandbox))" +
		"(allow file-read*)(allow sysctl-read)(allow mach-lookup)(allow file-write-data " + lit("/dev/null") + ")"
	for _, c := range []struct {
		name, profile string
		want          guardState
	}{
		{"no sandbox", "", noGuard},
		{"safesh", `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "/dev"))(allow file-write* (subpath "` + tmp + `"))` + mark, safeshGuard},
		// The mark holds whatever the owner's folder list opens, the
		// mark's own folder included.
		{"safesh with a folder list that opens /private/var", `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "/private/var") (subpath "/private/var/db"))` + mark, safeshGuard},
		{"a safesh from before the mark", `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "/dev"))(allow file-write* (subpath "` + tmp + `"))`, otherSandbox},
		{"jevons scripts/sandbox.py", `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath "` + tmp + `"))(deny file-write-unlink ` + lit(tmp) + `)(deny appleevent-send)`, otherSandbox},
		{"codex workspace-write", denyDefault + `(allow file-write* (subpath "` + tmp + `"))`, otherSandbox},
		{"codex read-only", denyDefault, otherSandbox},
		{"a sandbox that denies only the network", "(version 1)(allow default)(deny network*)", noGuard},
		{"a sandbox that denies nothing", "(version 1)(allow default)", noGuard},
	} {
		cmd := exec.Command(os.Args[0])
		if c.profile != "" {
			cmd = exec.Command("/usr/bin/sandbox-exec", "-p", c.profile, os.Args[0])
		}
		cmd.Env = append(os.Environ(), guardStateEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s: asking the kernel: %v\n%s", c.name, err, out)
			continue
		}
		if got := strings.TrimSpace(string(out)); got != guardStateName(c.want) {
			t.Errorf("%s: cv takes it for %q, want %q", c.name, got, guardStateName(c.want))
		}
	}
}

// What cv does with the kernel's answer. Inside a sandbox that is not
// marked, it asks the installed guard shell whether it marks its guard
// at all: a safesh from before the mark looks like any other sandbox,
// and a job from under it must not run unguarded in silence.
func TestAnUnmarkedSandboxIsGuardedOnlyWhenTheGuardShellCannotMark(t *testing.T) {
	const shell = "/home/owner/.config/safesh/safesh"
	answer := func(shell, mark string, err error) func() (string, string, error) {
		return func() (string, string, error) { return shell, mark, err }
	}
	unasked := func() (string, string, error) {
		t.Error("the guard shell was asked although the kernel had answered")
		return "", "", nil
	}
	for _, c := range []struct {
		name    string
		state   guardState
		shell   func() (string, string, error)
		guarded bool
		says    string
	}{
		{"no sandbox", noGuard, unasked, false, ""},
		{"safesh's guard", safeshGuard, unasked, true, ""},
		{"another sandbox, no guard shell installed", otherSandbox, answer("", "", nil), false, ""},
		{"another sandbox, the guard shell marks its guard", otherSandbox, answer(shell, guardMarkPath, nil), false, ""},
		{"another sandbox, the guard shell is from before the mark", otherSandbox, answer(shell, "", errors.New("exit status 127")), true, shell},
		{"another sandbox, the guard shell names another mark", otherSandbox, answer(shell, "/private/var/db/.other", nil), true, shell},
		{"another sandbox, the guard shell answers nothing", otherSandbox, answer(shell, "", nil), true, shell},
	} {
		guarded, why := submitterGuarded(c.state, c.shell)
		if guarded != c.guarded {
			t.Errorf("%s: guarded = %v, want %v", c.name, guarded, c.guarded)
		}
		if (why != "") != (c.says != "") || !strings.Contains(why, c.says) {
			t.Errorf("%s: cv said %q, want it to name %q", c.name, why, c.says)
		}
	}
}

// The question itself, put to stand-ins for a safesh that knows the
// mark, one from before it, and none.
func TestTheGuardShellIsAskedForItsMark(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-ins are shell scripts")
	}
	dir := t.TempDir()
	t.Cleanup(func() { SetGuardShell("") })
	write := func(name, script string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}

	current := write("current", `[ "$1" = --guard-mark ] && [ "$PWD" = / ] && echo `+guardMarkPath+"\n")
	SetGuardShell(current)
	if shell, mark, err := guardShellMark(); shell != current || mark != guardMarkPath || err != nil {
		t.Errorf("a guard shell that marks its guard: got %q, %q, %v", shell, mark, err)
	}

	// A safesh from before the mark takes the word for a script to run.
	old := write("old", "echo \"safesh: open $1: no such file or directory\" >&2\nexit 127\n")
	SetGuardShell(old)
	if shell, mark, err := guardShellMark(); shell != old || mark != "" || err == nil {
		t.Errorf("a guard shell from before the mark: got %q, %q, %v", shell, mark, err)
	}

	SetGuardShell(filepath.Join(dir, "none"))
	if shell, _, err := guardShellMark(); shell != "" || err != nil {
		t.Errorf("no guard shell installed: got %q, %v", shell, err)
	}
}
