// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// 🎯T72.1: what may leave the machine is what git tracks and what the
// project declares it reads. This file is the second half.

// DeclaredInputs is what the cvfile says building goals reads: the files
// that prerequisites name and no rule makes and every [reads:] glob, with
// the cvfile and its includes. A cvfile that declares no file has declared
// no set, and the result is empty. It is what SnapshotArgs.Inputs takes.
func (g *Graph) DeclaredInputs(goals []string) ([]string, error) {
	found := map[string]bool{}
	seen := map[string]bool{}
	var visit func(g *Graph, target string, goal bool) error
	visit = func(g *Graph, target string, goal bool) error {
		if name, configs, ok := g.configuredRequest(target); ok {
			view, err := g.configured(configs)
			if err != nil {
				return err
			}
			g, target = view, name
		}
		id := g.qualified(target)
		if seen[id] {
			return nil
		}
		seen[id] = true
		r, err := g.Resolve(target)
		if err != nil {
			if goal {
				return err
			}
			return nil // a missing prerequisite names nothing to send
		}
		if r.input {
			found[escapeGlob(filepath.ToSlash(target))] = true
			return nil
		}
		for _, word := range strings.Fields(r.reads) {
			for _, pattern := range strings.Fields(g.vars.Expand(substituteCaptures(word, r.captures))) {
				found[pattern] = true
			}
		}
		for _, deps := range [][]string{g.requirementsBefore(target), r.prereqs, r.orderOnlyPrereqs} {
			for _, dep := range deps {
				if err := visit(g, dep, false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, goal := range goals {
		if err := visit(g, goal, true); err != nil {
			return nil, fmt.Errorf("declared inputs of %s: %w", goal, err)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	found["cvfile"], found["cvfile.baseline.json"] = true, true
	for _, include := range g.family.includes {
		found[escapeGlob(filepath.ToSlash(include))] = true
	}
	return slices.Sorted(maps.Keys(found)), nil
}

func escapeGlob(name string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(name)
}

// unescapeGlob returns the one path a pattern names, if it names one.
func unescapeGlob(pattern string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '*', '?', '[':
			return "", false
		case '\\':
			if i++; i == len(pattern) {
				return "", false
			}
			b.WriteByte(pattern[i])
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// inputSet is SnapshotArgs.Inputs ready to match paths against.
type inputSet struct {
	patterns [][]string // by segment
	literals []string   // the paths named outright
}

func parseInputs(inputs []string) inputSet {
	var set inputSet
	for _, in := range inputs {
		in = path.Clean(filepath.ToSlash(in))
		if in == "." || !filepath.IsLocal(filepath.FromSlash(in)) {
			continue // outside the tree
		}
		segs := strings.Split(in, "/")
		// A pattern of nothing but wildcards declares no particular
		// file: it would send whatever happens to be there.
		if !slices.ContainsFunc(segs, func(s string) bool { return strings.Trim(s, "*?") != "" }) {
			continue
		}
		set.patterns = append(set.patterns, segs)
		if p, ok := unescapeGlob(in); ok {
			set.literals = append(set.literals, p)
		}
	}
	return set
}

func (s inputSet) match(p string) bool {
	segs := strings.Split(p, "/")
	return slices.ContainsFunc(s.patterns, func(pat []string) bool { return matchSegs(pat, segs) })
}

// below reports whether some pattern can match a path inside dir.
func (s inputSet) below(dir string) bool {
	segs := strings.Split(dir, "/")
	return slices.ContainsFunc(s.patterns, func(pat []string) bool { return matchesInside(pat, segs) })
}

// namesInto is below for what is worth reporting: a pattern that starts at
// any depth ("**/*.go") does not ask for this directory in particular.
func (s inputSet) namesInto(dir string) bool {
	segs := strings.Split(dir, "/")
	return slices.ContainsFunc(s.patterns, func(pat []string) bool { return pat[0] != "**" && matchesInside(pat, segs) })
}

func matchesInside(pat, dir []string) bool {
	for _, seg := range dir {
		if len(pat) == 0 {
			return false
		}
		if pat[0] == "**" {
			return true
		}
		if ok, _ := filepath.Match(pat[0], seg); !ok {
			return false
		}
		pat = pat[1:]
	}
	return len(pat) > 0
}
