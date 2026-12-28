// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestJobSecretRoots(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)
	for _, override := range []string{"", t.TempDir()} {
		t.Setenv("CV_STATE_HOME", override)
		home, err := JobsHome()
		if err != nil {
			t.Fatal(err)
		}
		path, err := jobSecretsPath("42")
		if err != nil {
			t.Fatal(err)
		}
		if path != filepath.Join(filepath.Dir(home), "job-secrets", "42.json") {
			t.Error("secret storage did not follow the job registry")
		}
	}
}

func TestWaitingRecordAndLegacyLaunch(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	const entry = "DEPLOY_TOKEN=canary-wait"
	exe := buildCV(t)
	dieAfterClaiming(t, &StartJobArgs{Exe: exe, Dir: t.TempDir(), Args: []string{"--", "true"}, Env: []string{"PATH=/usr/bin:/bin", entry}, Submission: NewSubmissionKey()})
	st := onlyJob(t)
	if launchesOf(t, st.ID) != 0 {
		t.Fatal("job already launched")
	}
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(home, st.ID, "job.json")
	check := func(phase string) {
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("canary-wait")) || !bytes.Contains(data, []byte("DEPLOY_TOKEN")) {
			t.Errorf("%s: expected only the withheld name", phase)
		}
	}
	check("waiting")
	// An older submitter kept the value in the record. Launch must
	// independently withhold it before writing the first attempt.
	removeJobSecrets(st.ID)
	job := st.Job
	job.Withheld = nil
	job.Env = []string{"PATH=/usr/bin:/bin", entry}
	if err := writeJSONFile(record, &job); err != nil {
		t.Fatal(err)
	}
	if got, err := WaitJob(exe, st.ID); err != nil || got.State != JobDone {
		t.Fatalf("launch failed: %v", err)
	}
	check("launched")
}

func TestSecretEnvEntry(t *testing.T) {
	secret := []string{
		"DB_PWD=canary", "FASTLANE_SESSION=canary", "UNITY_SERIAL=canary",
		"SENTRY_DSN=canary", "CI_WEBHOOK_URL=https://example.invalid/path",
		"HOOK=https://hooks.slack.com/services/canary",
		"URL=https://discord.com/api/webhooks/123/canary",
		"CONN=AccountName=demo;AccountKey=canary",
		"BUS=Endpoint=demo;SharedAccessKey=canary",
		"DEPLOY_TOKEN=canary-1",
		"USYM_UPLOAD_AUTH_TOKEN=canary-2",
		"SPRING_DATASOURCE_PASSWORD=canary-3",
		"POSTGRES_PASS=canary-4",
		"T3_ACP_MCP_AUTHORIZATION=canary-5",
		"ANTIGRAVITY_CSRF_TOKEN=canary-6",
		"MY_API_KEY=canary-7",
		"apiKey=canary-8",
		"CV_WEBHOOK_TOKEN=canary-9",
		// By value, whatever the name.
		"POSTGRES_URL=postgres://app:canary-10@db.invalid/app",
		"SPRING_DATASOURCE_URL=jdbc:postgresql://db.invalid/app?user=app&password=canary-11",
		"MAKEFLAGS= -- USYM_UPLOAD_AUTH_TOKEN=canary-12 VERSION=3",
		"JAVA_TOOL_OPTIONS=-Xmx1g -Dstore.password=canary-13",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: bearer canary-14-canary",
		"SOMETHING=ghp_canary0canary0canary0canary0",
		"PEM=-----BEGIN RSA PRIVATE KEY-----",
	}
	plain := []string{
		"PATH=/usr/bin:/bin",
		"PWD=/tmp/x",
		"OLDPWD=/tmp",
		"SSH_AUTH_SOCK=/private/tmp/agent.1",
		"T3CODE_THREAD_ID=mcp:task-0123456789abcdef0123",
		"CLAUDE_CODE_SESSION_ID=0123",
		"CV_JOB_TOKEN=0123",
		"CV_SUBMIT_PGID=123",
		"GIT_CONFIG_KEY_0=http.extraheader",
		"GIT_CONFIG_COUNT=1",
		"KEYBOARD_LAYOUT=us",
		"JEVONS_KEYCHAIN_TESTS=on",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"EMPTY_TOKEN=",
		"POSTGRES_USER=app",
		"SPYDER_DAEMON_URL=http://127.0.0.1:3030",
		"MAKEFLAGS= -- VERSION=3",
		"NOEQUALS",
	}
	for _, kv := range secret {
		if !secretEnvEntry(kv) {
			t.Errorf("%s would be kept in a job record", kv)
		}
	}
	for _, kv := range plain {
		if secretEnvEntry(kv) {
			t.Errorf("%s would be withheld from a job record", kv)
		}
	}
}

// A record that already names withheld variables, and still holds a
// secret (a resume by an older cv wrote one back): the names are merged,
// and the rest of the record is untouched.
func TestRedactJobRecordMergesWithheldNames(t *testing.T) {
	old := `{
  "id": "7",
  "env": [
    "A=1",
    "B_TOKEN=canary-b",
    "C=3"
  ],
  "env_withheld": [
    "Z_PASSWORD"
  ],
  "unknown":   {"x": [ 1,2 ]},
  "attempts": 2
}`
	want := `{
  "id": "7",
  "env": [
    "A=1",
    "C=3"
  ],
  "env_withheld": [
    "B_TOKEN",
    "Z_PASSWORD"
  ],
  "unknown":   {"x": [ 1,2 ]},
  "attempts": 2
}`
	got, secret, err := redactJobRecord([]byte(old))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("redacted record:\n%s\nwant:\n%s", got, want)
	}
	if !slices.Equal(secret, []string{"B_TOKEN=canary-b"}) {
		t.Errorf("took out %d entries, want the one secret", len(secret))
	}
	again, secret, err := redactJobRecord(got)
	if err != nil || len(secret) != 0 || string(again) != want {
		t.Errorf("a clean record was changed: %v", err)
	}
}

func TestAssignmentBeforeLaunch(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	const arg = "--spring.datasource.password=canary-command"
	dieAfterClaiming(t, &StartJobArgs{Dir: t.TempDir(), Args: []string{"--", "true", arg}, Label: "DB_PWD=canary-label", About: "config FASTLANE_SESSION=canary-session", Meta: map[string]string{"token": "canary-meta"}, Submission: NewSubmissionKey()})
	st := onlyJob(t)
	dir, err := jobDir(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "job.json"))
	if err != nil || bytes.Contains(data, []byte("canary-")) {
		t.Fatal("unlaunched record leaked an assignment or was unreadable")
	}
	if _, _, err := jobLaunchEnv(&st.Job, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(st.secretArgs, arg) {
		t.Fatal("lost argument on launch")
	}
	removeJobSecrets(st.ID)
	st = onlyJob(t)
	if _, _, err := jobLaunchEnv(&st.Job, nil); err == nil {
		t.Fatal("would launch a redaction marker")
	}
}
