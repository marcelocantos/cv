// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Command graphdiff resolves every goal of a cvfile and compares the graph
// that two machines, or two copies of a tree, make of it (🎯T72.2). It runs
// no recipe, scan or fingerprint. Reading a cvfile does run its $[shell ...]
// expressions, as it does for cv.
//
//	graphdiff snapshot DIR DEST       copy DIR's snapshot into the new directory DEST
//	graphdiff resolve DIR > a.json    resolve DIR/cvfile on this machine
//	graphdiff compare a.json b.json   say what differs; exit 1 if anything does
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/marcelocantos/cv"
)

const resolutionVersion = 2

// Resolution is what one machine makes of one cvfile.
type Resolution struct {
	Version  int    `json:"version"`
	Machine  string `json:"machine"`
	Absolute int    `json:"absolute"` // goals whose graph names the tree's own path
	cv.GraphInspection
}

// Difference is a goal two resolutions disagree about.
type Difference struct {
	Goal           string
	Missing        string   // "a" or "b" if that side has no such goal
	OnlyA, OnlyB   []string // rendered structured differences
	ErrorA, ErrorB string   // set when they differ
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "graphdiff:", err)
		os.Exit(2)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 3 && args[0] == "snapshot":
		s, err := cv.TakeSnapshot(context.Background(), &cv.SnapshotArgs{Dir: args[1]})
		if err != nil {
			return err
		}
		ws, err := cv.OpenWorkspace(args[2], strings.TrimSuffix(args[2], "/")+".json")
		if err != nil {
			return err
		}
		if _, err := ws.Sync(context.Background(), &cv.SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(args[1])}); err != nil {
			return err
		}
		fmt.Printf("%s: %d files, %.1f MB\n", args[1], len(s.Entries), float64(s.Size())/1e6)
		for _, w := range s.Withheld {
			fmt.Printf("  withheld %s: %s\n", w.Path, w.Reason)
		}
		return nil
	case len(args) == 2 && args[0] == "resolve":
		r, err := Resolve(args[1])
		if err != nil {
			return err
		}
		out := json.NewEncoder(os.Stdout)
		out.SetIndent("", " ")
		return out.Encode(r)
	case len(args) == 3 && args[0] == "compare":
		var r [2]Resolution
		for i := range r {
			data, err := os.ReadFile(args[i+1])
			if err != nil {
				return err
			}
			if err := json.Unmarshal(data, &r[i]); err != nil {
				return fmt.Errorf("%s: %w", args[i+1], err)
			}
		}
		for i := range r {
			if r[i].Version != resolutionVersion || r[i].Goals == nil || r[i].Machine == "" {
				return fmt.Errorf("%s is not a version-%d graph resolution", args[i+1], resolutionVersion)
			}
		}
		if report(&r[0], &r[1]) {
			os.Exit(1)
		}
		return nil
	}
	return fmt.Errorf("usage: graphdiff snapshot DIR DEST | resolve DIR | compare A.json B.json")
}

// Resolve reads dir/cvfile as cv does and resolves every goal it names,
// alone and under each of its configs.
func Resolve(dir string) (*Resolution, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if err := os.Chdir(dir); err != nil {
		return nil, err
	}
	defer os.Chdir(cwd)
	root, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	pwd, set := os.LookupEnv("PWD")
	os.Setenv("PWD", root) // $[shell pwd] prints PWD if it is right
	defer func() {
		if set {
			os.Setenv("PWD", pwd)
		} else {
			os.Unsetenv("PWD")
		}
	}()
	f, err := os.Open("cvfile")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ast, err := cv.Parse(f)
	if err != nil {
		return nil, err
	}
	inspection := cv.InspectGraphs(ast, cv.NewVars())
	r := &Resolution{
		Version: resolutionVersion, Machine: runtime.GOOS + "/" + runtime.GOARCH,
		GraphInspection: cv.GraphInspection{Goals: map[string]cv.GoalGraph{}, Refusals: inspection.Refusals, Diagnostics: inspection.Diagnostics},
	}
	normalize := func(s string) string { return strings.ReplaceAll(s, root, "$ROOT") }
	for name, goal := range inspection.Goals {
		absolute := false
		rewrite := func(p *string) {
			n := normalize(*p)
			absolute = absolute || n != *p
			*p = n
		}
		rewrite(&name)
		for i := range goal.Nodes {
			node := &goal.Nodes[i]
			rewrite(&node.Name)
			for j := range node.Outputs {
				rewrite(&node.Outputs[j])
			}
		}
		for i := range goal.Edges {
			rewrite(&goal.Edges[i].From)
			rewrite(&goal.Edges[i].To)
		}
		if _, exists := r.Goals[name]; exists {
			return nil, fmt.Errorf("normalizing target name %q makes it ambiguous", name)
		}
		for i := range goal.Errors {
			goal.Errors[i] = normalize(goal.Errors[i])
		}
		slices.Sort(goal.Errors)
		goal.Errors = slices.Compact(goal.Errors)
		if absolute {
			r.Absolute++
		}
		r.Goals[name] = goal
	}
	for config, message := range r.Refusals {
		r.Refusals[config] = normalize(message)
	}
	for i := range r.Diagnostics {
		r.Diagnostics[i].File = normalize(r.Diagnostics[i].File)
		r.Diagnostics[i].Detail = normalize(r.Diagnostics[i].Detail)
	}
	return r, nil
}

// Compare lists the goals a and b disagree about, by name.
func Compare(a, b *Resolution) []Difference {
	names := map[string]bool{}
	for n := range a.Goals {
		names[n] = true
	}
	for n := range b.Goals {
		names[n] = true
	}
	var out []Difference
	for n := range names {
		x, inA := a.Goals[n]
		y, inB := b.Goals[n]
		ax, by := describe(x), describe(y)
		d := Difference{Goal: n, OnlyA: without(ax, by), OnlyB: without(by, ax)}
		if !slices.Equal(x.Errors, y.Errors) {
			d.ErrorA, d.ErrorB = strings.Join(x.Errors, "; "), strings.Join(y.Errors, "; ")
		}
		switch {
		case !inA:
			d.Missing = "a"
		case !inB:
			d.Missing = "b"
		case d.ErrorA == d.ErrorB && len(d.OnlyA)+len(d.OnlyB) == 0:
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(x, y Difference) int { return strings.Compare(x.Goal, y.Goal) })
	return out
}

// Each node and typed edge has an unambiguous rendering. Using those
// renderings as set keys also produces the lines printed for differences.
func describe(goal cv.GoalGraph) []string {
	var out []string
	for _, node := range goal.Nodes {
		key, _ := json.Marshal(node)
		out = append(out, string(key))
	}
	for _, edge := range goal.Edges {
		line := fmt.Sprintf("%q -> %q", edge.From, edge.To)
		if edge.Kind != "normal" {
			line += fmt.Sprintf(" [%q]", edge.Kind)
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func without(xs, ys []string) []string {
	var out []string
	for _, x := range xs {
		if _, found := slices.BinarySearch(ys, x); !found {
			out = append(out, x)
		}
	}
	return out
}

func report(a, b *Resolution) (differ bool) {
	diffs := Compare(a, b)
	incomplete := map[string]bool{}
	evaluationFailed := func(r *Resolution) bool {
		return len(r.Refusals) > 0 || slices.ContainsFunc(r.Diagnostics, func(d cv.EvaluationDiagnostic) bool { return !d.Optional })
	}
	for _, r := range []*Resolution{a, b} {
		failed := evaluationFailed(r)
		for name, goal := range r.Goals {
			if failed || len(goal.Errors) > 0 {
				incomplete[name] = true
			}
		}
	}
	unmatched := map[string]bool{}
	for _, d := range diffs {
		unmatched[d.Goal] = true
	}
	agree := 0
	for name := range a.Goals {
		if !unmatched[name] && !incomplete[name] {
			agree++
		}
	}
	fmt.Printf("%d goals (%s) and %d (%s): %d agree completely; %d differ; %d incomplete; %d/%d name the tree's own path\n",
		len(a.Goals), a.Machine, len(b.Goals), b.Machine, agree, len(diffs), len(incomplete), a.Absolute, b.Absolute)
	// One cause usually shows in many goals. Say each line once.
	type side struct{ who, line string }
	count := map[side]int{}
	for i, r := range []*Resolution{a, b} {
		who := []string{"a", "b"}[i]
		for config, message := range r.Refusals {
			count[side{who + " refused", config + ": " + message}]++
		}
		for _, d := range r.Diagnostics {
			label := "evaluation failure"
			if d.Optional {
				label = "optional probe"
			}
			count[side{who + " " + label, fmt.Sprintf("%s:%d: %s: %s", d.File, d.Line, d.Kind, d.Detail)}]++
		}
		for _, goal := range r.Goals {
			for _, message := range goal.Errors {
				count[side{who + " unresolved", message}]++
			}
		}
	}
	for _, d := range diffs {
		if d.Missing != "" {
			count[side{"no goal in " + d.Missing, d.Goal}]++
		}
		if d.ErrorA != d.ErrorB {
			count[side{"error", fmt.Sprintf("a: %q  b: %q", d.ErrorA, d.ErrorB)}]++
		}
		for _, l := range d.OnlyA {
			count[side{"only a", l}]++
		}
		for _, l := range d.OnlyB {
			count[side{"only b", l}]++
		}
	}
	var lines []string
	for s, n := range count {
		lines = append(lines, fmt.Sprintf("  %s (%d goals): %s", s.who, n, s.line))
	}
	slices.Sort(lines)
	const most = 40
	for _, l := range lines[:min(most, len(lines))] {
		fmt.Println(l)
	}
	if len(lines) > most {
		fmt.Printf("  and %d more lines\n", len(lines)-most)
	}
	return len(diffs) > 0 || len(incomplete) > 0 || evaluationFailed(a) || evaluationFailed(b)
}
