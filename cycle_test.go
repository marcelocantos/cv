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

// An already active configured target must be checked before descending
// through requires. Otherwise mutually requiring configurations recurse
// without ever putting either goal on the build path.
func TestConfiguredCycleBeforeRequirements(t *testing.T) {
	t.Chdir(t.TempDir())
	f, err := Parse(strings.NewReader("config dbg:\n    requires absent\n!show:\n    true\n"))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := LoadState("")
	g, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := NewExecutor(g, state, vars, nil)
	defer e.Close()
	if err := e.build("show:dbg", []string{"show:dbg", "other"}); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("cycle: %v", err)
	}
}

func TestMutualConfigRequirements(t *testing.T) {
	err := buildCvfile(t, "config a:\n    requires install:b\nconfig b:\n    requires install:a\n!all: install:a\n!install:\n    true\n", "all")
	if err == nil || !strings.Contains(err.Error(), "dependency cycle: all -> install:a -> install:b -> install:a") {
		t.Fatalf("cycle: %v", err)
	}
}
