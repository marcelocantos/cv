// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/marcelocantos/cv"
)

// Canaries: values no real credential has, in the shapes cv must withhold.
const (
	canaryToken = "canary-token-3f9a1c77e2"
	canaryURL   = "postgres://app:canary-pass-58d1@db.invalid:5432/app"
	canaryPass  = "canary-pass-58d1"
)

// secretProject is a project whose one job writes what it sees of three
// variables into seen.txt, then ends: with exit 0 if the file "go" is
// there, and 1 if not. The values are never on a recipe line, so cv's
// echo of the recipe cannot put them in the log.
func secretProject(t *testing.T) string {
	t.Helper()
	dir := project(t, `
!use:
    sh ./probe.sh
`)
	probe := `printf '%s|%s|%s\n' "$DEPLOY_TOKEN" "$DB_URL" "$PLAIN_SETTING" >> seen.txt
while test -f hold; do sleep 0.05; done
test -f go
`
	if err := os.WriteFile(filepath.Join(dir, "probe.sh"), []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// plainCV is runCV without the secrets of whoever runs the suite, so that
// a test's job has the secrets the test gives it and no others.
func plainCV(dir string, args ...string) *exec.Cmd {
	cmd := runCV(dir, args...)
	secret := cv.SecretEnv(cmd.Env)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return slices.Contains(secret, kv) })
	return cmd
}

func withSecrets(cmd *exec.Cmd) []string {
	return append(cmd.Environ(), "DEPLOY_TOKEN="+canaryToken, "DB_URL="+canaryURL, "PLAIN_SETTING=visible")
}

// filesHolding returns the files under root that contain any of the
// canaries.
func filesHolding(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // a file gone while walking held nothing
		}
		data, _ := os.ReadFile(path)
		if bytes.Contains(data, []byte(canaryToken)) || bytes.Contains(data, []byte(canaryPass)) {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func seen(t *testing.T, dir string) []string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(dir, "seen.txt"))
	return strings.Fields(string(data))
}

func jobRecord(t *testing.T, dir, id string) (env, withheld []string) {
	t.Helper()
	var rec struct {
		Env      []string `json:"env"`
		Withheld []string `json:"env_withheld"`
	}
	data, err := os.ReadFile(filepath.Join(dir, ".registry", "jobs", id, "job.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return rec.Env, rec.Withheld
}

// A job's record is kept and backed up. It holds the job's environment
// without its secrets: the job runs with them, the record names them, and
// once the job has ended nothing cv keeps holds their values.
func TestAJobRecordHoldsNoSecretValues(t *testing.T) {
	t.Parallel()
	dir := secretProject(t)
	os.WriteFile(filepath.Join(dir, "hold"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)

	submit := plainCV(dir, "-d", "use")
	submit.Env = withSecrets(submit)
	out, err := submit.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })

	want := canaryToken + "|" + canaryURL + "|visible"
	waitFor(t, "the job to read its environment", func() bool { return len(seen(t, dir)) == 1 })
	if got := seen(t, dir); got[0] != want {
		t.Fatalf("the job did not run with the environment it was submitted from")
	}
	// While it runs, the registry of jobs (what -status, the job page and
	// backups read) has no secret value in it.
	if found := filesHolding(t, filepath.Join(dir, ".registry", "jobs")); len(found) > 0 {
		t.Errorf("secret values are stored in %v", found)
	}
	env, withheld := jobRecord(t, dir, id)
	if !slices.Contains(env, "PLAIN_SETTING=visible") {
		t.Errorf("the record lost a variable that is no secret")
	}
	if !slices.Equal(withheld, []string{"DB_URL", "DEPLOY_TOKEN"}) {
		t.Errorf("the record names %v as withheld, want DB_URL and DEPLOY_TOKEN", withheld)
	}

	os.Remove(filepath.Join(dir, "hold"))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("job exited %d\n%s", code, jobLog(t, dir, id))
	}
	// Ended: the values are nowhere in cv's state, the log included.
	if found := filesHolding(t, filepath.Join(dir, ".registry")); len(found) > 0 {
		t.Errorf("after the job ended, secret values are still stored in %v", found)
	}
}

// A job cut short by a crash or a restart is resumed with the secrets it
// was submitted with, though whoever resumes it has none of them.
func TestAnInterruptedJobResumesWithItsSecrets(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	dir := secretProject(t)
	os.WriteFile(filepath.Join(dir, "hold"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)

	submit := plainCV(dir, "-d", "use")
	submit.Env = withSecrets(submit)
	out, err := submit.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })
	waitFor(t, "the job to read its environment", func() bool { return len(seen(t, dir)) == 1 })

	syscall.Kill(-jobPID(t, dir, id), syscall.SIGKILL)
	waitForWithin(t, leaseTerm+testWaitLimit, "the job to be seen as interrupted", func() bool { return jobState(t, dir, id) == "interrupted" })
	os.Remove(filepath.Join(dir, "hold"))
	if out, err := plainCV(dir, "-resume").CombinedOutput(); err != nil {
		t.Fatalf("cv -resume: %v\n%s", err, out)
	}
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("resumed job exited %d\n%s", code, jobLog(t, dir, id))
	}
	want := canaryToken + "|" + canaryURL + "|visible"
	if got := seen(t, dir); len(got) != 2 || got[1] != want {
		t.Errorf("the resumed job ran %d times, the last without the environment it was submitted from", len(got))
	}
	if found := filesHolding(t, filepath.Join(dir, ".registry")); len(found) > 0 {
		t.Errorf("after the job ended, secret values are still stored in %v", found)
	}
}

// A job that has ended has lost its secrets. Started again, it says in its
// log which variables it runs without, by name; resumed from a shell that
// has them, it runs with them.
func TestAnEndedJobIsResumedWithTheResumersSecrets(t *testing.T) {
	t.Parallel()
	dir := secretProject(t)

	submit := plainCV(dir, "-d", "use")
	submit.Env = withSecrets(submit)
	out, err := submit.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })
	if code := waitJob(t, dir, id); code == 0 {
		t.Fatalf("the job passed without its go file")
	}

	if out, err := plainCV(dir, "-resume", id).CombinedOutput(); err != nil {
		t.Fatalf("cv -resume: %v\n%s", err, out)
	}
	waitJob(t, dir, id)
	if got := seen(t, dir); len(got) != 2 || got[1] != "||visible" {
		t.Fatalf("resumed with no secrets on offer, the job ran %d times and its last run did not see just the plain variable", len(got))
	}
	log := jobLog(t, dir, id)
	if !strings.Contains(log, "runs without these environment variables: DB_URL, DEPLOY_TOKEN.") {
		t.Errorf("the log does not name the variables the job ran without:\n%s", log)
	}

	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	resume := plainCV(dir, "-resume", id)
	resume.Env = withSecrets(resume)
	if out, err := resume.CombinedOutput(); err != nil {
		t.Fatalf("cv -resume: %v\n%s", err, out)
	}
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("resumed job exited %d\n%s", code, jobLog(t, dir, id))
	}
	want := canaryToken + "|" + canaryURL + "|visible"
	if got := seen(t, dir); len(got) != 3 || got[2] != want {
		t.Errorf("resumed from a shell that has the secrets, the job did not run with them")
	}
	if found := filesHolding(t, filepath.Join(dir, ".registry")); len(found) > 0 {
		t.Errorf("after the job ended, secret values are still stored in %v", found)
	}
}

func TestRedactJobFieldsAndLog(t *testing.T) {
	dir := secretProject(t)
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := plainCV(dir, "-d", "use").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(out))
	if waitJob(t, dir, id) != 0 {
		t.Fatal("job failed")
	}
	root := filepath.Join(dir, ".registry", "jobs", id)
	record := filepath.Join(root, "job.json")
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var job cv.Job
	if err := json.Unmarshal(data, &job); err != nil {
		t.Fatal(err)
	}
	job.Env = append(job.Env, "API_TOKEN="+canaryToken, "API_KEY=id", "SORT_KEY=name")
	plainArgs := []string{"--plain=value", "--key=2", "--max-tokens=4096", "--auth=none", "--pass-through=all", "--auth=off"}
	job.Args = append(slices.Clone(plainArgs), "--spring.datasource.password=canary-arg with spaces", "--password=2", "--key=123456789012")
	job.About = "run API_TOKEN=canary-about"
	job.Label = "DB_PWD=canary-label"
	job.Meta = map[string]string{"password": "canary-meta", "debug": "visible"}
	data, err = json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, data, 0600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "log")
	const ordinaryLog = "step 2 of 12: id and name; limit 4096; call with none\n"
	if err := os.WriteFile(log, []byte(ordinaryLog+"before "+canaryToken+" canary-arg with spaces 123456789012 after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := plainCV(dir, "-redact-jobs").Run(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(got, []byte("canary-")) || bytes.Contains(got, []byte("with spaces")) || !bytes.Contains(got, []byte("--plain=value")) || !bytes.Contains(got, []byte("visible")) {
			t.Error("record contains a secret or lost plain text")
		}
		var clean cv.Job
		if err := json.Unmarshal(got, &clean); err != nil {
			t.Fatal(err)
		}
		wantArgs := append(slices.Clone(plainArgs), "--spring.datasource.password=<withheld>", "--password=<withheld>", "--key=<withheld>")
		if !slices.Equal(clean.Args, wantArgs) || !slices.Contains(clean.Env, "SORT_KEY=name") || slices.Contains(clean.Env, "API_KEY=id") {
			t.Errorf("redacted arguments or environment settings incorrectly: arguments %q, env_withheld %q", clean.Args, clean.Withheld)
		}
		got, err = os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if want := ordinaryLog + "before <withheld> <withheld> <withheld> after\n"; string(got) != want {
			t.Errorf("log = %q, want %q", got, want)
		}
	}
}

// -redact-jobs takes the secrets out of a record written before cv
// withheld them, and changes nothing else in it.
func TestRedactJobsCleansAnOldRecord(t *testing.T) {
	t.Parallel()
	dir := secretProject(t)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	submit := plainCV(dir, "-d", "use")
	out, err := submit.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("job exited %d", code)
	}

	// The record as an older cv wrote it: every variable in "env".
	path := filepath.Join(dir, ".registry", "jobs", id, "job.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.Replace(data, []byte(`"env": [`), []byte(`"env": [`+"\n    "+`"DEPLOY_TOKEN=`+canaryToken+`",`+"\n    "+`"DB_URL=`+canaryURL+`",`), 1)
	old = bytes.Replace(old, []byte(`"created":`), []byte(`"from_a_newer_cv": {"kept": [1, 2]},`+"\n  "+`"created":`), 1)
	if bytes.Equal(old, data) || !json.Valid(old) {
		t.Fatalf("could not build an old record from:\n%s", data)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err = runCV(dir, "-redact-jobs").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -redact-jobs: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "took 2 secret values out of 1 job records") {
		t.Errorf("cv -redact-jobs reported: %s", out)
	}
	if found := filesHolding(t, filepath.Join(dir, ".registry")); len(found) > 0 {
		t.Errorf("secret values are still stored in %v", found)
	}
	got, _ := os.ReadFile(path)
	want := bytes.Replace(data, []byte(`"created":`), []byte(`"from_a_newer_cv": {"kept": [1, 2]},`+"\n  "+`"created":`), 1)
	want = bytes.Replace(want, []byte("\n  ],\n  \"from_a_newer_cv\""), []byte("\n  ],\n  \"env_withheld\": [\n    \"DB_URL\",\n    \"DEPLOY_TOKEN\"\n  ],\n  \"from_a_newer_cv\""), 1)
	if !bytes.Equal(got, want) {
		t.Errorf("the redacted record is not the old one less its secrets:\n%s\nwant:\n%s", got, want)
	}
	if _, withheld := jobRecord(t, dir, id); !slices.Equal(withheld, []string{"DB_URL", "DEPLOY_TOKEN"}) {
		t.Errorf("the record names %v as withheld", withheld)
	}
	if got := jobState(t, dir, id); got != "done" {
		t.Errorf("the job is %s after its record was redacted, want done", got)
	}
}
