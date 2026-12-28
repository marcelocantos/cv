// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"slices"
	"testing"
)

func TestSecretEnvEntry(t *testing.T) {
	secret := []string{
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
