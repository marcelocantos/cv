// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"strings"
	"testing"
)

func buildCvfile(t *testing.T, cvfile, target string) error {
	t.Helper()
	t.Chdir(t.TempDir())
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
	return NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 4}).Build(target)
}

// 🎯T2.3: a dependency cycle is an error naming the cycle, not a wait
// that never ends.
func TestADependencyCycleIsAnError(t *testing.T) {
	for _, tc := range []struct{ name, cvfile, target, want string }{
		{"two rules", "!a: b\n    true\n!b: a\n    true\n", "a", "dependency cycle: a -> b -> a"},
		{"self", "!a: a\n    true\n", "a", "dependency cycle: a -> a"},
		{"through a file", "!a: x.txt\n    true\nx.txt: a\n    touch $target\n", "a", "dependency cycle: a -> x.txt -> a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := buildCvfile(t, tc.cvfile, tc.target)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build(%q) = %v, want an error containing %q", tc.target, err, tc.want)
			}
		})
	}
}

// A diamond shares a prerequisite without being a cycle; it is built once.
func TestADiamondIsNotACycle(t *testing.T) {
	err := buildCvfile(t, `
!top: l r
!l: base
    echo l >> log
!r: base
    echo r >> log
!base:
    echo base >> log
`, "top")
	if err != nil {
		t.Fatalf("diamond: %v", err)
	}
	log, err := os.ReadFile("log")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(log), "base"); n != 1 {
		t.Fatalf("base ran %d times, want once:\n%s", n, log)
	}
}
