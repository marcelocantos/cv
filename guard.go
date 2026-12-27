// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A guarded job is one submitted from inside the guard shell's kernel
// guard. cvd runs outside every sandbox, so without this a detached job
// would escape the guard its submitter works under: on 2026-12-24 a test
// binary three processes below a command removed the owner's home
// folder, and a gate handed to cvd runs exactly such binaries.
//
// Only the guard shell's own sandbox marks a job (kernelGuardState). A
// command inside another sandbox (Jevons's scripts/sandbox.py, Codex's
// workspace-write and read-only modes, a sandbox that denies only the
// network) submits as it always did: those sandboxes have their own
// rules, the guard shell's folder list is not theirs, and their jobs
// were never the guard shell's to keep.
//
// A guarded job's commands (recipes, scans, fingerprints, checks and
// ad-hoc commands) are started through the guard shell instead of sh.
// The guard shell is safesh (github.com/marcelocantos/doit,
// docs/safesh.md): it interprets the command and starts each program
// under a kernel write guard built from the owner's folder list.
//
// The mark travels with the submission and is kept in the job record,
// so a resumed job is guarded too. A resume carries its requester's
// state as a submission does, and the mark only ever goes on: a job
// resumed from inside the guard is guarded from then on, and nothing
// takes the mark off. The guard shell is never taken from
// the submission or its environment: the process that launches the job
// (cvd, or the submitter itself when no cvd is running) resolves it.
// A guarded job with no guard shell does not start.

// guardProtocol is the version of what client and cvd say to each
// other about the guard. /health reports it, and every start and resume
// request carries it.
//
//   - A cvd that does not report this number would drop the mark, or
//     resume a job without asking who resumes it, so a client inside a
//     sandbox refuses to hand it a job.
//   - A request that does not carry this number comes from a cv that
//     does not say whether its caller is inside the guard, so cvd
//     refuses it: an old cv on PATH fails loudly instead of running its
//     job unguarded.
//
// 1 marked a submission. 2 also carries the requester's state on a
// resume, and is required on every request.
const guardProtocol = 2

// guardShellEnv hands a job's process the guard shell, set last by
// launchJobProcess so nothing in the submitted environment can stand in
// for it. EnterJob takes it out of the environment again.
const guardShellEnv = "CV_GUARD_SHELL"

// GuardedEnv, set to 1, asks for a guarded job from outside the guard.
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

// The two files cv tries to create, on macOS, to learn which sandbox, if
// any, this process is in. Both are in a folder only root can write, so
// nothing is created by trying, and the kernel's refusal says who
// refused: EPERM is a sandbox, EACCES is the folder's owner.
//
// safesh's profile denies creating the first and allows creating the
// second. The two rules follow its folder list and no later rule is
// about creating, so nothing the list opens changes either answer (doit
// internal/safesh/profile.go, GuardProbe and GuardMark). No other
// sandbox on a machine allows a write to the second: one that denies
// writes denies it with the rest. The guard shell names the second when
// asked (--guard-mark).
const (
	guardProbePath = "/private/var/db/.cv-sandbox-probe"
	guardMarkPath  = "/private/var/db/.safesh-guard"
)

// guardState is what the kernel says about the sandbox this process is
// in (kernelGuardState).
type guardState int

const (
	noGuard      guardState = iota // no sandbox that denies writes
	safeshGuard                    // the guard shell's own
	otherSandbox                   // a sandbox that is not the guard shell's
)

// SubmitterGuarded reports whether a job this process submits or
// resumes must run under the guard: the process is inside the guard
// shell's kernel guard, or asked.
func SubmitterGuarded() bool {
	return os.Getenv(GuardedEnv) == "1" || insideGuard()
}

// insideGuard asks once: the answer cannot change while a process lives.
var insideGuard = sync.OnceValue(func() bool {
	guarded, why := submitterGuarded(kernelGuardState(), guardShellMark)
	if why != "" {
		fmt.Fprintln(os.Stderr, "cv: "+why)
	}
	return guarded
})

// submitterGuarded decides from the kernel's answer. Inside another
// sandbox it asks one more question, of the guard shell installed here:
// does it mark its guard the way this cv looks for? One that does not
// (a safesh from before the mark) cannot be told from another sandbox,
// and then every sandbox counts as the guard, with why said: a job from
// under an old safesh must not run unguarded in silence.
func submitterGuarded(state guardState, shellMark func() (shell, mark string, err error)) (guarded bool, why string) {
	switch state {
	case safeshGuard:
		return true, ""
	case otherSandbox:
		shell, mark, err := shellMark()
		if shell == "" || err == nil && mark == guardMarkPath {
			return false, ""
		}
		return true, fmt.Sprintf("this command runs inside a sandbox, and the guard shell at %s does not say it marks its guard the way this cv looks for (asked with --guard-mark for %s: %s). "+
			"It is probably older than this cv, and then cv cannot tell its guard from another sandbox, so jobs submitted from inside any sandbox are guarded. Update safesh (doit docs/safesh.md)",
			shell, guardMarkPath, markAnswer(mark, err))
	}
	return false, ""
}

func markAnswer(mark string, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("it answered %q", mark)
}

// guardShellMark asks the guard shell installed here which file marks
// its guard. shell is "" when none is installed. It is asked from the
// root folder and with a time limit: a safesh from before the question
// takes it for a script to run, and there is none of that name there.
func guardShellMark() (shell, mark string, err error) {
	shell, err = guardShellPath()
	if err != nil {
		return "", "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "--guard-mark")
	cmd.Dir = "/"
	out, err := cmd.Output()
	return shell, strings.TrimSpace(string(out)), err
}

// errProtocol is cvd's answer to a request without the guard protocol.
func errProtocol(got int) string {
	return fmt.Sprintf("this cv and cvd do not agree on the guard (cv says protocol %d, cvd has %d), so cvd cannot tell whether the request came from inside the guard. "+
		"Nothing was started. Update cv, then restart cvd (svc restart cvd); `which -a cv` lists every cv on PATH, and each must be current", got, guardProtocol)
}

// errRunnerGuarded refuses a guarded job placed on a runner: the
// runner starts the job's commands on another machine, with sh, where
// this machine's guard shell and folder list do not exist.
var errRunnerGuarded = errors.New("this job was submitted from inside the guard, so its commands must run under the guard shell, and a runner (-on) cannot do that: it would run them on another machine with no guard. " +
	"Nothing was started. Run it here without -on, or submit it from outside the guard")

// jobIsGuarded reports whether job id's record says it is guarded. A
// record that cannot be read counts as guarded wherever a guard shell
// is installed: not knowing is no reason to run something unguarded.
func jobIsGuarded(id string) bool {
	if dir, err := jobDir(id); err == nil {
		var job Job
		if readJSONFile(filepath.Join(dir, "job.json"), &job) == nil {
			return job.Guarded
		}
	}
	_, err := guardShellPath()
	return err == nil
}

// commandForJob returns the command that runs argv on behalf of job
// id, from whichever process does it (the job itself, cvd, a waiter):
// through the guard shell when the job is guarded. The end-of-job
// notice is such a command, and its program (the t3 client) is a path
// the submitter gave.
func commandForJob(ctx context.Context, id string, argv []string) (*exec.Cmd, error) {
	shell := guardShell
	if shell == "" && id != "" && jobIsGuarded(id) {
		var err error
		if shell, err = guardShellPath(); err != nil {
			return nil, err
		}
	}
	if shell != "" {
		return exec.CommandContext(ctx, shell, append([]string{"-c", `"$@"`, "cv"}, argv...)...), nil
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...), nil
}

// The job's supervisor is this program, started by cvd outside every
// sandbox. In a guarded job it must not do with its own hands what the
// guard would refuse the job's commands: the paths it acts on (targets,
// their folders, depfiles) are the cvfile's text, and the programs it
// looks up (git) are found on the submitted PATH. So in a guarded job:
//
//   - removing a target or a depfile, and making a target's folder, go
//     through the guard shell, as the commands rm and mkdir;
//   - git is started through the guard shell;
//   - its own state folder (.cv) is written only after the guard shell
//     has said a command could write there (ownFolder);
//   - a runner leg is refused.
//
// Outside a guarded job each is the plain call it always was.

// removeOutputs removes the files (or empty folders) at paths. In a
// guarded job the guard shell does it, and what it refuses stays, with
// a line in the job's log saying so.
func removeOutputs(paths ...string) {
	if guardShell == "" {
		for _, p := range paths {
			os.Remove(p)
		}
		return
	}
	var there []string
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			there = append(there, p)
		}
	}
	if len(there) == 0 {
		return
	}
	const script = `for p; do if [ -d "$p" ] && [ ! -L "$p" ]; then /bin/rmdir -- "$p"; else /bin/rm -f -- "$p"; fi; done`
	out, err := exec.Command(guardShell, append([]string{"-c", script, "cv"}, there...)...).CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cv: guarded job: could not remove %s (%v); left in place\n%s", strings.Join(there, ", "), err, out)
	}
}

// makeDir makes the folder dir and those above it. In a guarded job
// the guard shell does it, when the folder is not already there.
func makeDir(dir string) error {
	if guardShell == "" {
		return os.MkdirAll(dir, 0o755)
	}
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	out, err := exec.Command(guardShell, "-c", `/bin/mkdir -p -- "$1"`, "cv", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("guarded job: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ownFolders remembers, by path, the folders the guard shell has said
// a command could write, each as it was then.
var ownFolders sync.Map

// ownFolder is called before the supervisor writes a file of its own
// into dir (.cv). In a guarded job it asks the guard shell whether a
// command could write there, where the path leads, and refuses to write
// otherwise. The answer is kept for the folder that was judged, so a
// folder put in its place later is asked about again.
func ownFolder(dir string) error {
	if guardShell == "" {
		return nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	now, err := os.Stat(abs)
	there := err == nil && now.IsDir()
	if judged, ok := ownFolders.Load(abs); ok && there && os.SameFile(judged.(os.FileInfo), now) {
		return nil
	}
	out, err := exec.Command(guardShell, "--may-write", abs).CombinedOutput()
	if err != nil {
		return fmt.Errorf("guarded job: the guard does not let cv write %s (%v)\n%s", abs, err, strings.TrimSpace(string(out)))
	}
	if there {
		ownFolders.Store(abs, now)
	}
	return nil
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
		return "", fmt.Errorf("this job was submitted from inside the guard, so its commands must run under the guard shell, and there is none at %s. "+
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
