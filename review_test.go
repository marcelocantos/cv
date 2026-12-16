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

func TestDesignDockerExampleRebuildsWhenDockerfileChanges(t *testing.T) {
	example := fencedBlockContaining(t, "DESIGN.md", "docker inspect --format")
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "docker.log")
	script := "#!/bin/sh\nif [ \"$1\" = inspect ]; then echo id-1; exit 0; fi\necho build >> \"" + log + "\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("build", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("build/app", []byte("app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("Dockerfile", []byte("FROM one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	f, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	build := func() {
		t.Helper()
		vars := NewVars()
		state := loadState(t, "")
		graph, err := BuildGraph(f, vars, state, nil)
		if err != nil {
			t.Fatal(err)
		}
		exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
		if err := exec.Build("app.img"); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(""); err != nil {
			t.Fatal(err)
		}
	}
	build()
	if err := os.WriteFile("Dockerfile", []byte("FROM two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build()
	data, _ := os.ReadFile(log)
	n := strings.Count(string(data), "build")
	if n != 2 {
		t.Fatalf("docker build ran %d times, want 2 (the Dockerfile is a prerequisite of the DESIGN example)\nexample:\n%s", n, example)
	}
}

func fencedBlockContaining(t *testing.T, path, needle string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rest := string(data)
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			t.Fatalf("%s has no fenced block containing %q", path, needle)
		}
		rest = rest[start:]
		nl := strings.Index(rest, "\n")
		if nl < 0 {
			t.Fatal("unclosed fence")
		}
		body := rest[nl+1:]
		end := strings.Index(body, "\n```")
		if end < 0 {
			t.Fatal("unclosed fence")
		}
		block := body[:end+1]
		if strings.Contains(block, needle) {
			return block
		}
		rest = body[end+4:]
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
