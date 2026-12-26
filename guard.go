// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
)

// A guarded job is one submitted from inside a sandbox. cvd runs outside
// every sandbox, so without this a detached job would escape the guard
// its submitter works under: on 2026-12-24 a test binary three processes
// below a command removed the owner's home folder, and a gate handed to
// cvd runs exactly such binaries. A guarded job's commands (recipes,
// scans, fingerprints, checks and ad-hoc commands) are started through
// the guard shell instead of sh. The guard shell is safesh
// (github.com/marcelocantos/doit, docs/safesh.md): it interprets the
// command and starts each program under a kernel write guard built from
// the owner's folder list.
//
// The mark travels with the submission and is kept in the job record,
// so a resumed job is guarded too. The guard shell is never taken from
// the submission or its environment: the process that launches the job
// (cvd, or the submitter itself when no cvd is running) resolves it.
// A guarded job with no guard shell does not start.

// guardProtocol is reported by /health. A cvd without it drops the
// mark, so a client refuses to hand such a cvd a guarded job.
const guardProtocol = 1

// guardShellEnv hands a job's process the guard shell, set last by
// launchJobProcess so nothing in the submitted environment can stand in
// for it. EnterJob takes it out of the environment again.
const guardShellEnv = "CV_GUARD_SHELL"

// GuardedEnv, set to 1, asks for a guarded job from outside a sandbox.
// It can only add the guard; nothing in the environment removes it.
const GuardedEnv = "CV_GUARDED"

// guardShell is, in a job's process, the shell its commands run
// through. Empty means sh.
var guardShell string

// guardShellOverride replaces the default guard shell path in the
// process that launches jobs (cv -daemon -guard-shell, and tests).
var guardShellOverride string

// SetGuardShell names the guard shell this process launches guarded
// jobs with, in place of the default.
func SetGuardShell(path string) { guardShellOverride = path }

// SubmitterGuarded reports whether a job submitted by this process must
// run under the guard: the process is inside a sandbox, or asked.
func SubmitterGuarded() bool {
	return insideSandbox() || os.Getenv(GuardedEnv) == "1"
}

// guardShellPath returns the guard shell: the override, else
// ~/.config/safesh/safesh under the account's home folder as the user
// database gives it. $HOME is not asked; a submitter can set it. It is
// an error when no executable file is there.
func guardShellPath() (string, error) {
	path := guardShellOverride
	if path == "" {
		u, err := user.LookupId(strconv.Itoa(os.Getuid()))
		if err != nil || !filepath.IsAbs(u.HomeDir) {
			return "", fmt.Errorf("guarded job: no home folder for uid %d in the user database", os.Getuid())
		}
		path = filepath.Join(u.HomeDir, ".config", "safesh", "safesh")
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("this job was submitted from inside a sandbox, so its commands must run under the guard shell, and there is none at %s. "+
			"Nothing was started. Install safesh there (doit docs/safesh.md) or start cvd with -guard-shell PATH", path)
	}
	return path, nil
}

// shellCommand returns the command that runs script as sh -c would,
// with args as $0, $1 and so on: through the guard shell in a guarded
// job's process, through sh everywhere else.
func shellCommand(script string, args ...string) *exec.Cmd {
	return exec.Command(shellProgram(), append([]string{"-c", script}, args...)...)
}

func shellCommandContext(ctx context.Context, script string) *exec.Cmd {
	return exec.CommandContext(ctx, shellProgram(), "-c", script)
}

func shellProgram() string {
	if guardShell != "" {
		return guardShell
	}
	return "sh"
}

// argvCommand returns the command that runs argv as it is. In a guarded
// job's process the guard shell starts it, with the words kept apart.
func argvCommand(argv []string) *exec.Cmd {
	if guardShell != "" {
		return exec.Command(guardShell, append([]string{"-c", `"$@"`, "cv"}, argv...)...)
	}
	return exec.Command(argv[0], argv[1:]...)
}
