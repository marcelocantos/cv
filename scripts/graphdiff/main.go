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
	"bytes"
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

// Resolution is what one machine makes of one cvfile.
type Resolution struct {
	Machine  string          `json:"machine"`
	Absolute int             `json:"absolute"` // goals whose graph names the tree's own path
	Goals    map[string]Goal `json:"goals"`
}

// Goal is one goal's graph: each node and each edge, sorted. The tree's own
// path is written $ROOT.
type Goal struct {
	Graph []string `json:"graph,omitempty"`
	Error string   `json:"error,omitempty"` // why it does not resolve; Graph is then what came before
}

// Difference is a goal two resolutions disagree about.
type Difference struct {
	Goal           string
	Missing        string   // "a" or "b" if that side has no such goal
	OnlyA, OnlyB   []string // graph lines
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
	if err := os.Chdir(dir); err != nil {
		return nil, err
	}
	root, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	os.Setenv("PWD", root) // $[shell pwd] prints PWD if it is right
	f, err := os.Open("cvfile")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ast, err := cv.Parse(f)
	if err != nil {
		return nil, err
	}
	g, err := cv.BuildGraph(ast, cv.NewVars(), &cv.BuildState{Targets: map[string]*cv.TargetState{}}, nil)
	if err != nil {
		return nil, err
	}
	r := &Resolution{Machine: runtime.GOOS + "/" + runtime.GOARCH, Goals: map[string]Goal{}}
	for _, target := range g.Targets() {
		names := []string{target}
		for _, c := range g.ConfigNames() {
			names = append(names, target+":"+c)
		}
		for _, name := range names {
			var out bytes.Buffer
			var goal Goal
			if err := g.WriteGraph(&out, []string{name}); err != nil {
				goal.Error = strings.ReplaceAll(err.Error(), root, "$ROOT")
			}
			text := strings.ReplaceAll(out.String(), root, "$ROOT")
			if text != out.String() {
				r.Absolute++
			}
			for line := range strings.Lines(text) {
				if strings.HasPrefix(line, "  \"") {
					goal.Graph = append(goal.Graph, strings.TrimSuffix(strings.TrimSpace(line), ";"))
				}
			}
			slices.Sort(goal.Graph)
			goal.Graph = slices.Compact(goal.Graph)
			r.Goals[strings.ReplaceAll(name, root, "$ROOT")] = goal
		}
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
		d := Difference{Goal: n, OnlyA: without(x.Graph, y.Graph), OnlyB: without(y.Graph, x.Graph)}
		switch {
		case !inA:
			d.Missing = "a"
		case !inB:
			d.Missing = "b"
		case x.Error != y.Error:
			d.ErrorA, d.ErrorB = x.Error, y.Error
		case len(d.OnlyA)+len(d.OnlyB) == 0:
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(x, y Difference) int { return strings.Compare(x.Goal, y.Goal) })
	return out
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
	fmt.Printf("%d goals (%s) and %d (%s): %d differ; %d name the tree's own path\n",
		len(a.Goals), a.Machine, len(b.Goals), b.Machine, len(diffs), a.Absolute)
	// One cause usually shows in many goals. Say each line once.
	type side struct{ who, line string }
	count := map[side]int{}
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
	return len(diffs) > 0
}
