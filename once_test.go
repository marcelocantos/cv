// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"strings"
	"testing"
)

// onceHarness builds targets from one cvfile in a temp directory, with the
// build database carried in memory between builds the way one .cv/ directory
// carries it between cv invocations.
type onceHarness struct {
	t      *testing.T
	cvfile string
	state  *BuildState
}

func newOnceHarness(t *testing.T, cvfile string) *onceHarness {
	t.Helper()
	dir := t.TempDir()
	oldDir, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(oldDir) })
	return &onceHarness{t: t, cvfile: cvfile, state: &BuildState{Targets: make(map[string]*TargetState)}}
}

// build runs one `cv <target>` and returns its error.
func (h *onceHarness) build(target string) error {
	h.t.Helper()
	f, err := Parse(strings.NewReader(h.cvfile))
	if err != nil {
		h.t.Fatal(err)
	}
	vars := NewVars()
	graph, err := BuildGraph(f, vars, h.state, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return NewExecutor(graph, h.state, vars, &ExecutorArgs{Jobs: 1}).Build(target)
}

// runs returns how many times a recipe appended its name to log.txt.
func (h *onceHarness) runs(name string) int {
	h.t.Helper()
	data, _ := os.ReadFile("log.txt")
	return strings.Count(string(data), name+"\n")
}

func (h *onceHarness) mustBuild(target string) {
	h.t.Helper()
	if err := h.build(target); err != nil {
		h.t.Fatal(err)
	}
}

func TestOnceTaskRunsOncePerInputState(t *testing.T) {
	h := newOnceHarness(t, `
!smoke [once]: app.txt
    echo smoke >> log.txt
`)
	os.WriteFile("app.txt", []byte("v1"), 0o644)

	h.mustBuild("smoke")
	h.mustBuild("smoke")
	if got := h.runs("smoke"); got != 1 {
		t.Fatalf("after two builds with unchanged input, smoke ran %d times, want 1", got)
	}

	os.WriteFile("app.txt", []byte("v2"), 0o644)
	h.mustBuild("smoke")
	if got := h.runs("smoke"); got != 2 {
		t.Fatalf("after the input changed, smoke ran %d times, want 2", got)
	}
}

func TestOnceTaskRerunsWhenRecipeChanges(t *testing.T) {
	h := newOnceHarness(t, `
!deploy [once]:
    echo deploy >> log.txt
`)
	h.mustBuild("deploy")
	h.cvfile = `
!deploy [once]:
    echo deploy >> log.txt
    true
`
	h.mustBuild("deploy")
	if got := h.runs("deploy"); got != 2 {
		t.Fatalf("after the recipe changed, deploy ran %d times, want 2", got)
	}
}

func TestOnceTaskFollowsUpstreamOnceTask(t *testing.T) {
	h := newOnceHarness(t, `
!deploy [once]: app.txt
    echo deploy >> log.txt

!smoke [once]: deploy
    echo smoke >> log.txt
`)
	os.WriteFile("app.txt", []byte("v1"), 0o644)

	h.mustBuild("smoke")
	h.mustBuild("smoke")
	if d, s := h.runs("deploy"), h.runs("smoke"); d != 1 || s != 1 {
		t.Fatalf("unchanged inputs: deploy ran %d, smoke ran %d, want 1 and 1", d, s)
	}

	os.WriteFile("app.txt", []byte("v2"), 0o644)
	h.mustBuild("smoke")
	if d, s := h.runs("deploy"), h.runs("smoke"); d != 2 || s != 2 {
		t.Fatalf("after deploy's input changed: deploy ran %d, smoke ran %d, want 2 and 2", d, s)
	}
}

func TestFailedOnceTaskIsNotRecorded(t *testing.T) {
	h := newOnceHarness(t, `
!smoke [once]:
    echo smoke >> log.txt
    test -f allow
`)
	if err := h.build("smoke"); err == nil {
		t.Fatal("smoke succeeded without the allow file")
	}
	os.WriteFile("allow", nil, 0o644)
	h.mustBuild("smoke")
	h.mustBuild("smoke")
	if got := h.runs("smoke"); got != 2 {
		t.Fatalf("smoke ran %d times, want 2: one failure, one success, then up to date", got)
	}
}

func TestPlainTaskStillAlwaysRuns(t *testing.T) {
	h := newOnceHarness(t, `
!lint:
    echo lint >> log.txt
`)
	h.mustBuild("lint")
	h.mustBuild("lint")
	if got := h.runs("lint"); got != 2 {
		t.Fatalf("plain task ran %d times, want 2", got)
	}
}

func TestOnceOnFileRuleIsRejected(t *testing.T) {
	f, err := Parse(strings.NewReader(`
out.txt [once]:
    echo x > $target
`))
	if err != nil {
		t.Fatal(err)
	}
	state := &BuildState{Targets: make(map[string]*TargetState)}
	if _, err := BuildGraph(f, NewVars(), state, nil); err == nil || !strings.Contains(err.Error(), "[once]") {
		t.Fatalf("BuildGraph error = %v, want a [once] error", err)
	}
}

// 🎯T16: a [once] alias with no recipe stands for its inputs. Its
// dependents stay cached while those inputs are unchanged, rerun when they
// change, and behave as they would under an alias with a no-op recipe.
func TestRecipeFreeOnceAliasKeepsDependentsCached(t *testing.T) {
	for _, alias := range []string{"!alias [once]: artifact\n", "!alias [once]: artifact\n    true\n"} {
		h := newOnceHarness(t, alias+`
!probe [once]: alias
    echo probe >> log.txt
`)
		os.WriteFile("artifact", []byte("payload"), 0o644)
		h.mustBuild("probe")
		h.mustBuild("probe")
		if got := h.runs("probe"); got != 1 {
			t.Fatalf("%q: with the artifact unchanged, probe ran %d times, want 1", alias, got)
		}
		os.WriteFile("artifact", []byte("payload 2"), 0o644)
		h.mustBuild("probe")
		h.mustBuild("probe")
		if got := h.runs("probe"); got != 2 {
			t.Fatalf("%q: after one change to the artifact, probe ran %d times, want 2", alias, got)
		}
	}
}
