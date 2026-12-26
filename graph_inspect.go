// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"slices"
	"strings"
)

// GraphInspection describes the evaluable structure of a cvfile. Refusals
// and evaluation diagnostics can prevent the list of goals from being complete.
type GraphInspection struct {
	Goals       map[string]GoalGraph   `json:"goals"`
	Refusals    map[string]string      `json:"refusals,omitempty"`
	Diagnostics []EvaluationDiagnostic `json:"diagnostics,omitempty"`
}

type GoalGraph struct {
	Nodes  []GraphNode `json:"nodes,omitempty"`
	Edges  []GraphEdge `json:"edges,omitempty"`
	Errors []string    `json:"errors,omitempty"`
}

type GraphNode struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`              // input, file, task
	Outputs  []string `json:"outputs,omitempty"` // rule order, including the primary output
	Producer bool     `json:"producer,omitempty"`
	Once     bool     `json:"once,omitempty"`
}

type GraphEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"` // normal, order-only, config
}

// InspectGraphs enumerates the base graph and each named configuration's
// actual targets. Cross-config prerequisites use the same resolution as
// the executor. It evaluates cvfile expressions, including shell functions.
func InspectGraphs(file *File, vars *Vars) GraphInspection {
	r := GraphInspection{Goals: map[string]GoalGraph{}, Refusals: map[string]string{}}
	seen := map[EvaluationDiagnostic]bool{}
	vars = vars.Clone()
	vars.source = "cvfile"
	vars.diagnose = func(d EvaluationDiagnostic) {
		if !seen[d] {
			r.Diagnostics = append(r.Diagnostics, d)
			seen[d] = true
		}
	}
	base, err := BuildGraph(file, vars, nil, nil)
	if err != nil {
		r.Refusals["base"] = err.Error()
		return r
	}
	base.family.inspect = true
	views := []*Graph{base}
	for _, config := range slices.Sorted(slices.Values(base.ConfigNames())) {
		view, err := base.configured([]string{config})
		if err != nil {
			r.Refusals[config] = err.Error()
			continue
		}
		views = append(views, view)
	}
	for _, view := range views {
		for _, name := range view.Targets() {
			var goal GoalGraph
			goal.describe(view, name, view != base, map[graphVisit]bool{}, map[string]bool{})
			r.Goals[view.qualified(name)] = goal
		}
	}
	return r
}

type graphVisit struct {
	name     string
	entering bool
}

func (goal *GoalGraph) describe(g *Graph, name string, entering bool, visited map[graphVisit]bool, active map[string]bool) {
	id := g.qualified(name)
	if active[id] {
		goal.Errors = append(goal.Errors, fmt.Sprintf("dependency cycle at %q", id))
		return
	}
	key := graphVisit{id, entering}
	if visited[key] {
		return
	}
	visited[key] = true
	active[id] = true
	defer delete(active, id)

	deps := func(names []string, kind string) {
		for _, child := range names {
			childGraph, childName := g, child
			childID := g.qualified(child)
			if n, configs, ok := g.configuredRequest(child); ok {
				childID = n + ":" + strings.Join(configs, "+")
				view, err := g.configured(configs)
				if err != nil {
					goal.Edges = append(goal.Edges, GraphEdge{id, childID, kind})
					goal.Errors = append(goal.Errors, err.Error())
					continue
				}
				childGraph, childName = view, n
			}
			goal.Edges = append(goal.Edges, GraphEdge{id, childID, kind})
			goal.describe(childGraph, childName, childGraph != g, visited, active)
		}
	}
	if entering {
		deps(g.requirementsBefore(name), "config")
	}
	if visited[graphVisit{id, false}] && entering {
		return // the rule and its ordinary edges were already visited
	}
	visited[graphVisit{id, false}] = true
	rule, err := g.Resolve(name)
	if err != nil {
		goal.Errors = append(goal.Errors, fmt.Sprintf("%s: %v", id, err))
		return
	}
	node := GraphNode{Name: id, Kind: "file", Producer: len(rule.recipe) > 0, Once: rule.once}
	if rule.isTask {
		node.Kind = "task"
	} else if rule.input {
		node.Kind = "input"
	}
	for _, out := range rule.targets {
		node.Outputs = append(node.Outputs, g.qualified(out))
	}
	goal.Nodes = append(goal.Nodes, node)
	deps(rule.prereqs, "normal")
	deps(rule.orderOnlyPrereqs, "order-only")
}
