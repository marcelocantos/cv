// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Canaries for round 2 of the guard's security review (27 December
// 2026), for what only this package can reach. Each failed on 38d9b1c.

// standInGuard makes a stand-in guard shell that records each script it
// is handed and runs it under sh, and makes this process a guarded
// job's for the length of the test.
func standInGuard(t *testing.T) (shell, record string) {
	t.Helper()
	dir := t.TempDir()
	shell, record = filepath.Join(dir, "guard-shell"), filepath.Join(dir, "record")
	script := "#!/bin/sh\nif [ \"$1\" = --may-write ]; then printf 'may-write: %s\\n' \"$2\" >> '" + record + "'; " +
		"case \"$2\" in */refused/*) echo 'stand-in guard: REFUSED' >&2; exit 126;; esac; exit 0; fi\n" +
		"shift; printf 'guarded: %s\\n' \"$*\" >> '" + record + "'\nexec /bin/sh -c \"$@\"\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shell, record
}

func asGuardedJob(t *testing.T, shell string) {
	t.Helper()
	guardShell = shell
	t.Cleanup(func() { guardShell = "" })
}

func recorded(record string) string {
	data, _ := os.ReadFile(record)
	return string(data)
}

// Finding 3: git is found on the submitted PATH, so in a guarded job it
// is started through the guard shell. On 38d9b1c both ran git direct.
func TestAGuardedJobStartsGitThroughTheGuardShell(t *testing.T) {
	shell, record := standInGuard(t)
	asGuardedJob(t, shell)
	dir := t.TempDir()
	// Not a repository: git fails, which is beside the point. What was
	// started, and by whom, is the record.
	baselineGit(filepath.Join(dir, "cvfile.baseline.json"), "rev-parse", "HEAD")
	if !strings.Contains(recorded(record), "git -C "+dir) {
		t.Errorf("the baseline's git did not go through the guard shell:\n%s", recorded(record))
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	before := recorded(record)
	gitOutput(context.Background(), root, "rev-parse", "HEAD")
	if got := strings.TrimPrefix(recorded(record), before); !strings.Contains(got, `exec git "$@"`) {
		t.Errorf("the snapshot's git did not go through the guard shell:\n%s", got)
	}
}

// Finding 3: the supervisor's own state folder is written only where
// the guard would let a command write. On 38d9b1c nothing was asked.
func TestAGuardedJobAsksBeforeWritingItsStateFolder(t *testing.T) {
	shell, record := standInGuard(t)
	asGuardedJob(t, shell)
	allowed := filepath.Join(t.TempDir(), "project")
	refused := filepath.Join(t.TempDir(), "refused", "project")
	for _, dir := range []string{allowed, refused} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(allowed)
	state := &BuildState{Targets: map[string]*TargetState{}}
	if err := state.Save(""); err != nil {
		t.Fatalf("saving state where the guard allows: %v", err)
	}
	if !strings.Contains(recorded(record), "may-write: ") || !strings.Contains(recorded(record), filepath.Join("project", stateDir)) {
		t.Errorf("the guard was not asked about the state folder:\n%s", recorded(record))
	}
	// Asked once for the folder that was judged, not on every save.
	asked := strings.Count(recorded(record), "may-write: ")
	if err := state.Save(""); err != nil || strings.Count(recorded(record), "may-write: ") != asked+1 {
		// The first save judged a folder that did not exist yet, so the
		// second asks once more, about the folder now there.
		t.Errorf("second save: %v; asked %d times after %d", err, strings.Count(recorded(record), "may-write: "), asked)
	}
	asked = strings.Count(recorded(record), "may-write: ")
	if err := state.Save(""); err != nil || strings.Count(recorded(record), "may-write: ") != asked {
		t.Errorf("third save: %v; the guard was asked again about a folder it had judged", err)
	}

	t.Chdir(refused)
	err := state.Save("")
	if err == nil || !strings.Contains(err.Error(), "REFUSED") {
		t.Errorf("saving state where the guard refuses: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(refused, stateDir)); statErr == nil {
		t.Error("the state folder was made where the guard refused the write")
	}
}

// Finding 3: a runner cannot guard a job, at any of the three places
// one could reach it. On 38d9b1c none refused.
func TestGuardedJobsNeverReachARunner(t *testing.T) {
	shell, _ := standInGuard(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	SetGuardShell(shell)
	t.Cleanup(func() { SetGuardShell("") })
	_, _, _, err := startJobProcess(&StartJobArgs{Exe: "/nonexistent/cv", Runner: "elsewhere", Dir: t.TempDir(), Args: []string{"build"}, Guarded: true})
	if !errors.Is(err, errRunnerGuarded) {
		t.Errorf("starting a guarded job on a runner: %v", err)
	}
	if jobs, _ := ListJobs(); len(jobs) != 0 {
		t.Errorf("a job was recorded: %v", jobs)
	}
	// A job recorded for a runner and made guarded afterwards (a resume
	// from inside a sandbox) is not launched either.
	_, _, err = launchJobProcess("/nonexistent/cv", t.TempDir(), &Job{ID: "1", Runner: "elsewhere", Guarded: true}, 1)
	if !errors.Is(err, errRunnerGuarded) {
		t.Errorf("launching a guarded runner job: %v", err)
	}
	asGuardedJob(t, shell)
	if _, err := RunRunnerLeg("elsewhere", t.TempDir(), nil, nil); !errors.Is(err, errRunnerGuarded) {
		t.Errorf("a guarded job's runner leg: %v", err)
	}
}

// The class finding 3 belongs to: a program started on a guarded job's
// behalf, by whoever starts it. The end-of-job notice runs the t3
// client at a path the submitter gave, from cvd or a waiter as well as
// from the job. On 38d9b1c it was started direct.
func TestAGuardedJobsNoticeIsSentThroughTheGuardShell(t *testing.T) {
	shell, record := standInGuard(t)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	SetGuardShell(shell)
	t.Cleanup(func() { SetGuardShell("") })
	client := filepath.Join(t.TempDir(), "t3-stand-in")
	sent := client + ".sent"
	if err := os.WriteFile(client, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+sent+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for id, guarded := range map[string]bool{"1": true, "2": false} {
		dir := filepath.Join(state, "jobs", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: id, Guarded: guarded}); err != nil {
			t.Fatal(err)
		}
	}
	// This process is cvd's stand-in: not a guarded job itself.
	if _, err := sendT3Text("2", client, "thread-2", "plain"); err != nil {
		t.Fatal(err)
	}
	if recorded(record) != "" {
		t.Errorf("the notice of a job that is not guarded went through the guard shell:\n%s", recorded(record))
	}
	if _, err := sendT3Text("1", client, "thread-1", "from a guarded job"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recorded(record), client) {
		t.Errorf("the guarded job's notice did not go through the guard shell:\n%s", recorded(record))
	}
	if data, _ := os.ReadFile(sent); string(data) != "thread send thread-2 plain\nthread send thread-1 from a guarded job\n" {
		t.Errorf("the notices sent were %q", data)
	}
	// A job whose record is gone is not known to be unguarded.
	before := recorded(record)
	if _, err := sendT3Text("3", client, "thread-3", "no record"); err != nil {
		t.Fatal(err)
	}
	if recorded(record) == before {
		t.Error("the notice of a job with no record was sent outside the guard shell")
	}
}
