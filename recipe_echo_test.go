// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"slices"
	"strings"
	"testing"
)

// 🎯T2.10: a recipe line prefixed @ runs but is not echoed by -v or -n.
func TestAnAtLineRunsButIsNotEchoed(t *testing.T) {
	f, err := Parse(strings.NewReader("!t:\n    echo shown\n    @echo hidden\n    -@false\n    @-true\n"))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := graph.Resolve("t")
	if err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1, DryRun: true})
	if got, want := ex.echoedRecipe(rule), []string{"echo shown"}; !slices.Equal(got, want) {
		t.Fatalf("echoed = %q, want %q", got, want)
	}
	if got, want := ex.expandRecipe(rule), "echo shown\necho hidden\nfalse || true\ntrue || true"; got != want {
		t.Fatalf("run = %q, want %q", got, want)
	}
}
