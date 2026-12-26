// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Graph represents the build dependency graph.
type Graph struct {
	family      *configurations
	rules       []resolvedRule
	patterns    []patternRule
	vars        *Vars
	state       *BuildState
	scopePrefix string // current include scope path prefix (e.g., "lib/")

	rawRules      []rawRuleEntry        // stored for re-expansion after config application
	configs       map[string]*ConfigDef // registered config definitions
	activeConfigs []string              // configs requested via CLI
	baseVars      *Vars                 // variables as passed in, before the file and configs
	source        []Node                // the file, so a configured prerequisite can be built
}

// rawRuleEntry stores a Rule AST node with its scope context for re-expansion.
type rawRuleEntry struct {
	rule        Rule
	scopePrefix string
}

type resolvedRule struct {
	input            bool // an existing file with no rule
	portable         bool
	target           string   // first listed target (for $target)
	targets          []string // all output targets (for multi-output rules)
	prereqs          []string
	orderOnlyPrereqs []string
	recipe           []string
	isTask           bool
	keep             bool              // [keep] annotation — don't delete on error
	once             bool              // [once] annotation — task recorded as done per input state
	fingerprint      string            // [fingerprint: command] for non-file artifacts
	depsFormat       string            // [deps: <format>] — gcc, makefile, ...
	scan             string            // [scan: <command>] — pre-pass producing schedulable soft edges
	scanFormat       string            // [scan-format: <format>] — defaults to "gcc"
	writes           string            // [writes: <spec>] — dynamic outputs (manifest path, trace, ...)
	reads            string            // [reads: <glob>…] — declared read envelope
	pool             string            // [pool: <name>] — slot held while the recipe runs
	needs            CapacityNeeds     // [needs: <spec>] — free machine capacity required
	preempt          string            // [preempt: kill | pause | never] — default "never"
	gate             string            // [gate: "<prompt>"] — the owner answers before the recipe runs
	until            string            // [until: <check>] — passes the gate when it succeeds
	gateTimeout      time.Duration     // [gate-timeout: …] — an unresolved gate stops after this
	key              string            // the rule's targets as written, which its baseline entry is named by
	floor            *Floor            // the least the recipe needs, from the cvfile's baseline
	stem             string            // first capture value from pattern match
	captures         map[string]string // every capture, bound as a recipe variable
}

// tracksState reports whether the rule's runs are recorded in the build
// database: every file rule, and tasks marked [once]. A plain task always
// runs and leaves no record.
func (r *resolvedRule) tracksState() bool {
	return !r.isTask || r.once
}

// WhyRebuild returns human-readable reasons why the target needs rebuilding,
// or nil if it is up to date.
func (g *Graph) WhyRebuild(target string) ([]string, error) {
	if name, configs, ok := g.configuredRequest(target); ok {
		view, err := g.configured(configs)
		if err != nil {
			return nil, err
		}
		return view.WhyRebuild(name)
	}
	rule, err := g.Resolve(target)
	if err != nil {
		return nil, err
	}
	if len(rule.recipe) == 0 {
		return nil, nil
	}
	// The same expansion the executor hashes, so --why cannot disagree
	// with a build that just succeeded.
	exec := NewExecutor(g, g.state, g.vars, &ExecutorArgs{Jobs: 1})
	recipeText := exec.expandRecipe(rule)
	fingerprint := exec.expandFingerprint(rule)
	if rule.isTask && !rule.once {
		return []string{"task: always runs"}, nil
	}
	return g.state.WhyStale(rule.targets, rule.prereqs, recipeText, fingerprint, rule.once, exec.cache), nil
}

type patternRule struct {
	portable                bool
	isTask, once            bool
	targetPatterns          []Pattern
	prereqPatterns          []Pattern
	orderOnlyPrereqPatterns []Pattern
	recipe                  []string
	keep                    bool
	fingerprint             string
	depsFormat              string
	scan                    string
	scanFormat              string
	writes                  string
	reads                   string
	pool                    string
	needs                   CapacityNeeds
	preempt                 string
	gate                    string
	until                   string
	gateTimeout             time.Duration
	key                     string
	floor                   *Floor
}

// BuildGraph constructs a dependency graph from a parsed file.
// activeConfigs specifies the configs requested via CLI (e.g., ["debug", "asan"]).
func BuildGraph(file *File, vars *Vars, state *BuildState, activeConfigs []string) (*Graph, error) {
	if state != nil && state.refused != nil {
		return nil, state.refused
	}
	g := &Graph{
		vars:          vars,
		state:         state,
		configs:       make(map[string]*ConfigDef),
		activeConfigs: activeConfigs,
	}

	g.family = &configurations{bySuffix: map[string]*Graph{strings.Join(activeConfigs, "-"): g}}
	g.baseVars = vars.Clone()
	g.source = file.Stmts
	if err := g.evaluate(file.Stmts); err != nil {
		return nil, err
	}

	// Apply active configs after all statements are evaluated.
	if len(activeConfigs) > 0 {
		if err := g.applyConfigs(); err != nil {
			return nil, err
		}
		if err := g.reExpandRules(); err != nil {
			return nil, err
		}
	}

	return g, nil
}

// All views of a cvfile share one graph and state database per suffix.
type configurations struct {
	includes []string // the files the cvfile includes, for DeclaredInputs
	mu       sync.Mutex
	bySuffix map[string]*Graph
	inspect  bool // dependency inspection does not read build databases
}

func (g *Graph) configured(configs []string) (*Graph, error) {
	suffix := strings.Join(configs, "-")
	family := g.family
	family.mu.Lock()
	defer family.mu.Unlock()
	if existing := family.bySuffix[suffix]; existing != nil {
		if !slices.Equal(existing.activeConfigs, configs) {
			return nil, fmt.Errorf("configurations %v and %v share state suffix %q", existing.activeConfigs, configs, suffix)
		}
		return existing, nil
	}
	var state *BuildState
	if !family.inspect {
		var err error
		state, err = ReadState(suffix)
		if err != nil {
			return nil, err
		}
	}
	view, err := BuildGraph(&File{Stmts: g.source}, g.baseVars.Clone(), state, configs)
	if err != nil {
		return nil, err
	}
	view.family = family
	family.bySuffix[suffix] = view
	return view, nil
}

func (g *Graph) qualified(name string) string {
	if len(g.activeConfigs) == 0 {
		return name
	}
	return name + ":" + strings.Join(g.activeConfigs, "+")
}

// SplitConfigs returns the distinct configurations of a + separated
// suffix in application order. Each override applies once per goal.
func SplitConfigs(spec string) []string {
	var configs []string
	for c := range strings.SplitSeq(spec, "+") {
		if c = strings.TrimSpace(c); c != "" && !slices.Contains(configs, c) {
			configs = append(configs, c)
		}
	}
	return configs
}

// configuredRequest reports whether target is written as name:config,
// with every config one this file defines. An unrecognised suffix stays literal.
func (g *Graph) configuredRequest(target string) (string, []string, bool) {
	name, spec, ok := strings.Cut(target, ":")
	if !ok || name == "" || spec == "" {
		return "", nil, false
	}
	configs := SplitConfigs(spec)
	for _, c := range configs {
		if _, defined := g.configs[c]; !defined {
			return "", nil, false
		}
	}
	return name, configs, len(configs) > 0
}

// ConfigRequires returns the targets that active configs require to be built first.
func (g *Graph) ConfigRequires() []string {
	var requires []string
	for _, name := range g.activeConfigs {
		if cfg, ok := g.configs[name]; ok {
			requires = append(requires, cfg.Requires...)
		}
	}
	return requires
}

// A goal can itself be a setup target. Entering the configuration
// must not turn that into a dependency on itself.
func (g *Graph) requirementsBefore(name string) []string {
	return slices.DeleteFunc(g.ConfigRequires(), func(req string) bool {
		return req == name || req == g.qualified(name)
	})
}

func (g *Graph) applyConfigs() error {
	// Validate all active configs are defined
	for _, name := range g.activeConfigs {
		if _, ok := g.configs[name]; !ok {
			return fmt.Errorf("unknown config %q", name)
		}
	}

	// Check mutual exclusion
	for _, name := range g.activeConfigs {
		cfg := g.configs[name]
		for _, exc := range cfg.Excludes {
			for _, other := range g.activeConfigs {
				if exc == other {
					return fmt.Errorf("config %q excludes %q; cannot use both", name, other)
				}
			}
		}
	}

	// Apply config variable overrides in CLI order
	for _, name := range g.activeConfigs {
		cfg := g.configs[name]
		for _, va := range cfg.Vars {
			value := g.vars.Expand(va.Value)
			switch va.Op {
			case OpSet:
				g.vars.Set(va.Name, value)
			case OpAppend:
				g.vars.Append(va.Name, value)
			case OpCondSet:
				if g.vars.Get(va.Name) == "" {
					g.vars.Set(va.Name, value)
				}
			}
		}
	}

	// Auto-derive builddir
	if base := g.vars.Get("builddir"); base != "" {
		g.vars.Set("builddir", base+"-"+strings.Join(g.activeConfigs, "-"))
	}

	return nil
}

func (g *Graph) reExpandRules() error {
	saved := g.rawRules
	g.rules = nil
	g.patterns = nil
	g.rawRules = nil
	for _, raw := range saved {
		savedPrefix := g.scopePrefix
		g.scopePrefix = raw.scopePrefix
		err := g.addRule(raw.rule)
		g.scopePrefix = savedPrefix
		if err != nil {
			return err
		}
	}
	return nil
}

func (g *Graph) evaluate(stmts []Node) error {
	for _, stmt := range stmts {
		if err := g.evalNode(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (g *Graph) evalNode(node Node) error {
	oldLine := g.vars.line
	defer func() { g.vars.line = oldLine }()
	switch n := node.(type) {
	case VarAssign:
		g.vars.line = n.Line
		name := g.vars.Expand(n.Name)
		value := n.Value
		if !n.Lazy {
			value = g.vars.Expand(value)
		}
		switch n.Op {
		case OpSet:
			if n.Lazy {
				g.vars.SetLazy(name, n.Value)
			} else {
				g.vars.Set(name, value)
			}
		case OpAppend:
			g.vars.Append(name, value)
		case OpCondSet:
			if g.vars.Get(name) == "" {
				g.vars.Set(name, value)
			}
		}

	case Rule:
		return g.addRule(n)

	case Conditional:
		g.vars.line = n.Line
		return g.evalConditional(n)

	case Include:
		g.vars.line = n.Line
		return g.evalInclude(n)

	case FuncDef:
		g.vars.SetFunc(&n)

	case ConfigDef:
		g.configs[n.Name] = &n

	case Loop:
		g.vars.line = n.Line
		return g.evalLoop(n)
	}

	return nil
}

func (g *Graph) evalLoop(loop Loop) error {
	listStr := g.vars.Expand(loop.List)
	items := splitRuleWords(listStr)
	for _, item := range items {
		g.vars.Set(loop.Var, item)
		if err := g.evaluate(loop.Body); err != nil {
			return err
		}
	}
	return nil
}

func (g *Graph) addRule(r Rule) error {
	oldLine := g.vars.line
	g.vars.line = r.Line
	defer func() { g.vars.line = oldLine }()
	// Store raw rule for re-expansion after config application
	g.rawRules = append(g.rawRules, rawRuleEntry{rule: r, scopePrefix: g.scopePrefix})

	// Expand variable references in targets and prereqs
	// A variable can hold several outputs ("outputs = one/a two/b"), so a
	// target expands to whitespace-separated paths, as a prerequisite does.
	var expandedTargets []string
	for i, t := range r.Targets {
		expandedTargets = append(expandedTargets, expandRuleWord(g.vars, t, quotedAt(r.TargetQuoted, i))...)
	}
	if len(expandedTargets) == 0 {
		return fmt.Errorf("line %d: the rule's targets %q expand to nothing", r.Line, strings.Join(r.Targets, " "))
	}

	var expandedPrereqs []string
	for i, p := range r.Prereqs {
		expandedPrereqs = append(expandedPrereqs, expandRuleWord(g.vars, p, quotedAt(r.PrereqQuoted, i))...)
	}

	var expandedOrderOnly []string
	for i, p := range r.OrderOnlyPrereqs {
		expandedOrderOnly = append(expandedOrderOnly, expandRuleWord(g.vars, p, quotedAt(r.OrderQuoted, i))...)
	}

	// Rebase paths under scope prefix
	if g.scopePrefix != "" {
		for i, t := range expandedTargets {
			expandedTargets[i] = filepath.Clean(filepath.Join(g.scopePrefix, t))
		}
		for i, p := range expandedPrereqs {
			expandedPrereqs[i] = filepath.Clean(filepath.Join(g.scopePrefix, p))
		}
		for i, p := range expandedOrderOnly {
			expandedOrderOnly[i] = filepath.Clean(filepath.Join(g.scopePrefix, p))
		}
	}

	// [once] means "no file is produced, on purpose", which only a task
	// can say. On a file rule it would hide a recipe that failed to write
	// its output.
	if r.Once && !r.IsTask {
		return fmt.Errorf("line %d: [once] applies to tasks only; write !%s [once]:", r.Line, strings.Join(r.Targets, " "))
	}

	if r.Pool != "" && !validPoolName(r.Pool) {
		return fmt.Errorf("line %d: invalid pool name %q: use letters, digits, '.', '_' and '-'", r.Line, r.Pool)
	}

	var parsedNeeds CapacityNeeds
	if r.Needs != "" {
		var err error
		if parsedNeeds, err = ParseCapacityNeeds(r.Needs); err != nil {
			return fmt.Errorf("line %d: %w", r.Line, err)
		}
	}

	preemptMode := PreemptNever
	if r.Preempt != "" {
		switch r.Preempt {
		case PreemptNever, PreemptKill, PreemptPause:
			preemptMode = r.Preempt
		default:
			return fmt.Errorf("line %d: invalid [preempt: %s]: want kill, pause, or never", r.Line, r.Preempt)
		}
	}

	var gateTimeout time.Duration
	if r.Gate != "" {
		gateTimeout = defaultGateTimeout
		if r.GateTimeout != "" {
			d, err := time.ParseDuration(r.GateTimeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("line %d: invalid [gate-timeout: %s]: want a duration such as 30m or 4h", r.Line, r.GateTimeout)
			}
			gateTimeout = d
		}
	}

	key := strings.Join(r.Targets, " ")

	// Check if any target is a pattern
	isPattern := false
	for _, t := range expandedTargets {
		if _, ok, _ := ParsePattern(t); ok {
			isPattern = true
			break
		}
	}

	if isPattern {
		pr := patternRule{
			isTask: r.IsTask, once: r.Once, portable: r.Portable,
			recipe:      r.Recipe,
			keep:        r.Keep,
			fingerprint: r.Fingerprint,
			depsFormat:  r.DepsFormat,
			scan:        r.Scan,
			scanFormat:  r.ScanFormat,
			writes:      r.Writes,
			reads:       r.Reads,
			pool:        r.Pool,
			needs:       parsedNeeds,
			preempt:     preemptMode,
			gate:        r.Gate,
			until:       r.Until,
			gateTimeout: gateTimeout,
			key:         key,
		}
		for _, t := range expandedTargets {
			p, _, err := ParsePattern(t)
			if err != nil {
				return err
			}
			for _, name := range p.Captures {
				if _, reserved := automaticVars[name]; reserved {
					return fmt.Errorf("line %d: pattern capture %q on rule %q is an automatic variable", r.Line, name, key)
				}
			}
			pr.targetPatterns = append(pr.targetPatterns, p)
		}
		for _, p := range expandedPrereqs {
			pat, _, err := ParsePattern(p)
			if err != nil {
				return err
			}
			pr.prereqPatterns = append(pr.prereqPatterns, pat)
		}
		for _, p := range expandedOrderOnly {
			pat, _, err := ParsePattern(p)
			if err != nil {
				return err
			}
			pr.orderOnlyPrereqPatterns = append(pr.orderOnlyPrereqPatterns, pat)
		}
		g.patterns = append(g.patterns, pr)
	} else {
		// Explicit rule — one resolvedRule with all targets grouped
		g.rules = append(g.rules, resolvedRule{
			target:           expandedTargets[0],
			targets:          expandedTargets,
			prereqs:          expandedPrereqs,
			orderOnlyPrereqs: expandedOrderOnly,
			recipe:           r.Recipe,
			isTask:           r.IsTask,
			portable:         r.Portable,
			keep:             r.Keep,
			once:             r.Once,
			fingerprint:      r.Fingerprint,
			depsFormat:       r.DepsFormat,
			scan:             r.Scan,
			scanFormat:       r.ScanFormat,
			writes:           r.Writes,
			reads:            r.Reads,
			pool:             r.Pool,
			needs:            parsedNeeds,
			preempt:          preemptMode,
			gate:             r.Gate,
			until:            r.Until,
			gateTimeout:      gateTimeout,
			key:              key,
		})
	}

	return nil
}

func (g *Graph) evalConditional(c Conditional) error {
	for _, branch := range c.Branches {
		if branch.Op == "else" {
			return g.evaluate(branch.Body)
		}
		left := g.vars.Expand(branch.Left)
		right := g.vars.Expand(branch.Right)

		match := false
		switch branch.Cmp {
		case "==":
			match = left == right
		case "!=":
			match = left != right
		}
		if match {
			return g.evaluate(branch.Body)
		}
	}
	return nil
}

func (g *Graph) evalInclude(inc Include) error {
	path := g.vars.Expand(inc.Path)

	// Pattern discovery: include {path}/cvfile as {path}
	if strings.Contains(path, "{") {
		return g.evalPatternInclude(path, inc.Alias)
	}

	// Resolve path relative to current scope
	if g.scopePrefix != "" {
		path = filepath.Join(g.scopePrefix, path)
	}

	return g.doInclude(path, inc.Alias)
}

func (g *Graph) evalPatternInclude(pattern, _ string) error {
	// Replace {name} with * for globbing
	globPattern := pattern
	for {
		start := strings.IndexByte(globPattern, '{')
		if start < 0 {
			break
		}
		end := strings.IndexByte(globPattern[start:], '}')
		if end < 0 {
			break
		}
		globPattern = globPattern[:start] + "*" + globPattern[start+end+1:]
	}

	if g.scopePrefix != "" {
		globPattern = filepath.Join(g.scopePrefix, globPattern)
	}

	matches, err := g.vars.glob(globPattern)
	if err != nil {
		return fmt.Errorf("include glob %q: %w", globPattern, err)
	}

	for _, match := range matches {
		dir := filepath.Dir(match)
		// Strip scopePrefix to get the alias
		alias := dir
		if g.scopePrefix != "" {
			alias, _ = filepath.Rel(g.scopePrefix, dir)
		}
		if err := g.doInclude(match, alias); err != nil {
			return err
		}
	}
	return nil
}

func (g *Graph) doInclude(path, alias string) error {
	oldSource := g.vars.source
	g.vars.source = path
	defer func() { g.vars.source = oldSource }()
	f, err := os.Open(path)
	if err != nil {
		// Try embedded stdlib
		if ef, embedErr := stdlibFS.Open(path); embedErr == nil {
			defer ef.Close()
			ast, parseErr := Parse(ef)
			if parseErr != nil {
				return fmt.Errorf("parsing %s: %w", path, parseErr)
			}
			if alias == "" {
				return g.evaluate(ast.Stmts)
			}
			return g.evalScopedInclude(path, alias, ast)
		}
		return fmt.Errorf("cannot open %s: %w", path, err)
	}
	defer f.Close()
	g.family.includes = append(g.family.includes, path)

	ast, err := Parse(f)
	if err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}

	if alias == "" {
		// Unscoped include — paste directly into current scope
		return g.evaluate(ast.Stmts)
	}

	return g.evalScopedInclude(path, alias, ast)
}

func (g *Graph) evalScopedInclude(path, alias string, ast *File) error {
	parentVars := g.vars
	parentPrefix := g.scopePrefix

	childVars := parentVars.Clone()
	parentSnapshot := parentVars.Snapshot()

	g.vars = childVars
	g.scopePrefix = filepath.Dir(path)
	if g.scopePrefix == "." {
		g.scopePrefix = alias
	}

	err := g.evaluate(ast.Stmts)

	// Export child-set variables as alias.varname to parent
	childSnapshot := childVars.Snapshot()
	for k, v := range childSnapshot {
		if old, exists := parentSnapshot[k]; !exists || old != v {
			parentVars.Set(alias+"."+k, v)
		}
	}

	// Restore parent scope
	g.vars = parentVars
	g.scopePrefix = parentPrefix

	return err
}

// Resolve finds the rule for a given target, including pattern matching.
func (g *Graph) Resolve(target string) (*resolvedRule, error) {
	return g.resolve(target, map[string]bool{g.qualified(target): true})
}

func (g *Graph) resolve(target string, stack map[string]bool) (*resolvedRule, error) {
	// Check explicit rules first (match against any target in the group)
	for i := range g.rules {
		for _, t := range g.rules[i].targets {
			if t == target {
				return &g.rules[i], nil
			}
		}
	}

	// A recipe pattern applies when each prerequisite exists or some
	// rule, explicit or pattern, can build it. A pattern with no recipe
	// is only extra prerequisites: it is always merged and never
	// suppresses a producer. Two viable recipes is an error, and so is
	// more than one recipe when none of them can be supplied.
	hits := g.patternMatches(target)
	var producers []patternMatch
	for _, h := range hits {
		if len(g.patterns[h.index].recipe) > 0 {
			producers = append(producers, h)
		}
	}
	// A sole producer must run even when it has a missing input. Let the
	// normal build identify that input instead of hiding the producer.
	chosen := -1
	if len(producers) == 1 {
		chosen = producers[0].index
	}
	if len(producers) > 1 {
		var viable []int
		for _, h := range producers {
			if g.canBuildAll(h.prereqs, h.orderOnly, stack) {
				viable = append(viable, h.index)
			}
		}
		if len(viable) != 1 {
			return nil, fmt.Errorf("ambiguous pattern rules for %q: multiple rules have recipes", target)
		}
		chosen = viable[0]
	}
	var merged *resolvedRule
	for _, h := range hits {
		pr := &g.patterns[h.index]
		if len(pr.recipe) > 0 && h.index != chosen {
			continue
		}
		captures, prereqs, orderOnly := h.captures, h.prereqs, h.orderOnly
		if merged == nil {
			// First match — initialise with targets
			var targets []string
			for _, tp2 := range pr.targetPatterns {
				targets = append(targets, tp2.Expand(captures))
			}
			merged = &resolvedRule{
				target:           targets[0],
				targets:          targets,
				prereqs:          prereqs,
				orderOnlyPrereqs: orderOnly,
			}
		} else {
			// Subsequent match — merge prerequisites
			merged.prereqs = append(merged.prereqs, prereqs...)
			merged.orderOnlyPrereqs = append(merged.orderOnlyPrereqs, orderOnly...)
		}

		if len(pr.recipe) > 0 {
			merged.isTask = pr.isTask
			merged.once = pr.once
			merged.portable = pr.portable
			// Expand captures in recipe
			var recipe []string
			for _, line := range pr.recipe {
				recipe = append(recipe, substituteCaptures(line, captures))
			}

			// Expand captures in fingerprint command
			fp := substituteCaptures(pr.fingerprint, captures)

			// Expand captures in scan command too.
			scanCmd := substituteCaptures(pr.scan, captures)

			// Expand captures in writes spec.
			writes := substituteCaptures(pr.writes, captures)

			merged.recipe = recipe
			merged.keep = pr.keep
			merged.fingerprint = fp
			merged.depsFormat = pr.depsFormat
			merged.scan = scanCmd
			merged.scanFormat = pr.scanFormat
			merged.writes = writes
			merged.reads = pr.reads
			merged.pool = pr.pool
			merged.needs = pr.needs
			merged.preempt = pr.preempt
			merged.gate = pr.gate
			merged.until = pr.until
			merged.gateTimeout = pr.gateTimeout
			merged.floor = pr.floor
			merged.gate = substituteCaptures(pr.gate, captures)
			merged.until = substituteCaptures(pr.until, captures)
			merged.stem = h.stem
			merged.captures = copyCaptures(captures)
			merged.key = pr.key
		}

	}
	if merged != nil {
		return merged, nil
	}

	// Check if the target exists as a file (leaf node)
	if fileExists(target) {
		return &resolvedRule{input: true, target: target, targets: []string{target}}, nil
	}

	return nil, fmt.Errorf("no rule to build %q", target)
}

// HasRuleFor reports whether the graph contains a rule (explicit or
// pattern) that produces the given path. Unlike Resolve, it does NOT
// fall back to "file exists" — the question is strictly "is this an
// in-graph target?" The answer drives the §11 verification check for
// undeclared reads of paths this build also produces (a latent ordering
// race).
func (g *Graph) HasRuleFor(path string) bool {
	for i := range g.rules {
		for _, t := range g.rules[i].targets {
			if t == path {
				return true
			}
		}
	}
	for _, pr := range g.patterns {
		for _, tp := range pr.targetPatterns {
			if _, ok := tp.Match(path); ok {
				return true
			}
		}
	}
	return false
}

// patternMatch is one pattern rule whose target pattern matches a path.
type patternMatch struct {
	stem      string
	index     int
	captures  map[string]string
	prereqs   []string
	orderOnly []string
}

func (g *Graph) patternMatches(target string) []patternMatch {
	var hits []patternMatch
	for i := range g.patterns {
		pr := &g.patterns[i]
		for _, tp := range pr.targetPatterns {
			captures, ok := tp.Match(target)
			if !ok {
				continue
			}
			var prereqs []string
			for _, pp := range pr.prereqPatterns {
				prereqs = append(prereqs, pp.Expand(captures))
			}
			var orderOnly []string
			for _, pp := range pr.orderOnlyPrereqPatterns {
				orderOnly = append(orderOnly, pp.Expand(captures))
			}
			h := patternMatch{index: i, captures: captures, prereqs: prereqs, orderOnly: orderOnly}
			if len(tp.Captures) > 0 {
				h.stem = captures[tp.Captures[0]]
			}
			hits = append(hits, h)
			break
		}
	}
	return hits
}

// Check candidates with the same resolution as execution, including
// explicit rules, merged edges, ordering constraints and configurations.
func (g *Graph) canBuildAll(normal, orderOnly []string, stack map[string]bool) bool {
	for _, list := range [][]string{normal, orderOnly} {
		for _, p := range list {
			if !g.canProduce(p, stack) {
				return false
			}
		}
	}
	return true
}

func (g *Graph) canProduce(target string, stack map[string]bool) bool {
	var requires []string
	if name, configs, ok := g.configuredRequest(target); ok {
		view, err := g.configured(configs)
		if err != nil {
			return false
		}
		if view != g {
			requires = view.requirementsBefore(name)
		}
		g, target = view, name
	}
	id := g.qualified(target)
	if stack[id] {
		return false
	}
	stack[id] = true
	defer delete(stack, id)
	r, err := g.resolve(target, stack)
	return err == nil && g.canBuildAll(append(requires, r.prereqs...), r.orderOnlyPrereqs, stack)
}

// substituteCaptures replaces {name} with the capture. ${name} is left
// alone so it expands as the variable, the same as $name.
func substituteCaptures(s string, captures map[string]string) string {
	for k, v := range captures {
		needle := "{" + k + "}"
		var b strings.Builder
		rest := s
		for {
			i := strings.Index(rest, needle)
			if i < 0 {
				b.WriteString(rest)
				break
			}
			if i > 0 && rest[i-1] == '$' {
				b.WriteString(rest[:i+len(needle)])
				rest = rest[i+len(needle):]
				continue
			}
			b.WriteString(rest[:i])
			b.WriteString(v)
			rest = rest[i+len(needle):]
		}
		s = b.String()
	}
	return s
}

func copyCaptures(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// PrintGraph prints the dependency subgraph rooted at the given targets as DOT.
func (g *Graph) PrintGraph(targets []string) error {
	return g.WriteGraph(os.Stdout, targets)
}

// WriteGraph is PrintGraph to w. It resolves only: no recipe, scan or
// fingerprint runs.
func (g *Graph) WriteGraph(w io.Writer, targets []string) error {
	fmt.Fprintln(w, "digraph cv {")
	fmt.Fprintln(w, "  rankdir=LR;")
	visited := map[string]bool{}
	for _, t := range targets {
		if err := g.writeGraph(w, t, visited, true); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, "}")
	return nil
}

func (g *Graph) writeGraph(w io.Writer, target string, visited map[string]bool, entering bool) error {
	if name, configs, ok := g.configuredRequest(target); ok {
		view, err := g.configured(configs)
		if err != nil {
			return err
		}
		entering = entering || view != g
		g, target = view, name
	}
	id := g.qualified(target)
	if visited[id] {
		return nil
	}
	visited[id] = true
	rule, err := g.Resolve(target)
	if err != nil {
		return err
	}
	if rule.isTask {
		fmt.Fprintf(w, "  %q [shape=box];\n", id)
	}
	var deps []string
	if entering {
		deps = g.requirementsBefore(target)
	}
	deps = append(deps, rule.prereqs...)
	deps = append(deps, rule.orderOnlyPrereqs...)
	for _, p := range deps {
		child := g.qualified(p)
		if name, configs, ok := g.configuredRequest(p); ok {
			child = name + ":" + strings.Join(configs, "+")
		}
		fmt.Fprintf(w, "  %q -> %q;\n", id, child)
		if err := g.writeGraph(w, p, visited, false); err != nil {
			return err
		}
	}

	return nil
}

// DefaultTarget returns the first explicit non-task target.
func (g *Graph) DefaultTarget() string {
	for _, r := range g.rules {
		if !r.isTask {
			return r.target
		}
	}
	if len(g.rules) > 0 {
		return g.rules[0].target
	}
	return ""
}

// Targets returns all explicit target names (including tasks).
func (g *Graph) Targets() []string {
	seen := map[string]bool{}
	var targets []string
	for _, r := range g.rules {
		for _, t := range r.targets {
			if !seen[t] {
				seen[t] = true
				targets = append(targets, t)
			}
		}
	}
	return targets
}

// Tasks returns all task target names (without the ! prefix).
func (g *Graph) Tasks() []string {
	var tasks []string
	for _, r := range g.rules {
		if r.isTask {
			tasks = append(tasks, r.target)
		}
	}
	return tasks
}

// ConfigNames returns all defined config names.
func (g *Graph) ConfigNames() []string {
	var names []string
	for name := range g.configs {
		names = append(names, name)
	}
	return names
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// absPath is path made absolute, or "" for "".
func absPath(path string) string {
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

func (r *resolvedRule) checkPortable() error {
	if r.gate != "" || r.once || (!r.portable && (len(r.recipe) > 0 || r.scan != "" || r.fingerprint != "")) {
		return fmt.Errorf("rule %q cannot run on a runner; mark portable recipes [portable] and keep gates and [once] local", r.target)
	}
	return nil
}

// CheckPortable checks the resolved closure before a whole goal leaves the
// coordinator and again before execution on the runner.
func (g *Graph) CheckPortable(targets []string) error {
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
		r, err := g.Resolve(target)
		if err != nil {
			return err
		}
		if goal && !r.portable {
			return fmt.Errorf("goal %q must be marked [portable] to run on a runner", target)
		}
		id := g.qualified(target)
		if seen[id] {
			return nil
		}
		seen[id] = true
		if err := r.checkPortable(); err != nil {
			return err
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
	for _, target := range targets {
		if err := visit(g, target, true); err != nil {
			return err
		}
	}
	return nil
}
