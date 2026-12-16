// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 🎯T47: a corrupt build database is an error. cv leaves the file where
// it is instead of continuing as if nothing had been built.

func TestCorruptStateFileIsRefused(t *testing.T) {
	dir := project(t, `
file.txt:
    echo hello > $target
`)
	if out, err := runCV(dir).CombinedOutput(); err != nil {
		t.Fatalf("first build: %v\n%s", err, out)
	}
	statePath := filepath.Join(dir, ".cv", "state.json")
	const corrupt = "not json{\n"
	if err := os.WriteFile(statePath, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCV(dir).CombinedOutput()
	if err == nil {
		t.Fatalf("corrupt state was accepted:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(string(out)), "corrupt") {
		t.Fatalf("output = %q, want a clear corrupt-state message", out)
	}
	got, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file is gone: %v", err)
	}
	if string(got) != corrupt {
		t.Fatalf("state file = %q, cv rewrote or deleted the corrupt database", got)
	}
}
