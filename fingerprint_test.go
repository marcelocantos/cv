// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 🎯T47: [fingerprint:] is the output's identity. It does not replace the
// prerequisite check. DESIGN.md's Docker example rebuilds when the
// Dockerfile changes, even while the image id is still the previous one.

func TestFingerprintRebuildsWhenPrerequisiteChanges(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.WriteFile("Dockerfile", []byte("FROM one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// stamp stands in for `docker inspect`. It stays put while the
	// Dockerfile changes, which is the image id before the rebuild.
	if err := os.WriteFile("stamp", []byte("image-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
app.img [fingerprint: cat stamp]: Dockerfile
    cp "$input" "$target"
    echo ran >> runs
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	build := func() {
		t.Helper()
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
	state = loadState(t, "")
	build()
	runs, err := os.ReadFile(filepath.Join(dir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if string(runs) != "ran\n" {
		t.Fatalf("unchanged inputs ran %q, want one run", runs)
	}

	if err := os.WriteFile("Dockerfile", []byte("FROM two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state = loadState(t, "")
	build()
	runs, err = os.ReadFile(filepath.Join(dir, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if string(runs) != "ran\nran\n" {
		t.Fatalf("Dockerfile change ran %q, want a rebuild", runs)
	}
	img, err := os.ReadFile(filepath.Join(dir, "app.img"))
	if err != nil {
		t.Fatal(err)
	}
	if string(img) != "FROM two\n" {
		t.Fatalf("app.img = %q, want the new Dockerfile", img)
	}
}
