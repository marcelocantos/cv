// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review of engine-faults ca4ac7c. Each test failed on that commit.

func TestGeneratedPatternPrerequisiteKeepsItsRecipe(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.WriteFile("foo.c", []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("foo.seed", []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bar.c", []byte("bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bar.hin", []byte("header\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
{name}.out: {name}.gen
    cp $input $target

{name}.out: {name}.c

{name}.gen: {name}.seed
    cp $input $target

{name}.o: {name}.c
    cp $input $target

{name}.o: {name}.h

{name}.h: {name}.hin
    cp $input $target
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
	if err := exec.Build("foo.out"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("foo.out")
	if err != nil {
		t.Fatalf("foo.out was not built (exit was success): %v", err)
	}
	if string(got) != "seed\n" {
		t.Fatalf("foo.out = %q, want the generated gen file", got)
	}
	gen, err := os.ReadFile("foo.gen")
	if err != nil || string(gen) != "seed\n" {
		t.Fatalf("foo.gen = %q, %v", gen, err)
	}

	if err := exec.Build("bar.o"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("bar.h"); err != nil {
		t.Fatalf("generated header disappeared from the graph: %v", err)
	}
	rule, err := graph.Resolve("bar.o")
	if err != nil {
		t.Fatal(err)
	}
	if !containsStr(rule.prereqs, "bar.h") {
		t.Fatalf("prereqs = %#v, want the generated header merged in", rule.prereqs)
	}
	_ = filepath.Separator
}

func TestCaptureCannotTakeAnAutomaticName(t *testing.T) {
	for _, name := range automaticVars {
		cvfile := "{" + name + "}.copy: {" + name + "}.src\n    cp \"$input\" \"$target\"\n"
		_, err := Parse(strings.NewReader(cvfile))
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), ".copy") {
			t.Errorf("capture %q: error = %v, want one that names the capture and the rule", name, err)
		}
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
