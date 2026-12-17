// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These builds write recipe banners as well as warnings. A pipe read only
// after Build returns can fill up and block the build itself.
func captureBuildStderr(t *testing.T, build func() error) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	w, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() {
		os.Stderr = old
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := build(); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// 🎯T46: an undefined recipe variable is reported, a path with a space is
// one path, and a function call with spaces is one prerequisite.

func TestUndefinedRecipeVariableWarns(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	cvfile := `
empty =
!show:
    printf '%s\n' "$$" > dollars
    printf '%s\n' "$missing" >> dollars
    printf '%s\n' "$empty" >> dollars
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	msg := captureBuildStderr(t, func() error { return exec.Build("show") })

	got, err := os.ReadFile(filepath.Join(dir, "dollars"))
	if err != nil {
		t.Fatal(err)
	}
	// $$ is one dollar. An undefined variable expands empty, and so does
	// a variable that was set to nothing; only the undefined one is reported.
	if string(got) != "$\n\n\n" {
		t.Fatalf("recipe output = %q, want %q", got, "$\n\n\n")
	}
	if !strings.Contains(msg, "missing") || !strings.Contains(strings.ToLower(msg), "undefined") {
		t.Fatalf("stderr = %q, want a warning that $missing is undefined", msg)
	}
	if strings.Contains(msg, "empty") {
		t.Fatalf("stderr = %q, a defined empty variable is not undefined", msg)
	}
}

func TestPathWithSpaceIsOneTargetAndPrerequisite(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.Mkdir("in", 0o755); err != nil {
		t.Fatal(err)
	}
	// Order-only prerequisites are built first. The directory has to exist
	// already; the recipe's mkdir is for the copy, not for satisfying it.
	if err := os.Mkdir("order dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "in", "my file"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
"out/my file": "in/my file" | "order dir"
    mkdir -p "out" "order dir"
    cp "$input" "$target"
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	rule := f.Stmts[0].(Rule)
	if len(rule.Targets) != 1 || rule.Targets[0] != "out/my file" {
		t.Fatalf("targets = %#v, want one path %q", rule.Targets, "out/my file")
	}
	if len(rule.Prereqs) != 1 || rule.Prereqs[0] != "in/my file" {
		t.Fatalf("prereqs = %#v, want one path %q", rule.Prereqs, "in/my file")
	}
	if len(rule.OrderOnlyPrereqs) != 1 || rule.OrderOnlyPrereqs[0] != "order dir" {
		t.Fatalf("order-only = %#v, want one path %q", rule.OrderOnlyPrereqs, "order dir")
	}

	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build("out/my file"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out", "my file"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello\n" {
		t.Fatalf("copied %q, want hello", got)
	}
}

func TestFunctionCallWithSpacesIsOnePrerequisite(t *testing.T) {
	cvfile := `
srcs = a.c b.c
app: $[patsubst %.c, %.o, $srcs] extra.o
    echo $inputs
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	rule := f.Stmts[1].(Rule)
	if len(rule.Prereqs) != 2 {
		t.Fatalf("parsed prereqs = %#v, want the function call and extra.o", rule.Prereqs)
	}

	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := graph.Resolve("app")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.o", "b.o", "extra.o"}
	if strings.Join(resolved.prereqs, " ") != strings.Join(want, " ") {
		t.Fatalf("prereqs = %#v, want %v", resolved.prereqs, want)
	}
}
