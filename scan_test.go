// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"strings"
	"testing"
)

// scanProject writes a cvfile whose scanned rule reads in.txt and the
// generated gen.h, and whose scan logs each run to the file scans.
func scanProject(t *testing.T) {
	t.Helper()
	chdir(t, t.TempDir())
	for name, body := range map[string]string{
		"in.txt":  "one\n",
		"gen.src": "alpha\n",
		"scan.sh": "echo run >> scans\necho \"out: in.txt gen.h\"\n",
		"cvfile": `
gen.h: gen.src
    cp $input $target

out [scan: sh scan.sh]: in.txt
    cat in.txt gen.h > $target
`,
	} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func scans(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("scans")
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "run")
}

// 🎯T2.2: cv -n prints a scanned rule without running its scan.
func TestScanSkippedOnDryRun(t *testing.T) {
	scanProject(t)
	g, state, vars := loadGraphAndState(t, "cvfile", "")
	if err := NewExecutor(g, state, vars, &ExecutorArgs{Jobs: 1, DryRun: true}).Build("out"); err != nil {
		t.Fatal(err)
	}
	if n := scans(t); n != 0 {
		t.Fatalf("a dry run ran the scan %d times", n)
	}
}

// 🎯T2.2: an up-to-date scanned target is not scanned again; a change to
// one of its inputs, including a generated one it discovered, scans and
// rebuilds it.
func TestScanSkippedWhenUpToDate(t *testing.T) {
	scanProject(t)
	mustBuild(t, "out")
	if n := scans(t); n != 1 {
		t.Fatalf("first build scanned %d times, want 1", n)
	}
	mustBuild(t, "out")
	if n := scans(t); n != 1 {
		t.Fatalf("an up-to-date build scanned again (%d scans)", n)
	}

	// gen.h is regenerated from its source before out's staleness check,
	// so the change reaches out.
	if err := os.WriteFile("gen.src", []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "out")
	if n := scans(t); n != 2 {
		t.Fatalf("after a discovered input changed: %d scans, want 2", n)
	}
	if got, _ := os.ReadFile("out"); string(got) != "one\nbeta\n" {
		t.Fatalf("out = %q, want the regenerated gen.h in it", got)
	}
}

// 🎯T1.4: a stale rule whose scan inputs are unchanged reuses its recorded
// scan; a change to something the scan read scans again.
func TestAStaleRuleWithUnchangedScanInputsReusesItsScan(t *testing.T) {
	scanProject(t)
	mustBuild(t, "out")
	if n := scans(t); n != 1 {
		t.Fatalf("first build scanned %d times, want 1", n)
	}

	// A new recipe makes out stale, but nothing the scan read changed.
	cvfile, err := os.ReadFile("cvfile")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("cvfile", append(cvfile, []byte("    echo rebuilt >> runs\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "out")
	if runs, _ := os.ReadFile("runs"); string(runs) != "rebuilt\n" {
		t.Fatalf("out was not rebuilt after its recipe changed (runs = %q)", runs)
	}
	if n := scans(t); n != 1 {
		t.Fatalf("a stale rule with unchanged scan inputs scanned again (%d scans)", n)
	}

	// The scan reads in.txt: changing it scans again.
	if err := os.WriteFile("in.txt", []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "out")
	if n := scans(t); n != 2 {
		t.Fatalf("after a scan input changed: %d scans, want 2", n)
	}
}
