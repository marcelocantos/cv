// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/marcelocantos/cv"
)

const fixture = `
root = $[shell pwd]
machine = $[shell echo $MACHINE]
srcs = $[wildcard *.c]
listed = $[shell list-inputs 2>/dev/null]

if $machine == linux
build/extra: a.c
    touch ran-a-recipe
all_extra = build/extra
end

config debug:
    level = 0
end

build/app [fingerprint: touch ran-a-fingerprint] [scan: touch ran-a-scan]: $srcs $listed
    touch ran-a-recipe

$root/build/abs: a.c
    touch ran-a-recipe

!all: build/app $all_extra
    touch ran-a-recipe

!broken: nowhere.h
    touch ran-a-recipe
`

func tree(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range append(files, "a.c") {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func resolved(t *testing.T, dir, machine string) *Resolution {
	t.Helper()
	t.Setenv("MACHINE", machine)
	r, err := Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSameTreeInTwoPlacesAgrees(t *testing.T) {
	a, b := resolved(t, tree(t), "mac"), resolved(t, tree(t), "mac")
	if d := Compare(a, b); len(d) != 0 {
		t.Fatalf("differences: %+v", d)
	}
	// Its absolute node name is still two names, which a caller has to
	// know: a runner cannot be asked for the Mac's.
	if a.Absolute == 0 {
		t.Error("a node named by the tree's own path went unreported")
	}
	if g := a.Goals["broken"]; !strings.Contains(strings.Join(g.Errors, "\n"), "nowhere.h") {
		t.Errorf("an unresolvable goal says %q", g.Errors)
	}
	if _, ok := a.Goals["all:debug"]; !ok {
		t.Error("goals were not resolved under the cvfile's config")
	}
}

func TestEachKindOfDifferenceIsReported(t *testing.T) {
	mac := resolved(t, tree(t), "mac")

	d := Compare(mac, resolved(t, tree(t), "linux"))
	i := slices.IndexFunc(d, func(d Difference) bool { return d.Goal == "all" })
	if i < 0 || !slices.Contains(d[i].OnlyB, `"all" -> "build/extra"`) || len(d[i].OnlyA) != 0 {
		t.Errorf("an operating system conditional: %+v", d)
	}
	if !slices.ContainsFunc(d, func(d Difference) bool { return d.Goal == "build/extra" && d.Missing == "a" }) {
		t.Errorf("a goal that exists on one machine: %+v", d)
	}

	d = Compare(mac, resolved(t, tree(t, "generated.c"), "mac"))
	if len(d) == 0 || !slices.Contains(d[0].OnlyB, `"build/app" -> "generated.c"`) {
		t.Errorf("a wildcard over one more file: %+v", d)
	}

	// A working tool adds an edge and clears the evaluation failure.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "list-inputs"), []byte("#!/bin/sh\necho a.h\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	d = Compare(resolved(t, tree(t, "a.h"), "mac"), mac)
	if !slices.ContainsFunc(d, func(d Difference) bool {
		return d.Goal == "build/app" && slices.Contains(d.OnlyA, `"build/app" -> "a.h"`)
	}) {
		t.Errorf("a tool only one machine has: %+v", d)
	}
}

func TestConfiguredGraphsEnumerateExpandedTargetsAndSetupEdges(t *testing.T) {
	dir := t.TempDir()
	config := "builddir = build\n!prepare:\nconfig dev:\n    requires prepare\nend\n$builddir/out:\n"
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	r := resolved(t, dir, "mac")
	if len(r.Refusals) != 0 {
		t.Fatal(r.Refusals)
	}
	g, ok := r.Goals["build-dev/out:dev"]
	if !ok || len(g.Errors) != 0 || !slices.Contains(g.Edges, cv.GraphEdge{From: "build-dev/out:dev", To: "prepare:dev", Kind: "config"}) {
		t.Fatalf("configured goal or setup edge missing: %+v", r.Goals)
	}
}

func TestGraphEvaluationDiagnostics(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "locked")
	if err := os.Mkdir(lock, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(lock, 0o700) })
	cvfile := "unused = $[shell? false]\nbad = [\n!build: $undefined $[unknown] $[wildcard $bad] $[wildcard locked/*] $[wildcard locked/**/*]\n"
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte(cvfile), 0o644); err != nil {
		t.Fatal(err)
	}
	r := resolved(t, dir, "mac")
	for _, kind := range []string{"shell", "undefined variable", "unknown function", "wildcard"} {
		if !slices.ContainsFunc(r.Diagnostics, func(d cv.EvaluationDiagnostic) bool { return d.Kind == kind && d.Optional == (kind == "shell") }) {
			t.Errorf("missing %s diagnostic: %+v", kind, r.Diagnostics)
		}
	}
	if _, err := os.ReadDir(lock); err != nil && !slices.ContainsFunc(r.Diagnostics, func(d cv.EvaluationDiagnostic) bool {
		return d.Kind == "wildcard" && strings.Contains(d.Detail, "permission denied")
	}) {
		t.Errorf("missing permissions diagnostic: %+v", r.Diagnostics)
	}
}

func TestResolvingRunsNothing(t *testing.T) {
	dir := tree(t)
	resolved(t, dir, "linux")
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Errorf("resolving left %v in the tree", left)
	}
}

func TestCompareChecksOrderOnlyAndContinuesAfterMissingInput(t *testing.T) {
	var roots [2]string
	for i, prereqs := range []string{"absent a", "absent | a"} {
		roots[i] = t.TempDir()
		if err := os.WriteFile(filepath.Join(roots[i], "cvfile"), []byte("!build: "+prereqs+"\n!a:\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := Compare(resolved(t, roots[0], "mac"), resolved(t, roots[1], "mac"))
	if len(d) != 1 || d[0].Goal != "build" || len(d[0].OnlyA) == 0 || len(d[0].OnlyB) == 0 {
		t.Fatalf("order-only prerequisite hidden by missing input: %+v", d)
	}
}

func TestCompareReportsMatchingIncompleteGoals(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte("!build: $[shell false]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := resolved(t, dir, "mac")
	if !report(r, r) {
		t.Fatal("failed evaluation counted as complete agreement")
	}
}
