// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// 🎯T2.1: a target changed outside the build is stale, and the next build
// restores it.
func TestIsStaleOutputModifiedOutsideBuild(t *testing.T) {
	chdir(t, t.TempDir())
	if err := os.WriteFile("in.txt", []byte("source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("cvfile", []byte("out.txt: in.txt\n    cp $input $target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "out.txt")
	if err := os.WriteFile("out.txt", []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustBuild(t, "out.txt")
	if got, _ := os.ReadFile("out.txt"); string(got) != "source\n" {
		t.Fatalf("out.txt = %q after a rebuild, want the build's own output", got)
	}
}

// 🎯T2.5: IsStale and WhyStale are one policy. For each way a target can
// be stale, IsStale says so and WhyStale names it; for an up-to-date
// target, neither does.
func TestEachStalenessReasonIsSeenByBothChecks(t *testing.T) {
	const recipe = "cp in.txt out.txt; cp in.txt side.txt"
	for _, tc := range []struct {
		name   string
		change func(t *testing.T)
		recipe string
		want   string // a reason WhyStale must give; "" for up to date
	}{
		{"up to date", func(*testing.T) {}, recipe, ""},
		{"recipe", func(*testing.T) {}, recipe + " ", "recipe has changed"},
		{"target gone", func(t *testing.T) { remove(t, "out.txt") }, recipe, "out.txt: target file does not exist"},
		{"target edited", func(t *testing.T) { write(t, "out.txt", "dirty") }, recipe, "out.txt: target was changed outside the build"},
		{"input edited", func(t *testing.T) { write(t, "in.txt", "new") }, recipe, `prerequisite "in.txt" has changed`},
		{"discovered input edited", func(t *testing.T) { write(t, "header.h", "new") }, recipe, `discovered prerequisite "header.h" has changed`},
		{"discovered input gone", func(t *testing.T) { remove(t, "header.h") }, recipe, `discovered prerequisite "header.h" is gone`},
		{"discovered output edited", func(t *testing.T) { write(t, "side.txt", "dirty") }, recipe, `discovered output "side.txt" was changed outside the build`},
		{"discovered output gone", func(t *testing.T) { remove(t, "side.txt") }, recipe, `discovered output "side.txt" is gone`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chdir(t, t.TempDir())
			for _, f := range []string{"in.txt", "out.txt", "header.h", "side.txt"} {
				write(t, f, f)
			}
			state := &BuildState{Targets: map[string]*TargetState{}}
			targets, prereqs := []string{"out.txt"}, []string{"in.txt"}
			state.Record(targets, prereqs, recipe, "", false, []string{"header.h"}, []string{"side.txt"}, NewHashCache())

			tc.change(t)
			stale := state.IsStale(targets, prereqs, tc.recipe, "", false, NewHashCache())
			why := state.WhyStale(targets, prereqs, tc.recipe, "", false, NewHashCache())
			if tc.want == "" {
				if stale || len(why) > 0 {
					t.Fatalf("up to date: IsStale=%v WhyStale=%q", stale, why)
				}
				return
			}
			if !stale {
				t.Errorf("IsStale = false, want true (%s)", tc.want)
			}
			if !slices.Contains(why, tc.want) {
				t.Errorf("WhyStale = %q, want it to include %q", why, tc.want)
			}
		})
	}
}

func write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(strings.TrimSpace(body)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
}
