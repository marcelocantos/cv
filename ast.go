// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

// Node is the interface for all AST nodes.
type Node interface {
	node()
}

// File represents a parsed cvfile.
type File struct {
	Stmts []Node
	// Path is the file the statements were read from, when known; a floor
	// is checked against that file as committed (impatience.go).
	Path string
}

// VarAssign represents a variable assignment: name = value, name += value, lazy name = value.
type VarAssign struct {
	Name  string
	Op    AssignOp
	Value string
	Lazy  bool
	Line  int
}

type AssignOp int

const (
	OpSet     AssignOp = iota // =
	OpAppend                  // +=
	OpCondSet                 // ?=
)

// Rule represents a build rule: targets: prerequisites \n recipe.
type Rule struct {
	Targets          []string
	Prereqs          []string
	OrderOnlyPrereqs []string // after |
	Recipe           []string
	IsTask           bool   // ! prefix
	Keep             bool   // [keep] annotation
	Once             bool   // [once] annotation — a task that is done once per input state
	Pool             string // [pool: <name>] annotation — machine-wide concurrency limit
	Needs            string // [needs: <spec>] annotation — required free machine capacity (e.g. mem=8G cpu=4)
	Preempt          string // [preempt: kill | pause | never] annotation — default "never"
	Fingerprint      string // [fingerprint: command] for non-file artifacts
	DepsFormat       string // [deps: <format>] — gcc, makefile, etc.
	Scan             string // [scan: <command>] — cheap pre-pass producing schedulable soft edges
	ScanFormat       string // [scan-format: <format>] — defaults to "gcc"
	Writes           string // [writes: <spec>] — e.g. "manifest path/to/manifest" or "trace"
	Reads            string // [reads: <glob>...] — declared read envelope (whitespace-separated globs)
	Gate             string // [gate: "<prompt>"] — the owner answers before the recipe runs
	Until            string // [until: <check>] — passes the gate when the check succeeds
	GateTimeout      string // [gate-timeout: <duration>] — an unanswered gate stops after this
	Floor            string // [floor: <duration> "<reason>"] — the least the recipe needs, and why
	Line             int
}

// Include represents an include directive.
type Include struct {
	Path  string
	Alias string // "as foo" scoping
	Line  int
}

// Conditional represents if/elif/else/end blocks.
type Conditional struct {
	Branches []CondBranch
	Line     int
}

type CondBranch struct {
	Op    string // "if", "elif", "else"
	Left  string
	Cmp   string // "==", "!="
	Right string
	Body  []Node
}

// FuncDef represents a user-defined function: fn name(params): return expr.
type FuncDef struct {
	Name   string
	Params []string // parameter names
	Body   string   // the return expression
	Line   int
}

// ConfigDef represents a build config declaration: config name: ...
type ConfigDef struct {
	Name     string
	Excludes []string    // mutually exclusive configs
	Requires []string    // targets that must be built before any :config build
	Vars     []VarAssign // variable overrides
	Line     int
}

// Loop represents a for loop: for var in list: ... end
type Loop struct {
	Var  string // loop variable name
	List string // list expression (unexpanded)
	Body []Node // statements to repeat
	Line int
}

func (VarAssign) node()   {}
func (Rule) node()        {}
func (Include) node()     {}
func (Conditional) node() {}
func (FuncDef) node()     {}
func (ConfigDef) node()   {}
func (Loop) node()        {}
