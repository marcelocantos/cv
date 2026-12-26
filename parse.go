// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// Parse parses an cvfile from a reader.
func Parse(r io.Reader) (*File, error) {
	// Read all lines upfront so we can peek/backtrack.
	var rawLines []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		rawLines = append(rawLines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	// Join line continuations: lines ending with \ are merged with the next.
	var lines []string
	for i := 0; i < len(rawLines); i++ {
		line := rawLines[i]
		for strings.HasSuffix(line, "\\") && i+1 < len(rawLines) {
			line = line[:len(line)-1] + rawLines[i+1]
			i++
		}
		lines = append(lines, line)
	}

	p := &parser{lines: lines}
	stmts, err := p.parseBlock(false)
	if err != nil {
		return nil, err
	}
	return &File{Stmts: stmts}, nil
}

type parser struct {
	lines []string
	pos   int
}

func (p *parser) peek() (string, bool) {
	if p.pos >= len(p.lines) {
		return "", false
	}
	return p.lines[p.pos], true
}

func (p *parser) next() (string, int, bool) {
	if p.pos >= len(p.lines) {
		return "", 0, false
	}
	line := p.lines[p.pos]
	lineNum := p.pos + 1
	p.pos++
	return line, lineNum, true
}

func (p *parser) parseBlock(inConditional bool) ([]Node, error) {
	var stmts []Node
	for {
		line, ok := p.peek()
		if !ok {
			break
		}
		trimmed := strings.TrimSpace(line)

		// Skip empty lines and full-line comments
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			p.pos++
			continue
		}

		// Strip inline comments
		if idx := strings.Index(trimmed, " #"); idx >= 0 {
			trimmed = strings.TrimRight(trimmed[:idx], " \t")
		}

		// End of conditional block
		if inConditional && (trimmed == "end" || trimmed == "else" || strings.HasPrefix(trimmed, "elif ")) {
			break
		}

		// Indented line outside a rule
		if line[0] == ' ' || line[0] == '\t' {
			if inConditional {
				// Inside a conditional, indented lines are the body
				trimmed = strings.TrimSpace(line)
			} else {
				return nil, fmt.Errorf("line %d: unexpected indented line outside a rule", p.pos+1)
			}
		}

		node, err := p.parseStatement(trimmed, inConditional)
		if err != nil {
			return nil, err
		}
		if node != nil {
			stmts = append(stmts, node)
		}
	}
	return stmts, nil
}

func (p *parser) parseStatement(trimmed string, inBlock bool) (Node, error) {
	_, lineNum, _ := p.next() // consume the line

	// Include
	if strings.HasPrefix(trimmed, "include ") {
		n, err := parseInclude(trimmed, lineNum)
		return n, err
	}

	// Conditional
	if strings.HasPrefix(trimmed, "if ") {
		return p.parseConditional(trimmed, lineNum)
	}

	// Function definition
	if strings.HasPrefix(trimmed, "fn ") {
		return p.parseFuncDef(trimmed, lineNum)
	}

	// Config definition
	if strings.HasPrefix(trimmed, "config ") && strings.HasSuffix(trimmed, ":") {
		return p.parseConfigDef(trimmed, lineNum, !inBlock)
	}

	// Loop
	if strings.HasPrefix(trimmed, "for ") && strings.HasSuffix(trimmed, ":") {
		return p.parseLoop(trimmed, lineNum)
	}

	// Lazy variable
	if rest, ok := strings.CutPrefix(trimmed, "lazy "); ok {
		if name, value, ok := parseAssign(rest); ok {
			if containsVarRef(value, name) {
				return nil, fmt.Errorf("line %d: recursive definition: %s references itself", lineNum, name)
			}
			return VarAssign{Name: name, Op: OpSet, Value: value, Lazy: true, Line: lineNum}, nil
		}
	}

	// Variable assignment
	if name, value, ok := parseAssign(trimmed); ok {
		if containsVarRef(value, name) {
			return nil, fmt.Errorf("line %d: recursive definition: %s references itself", lineNum, name)
		}
		return VarAssign{Name: name, Op: OpSet, Value: value, Line: lineNum}, nil
	}
	if name, value, ok := parseAppend(trimmed); ok {
		return VarAssign{Name: name, Op: OpAppend, Value: value, Line: lineNum}, nil
	}
	if name, value, ok := parseCondAssign(trimmed); ok {
		return VarAssign{Name: name, Op: OpCondSet, Value: value, Line: lineNum}, nil
	}

	// Rule or task. The human-gate annotations are taken out first: their
	// values are free text, so they are matched with quotes and nested
	// brackets in mind, which the simpler annotations below are not.
	header, gate, err := extractGateAnnotations(trimmed)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", lineNum, err)
	}
	if isTask, keep, once, fingerprint, depsFormat, scan, scanFormat, writes, reads, pool, needs, preempt, targets, prereqs, orderOnly, targetQ, prereqQ, orderQ, portable, ok := parseRuleHeader(header); ok {
		// Every annotation cv knows has been taken out of the targets by
		// now; a bracket left over is one it does not, and would
		// otherwise become a target of that name (🎯T2.7).
		for _, t := range targets {
			if strings.HasPrefix(t, "[") {
				return nil, fmt.Errorf("line %d: unknown annotation %s (cv knows %s)", lineNum, t, knownAnnotations)
			}
		}
		ruleLabel := strings.Join(targets, " ")
		for _, pat := range append(append([]string{}, targets...), append(prereqs, orderOnly...)...) {
			if err := reservedCapture(pat, ruleLabel); err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNum, err)
			}
		}
		recipe := p.parseRecipe()
		return Rule{
			Portable:         portable,
			Gate:             gate.prompt,
			Until:            gate.until,
			GateTimeout:      gate.timeout,
			Targets:          targets,
			Prereqs:          prereqs,
			OrderOnlyPrereqs: orderOnly,
			TargetQuoted:     targetQ,
			PrereqQuoted:     prereqQ,
			OrderQuoted:      orderQ,
			Recipe:           recipe,
			IsTask:           isTask,
			Keep:             keep,
			Once:             once,
			Fingerprint:      fingerprint,
			DepsFormat:       depsFormat,
			Scan:             scan,
			ScanFormat:       scanFormat,
			Writes:           writes,
			Reads:            reads,
			Pool:             pool,
			Needs:            needs,
			Preempt:          preempt,
			Line:             lineNum,
		}, nil
	}

	return nil, fmt.Errorf("line %d: unrecognized syntax: %s", lineNum, trimmed)
}

func (p *parser) parseFuncDef(line string, lineNum int) (Node, error) {
	// fn name(param1, param2):
	rest := strings.TrimPrefix(line, "fn ")

	parenOpen := strings.IndexByte(rest, '(')
	parenClose := strings.IndexByte(rest, ')')
	if parenOpen < 0 || parenClose < 0 || parenClose < parenOpen {
		return nil, fmt.Errorf("line %d: invalid function definition: %s", lineNum, line)
	}

	name := strings.TrimSpace(rest[:parenOpen])
	paramStr := rest[parenOpen+1 : parenClose]

	var params []string
	for _, p := range strings.Split(paramStr, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			params = append(params, p)
		}
	}

	// Read indented body lines, looking for "return ..."
	var body string
	for {
		bodyLine, ok := p.peek()
		if !ok {
			break
		}
		if bodyLine == "" {
			p.pos++
			continue
		}
		if bodyLine[0] != ' ' && bodyLine[0] != '\t' {
			break
		}
		p.pos++
		trimmed := strings.TrimSpace(bodyLine)
		if after, ok := strings.CutPrefix(trimmed, "return "); ok {
			body = strings.TrimSpace(after)
		}
	}

	if body == "" {
		return nil, fmt.Errorf("line %d: function %q has no return statement", lineNum, name)
	}

	return FuncDef{Name: name, Params: params, Body: body, Line: lineNum}, nil
}

func (p *parser) parseConfigDef(line string, lineNum int, closeWithEnd bool) (Node, error) {
	// config name:
	name := strings.TrimSuffix(strings.TrimPrefix(line, "config "), ":")
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("line %d: config requires a name", lineNum)
	}

	cfg := ConfigDef{Name: name, Line: lineNum}

	// Read indented body lines
	for {
		bodyLine, ok := p.peek()
		if !ok {
			break
		}
		if bodyLine == "" {
			p.pos++
			continue
		}
		if bodyLine[0] != ' ' && bodyLine[0] != '\t' {
			break
		}
		p.pos++
		trimmed := strings.TrimSpace(bodyLine)
		if trimmed == "" {
			continue
		}

		if rest, ok := strings.CutPrefix(trimmed, "excludes "); ok {
			cfg.Excludes = append(cfg.Excludes, strings.Fields(rest)...)
		} else if rest, ok := strings.CutPrefix(trimmed, "requires "); ok {
			cfg.Requires = append(cfg.Requires, strings.Fields(rest)...)
		} else if vname, value, ok := parseAssign(trimmed); ok {
			cfg.Vars = append(cfg.Vars, VarAssign{Name: vname, Op: OpSet, Value: value})
		} else if vname, value, ok := parseAppend(trimmed); ok {
			cfg.Vars = append(cfg.Vars, VarAssign{Name: vname, Op: OpAppend, Value: value})
		} else if vname, value, ok := parseCondAssign(trimmed); ok {
			cfg.Vars = append(cfg.Vars, VarAssign{Name: vname, Op: OpCondSet, Value: value})
		} else {
			return nil, fmt.Errorf("line %d: unrecognized config property: %s", p.pos, trimmed)
		}
	}

	// README and docs/why-cv.md close a config with end, the same word a
	// conditional and a loop use. A config that ends at the next
	// statement has no end, and that stays valid. Inside a conditional
	// or a loop, end belongs to that block, so it is left for them.
	if closeWithEnd {
		if term, ok := p.peek(); ok && strings.TrimSpace(term) == "end" {
			p.pos++
		}
	}

	return cfg, nil
}

func (p *parser) parseLoop(line string, lineNum int) (Node, error) {
	// for var in list:
	inner := strings.TrimSuffix(strings.TrimPrefix(line, "for "), ":")
	varName, listExpr, ok := strings.Cut(inner, " in ")
	if !ok {
		return nil, fmt.Errorf("line %d: invalid for loop syntax: %s", lineNum, line)
	}
	varName = strings.TrimSpace(varName)
	listExpr = strings.TrimSpace(listExpr)
	if varName == "" || listExpr == "" {
		return nil, fmt.Errorf("line %d: for loop requires variable and list: %s", lineNum, line)
	}

	body, err := p.parseBlock(true)
	if err != nil {
		return nil, err
	}

	// Consume "end" terminator
	termLine, ok := p.peek()
	if !ok {
		return nil, fmt.Errorf("line %d: unexpected end of file in for loop", lineNum)
	}
	if strings.TrimSpace(termLine) != "end" {
		return nil, fmt.Errorf("line %d: expected 'end' to close for loop, got: %s", p.pos+1, strings.TrimSpace(termLine))
	}
	p.pos++

	return Loop{Var: varName, List: listExpr, Body: body, Line: lineNum}, nil
}

func (p *parser) parseRecipe() []string {
	var lines []string
	indent := ""
	for {
		line, ok := p.peek()
		if !ok {
			break
		}
		if line == "" {
			p.pos++
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			break
		}
		p.pos++
		if indent == "" {
			// First recipe line sets the base indentation.
			indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		}
		lines = append(lines, strings.TrimPrefix(line, indent))
	}
	return lines
}

func (p *parser) parseConditional(line string, lineNum int) (Node, error) {
	cond := Conditional{Line: lineNum}
	branch, err := parseCondExpr(line)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", lineNum, err)
	}

	for {
		body, err := p.parseBlock(true)
		if err != nil {
			return nil, err
		}
		branch.Body = body
		cond.Branches = append(cond.Branches, branch)

		termLine, ok := p.peek()
		if !ok {
			return nil, fmt.Errorf("line %d: unexpected end of file in conditional", lineNum)
		}
		termTrimmed := strings.TrimSpace(termLine)
		p.pos++ // consume the terminator

		if termTrimmed == "end" {
			break
		}

		branch, err = parseCondExpr(termTrimmed)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", p.pos, err)
		}
	}

	return cond, nil
}

func parseAssign(line string) (string, string, bool) {
	for i := 0; i < len(line); i++ {
		if line[i] == '=' && (i == 0 || line[i-1] != '+' && line[i-1] != '!' && line[i-1] != '?') {
			prefix := line[:i]
			if strings.ContainsRune(prefix, ':') {
				return "", "", false
			}
			name := strings.TrimSpace(prefix)
			value := strings.TrimSpace(line[i+1:])
			if isValidVarName(name) {
				return name, value, true
			}
			return "", "", false
		}
	}
	return "", "", false
}

func parseCondAssign(line string) (string, string, bool) {
	idx := strings.Index(line, "?=")
	if idx < 0 {
		return "", "", false
	}
	prefix := line[:idx]
	if strings.ContainsRune(prefix, ':') {
		return "", "", false
	}
	name := strings.TrimSpace(prefix)
	value := strings.TrimSpace(line[idx+2:])
	if isValidVarName(name) {
		return name, value, true
	}
	return "", "", false
}

func parseAppend(line string) (string, string, bool) {
	idx := strings.Index(line, "+=")
	if idx < 0 {
		return "", "", false
	}
	prefix := line[:idx]
	if strings.ContainsRune(prefix, ':') {
		return "", "", false
	}
	name := strings.TrimSpace(prefix)
	value := strings.TrimSpace(line[idx+2:])
	if isValidVarName(name) {
		return name, value, true
	}
	return "", "", false
}

// knownAnnotations lists the rule annotations the parser accepts, for
// the error that names one it does not.
const knownAnnotations = "[fingerprint:], [deps:], [scan:], [scan-format:], [writes:], [reads:], [pool:], [needs:], [preempt:], [keep], [once], [portable], [gate:], [until:] and [gate-timeout:]"

func parseRuleHeader(line string) (isTask, keep, once bool, fingerprint, depsFormat, scan, scanFormat, writes, reads, pool, needs, preempt string, targets, prereqs, orderOnlyPrereqs []string, targetQuoted, prereqQuoted, orderQuoted []bool, portable, ok bool) {
	if strings.HasPrefix(line, "!") {
		isTask = true
		line = line[1:]
	}

	// Find the rule-separating colon, skipping colons inside [...] brackets
	colonIdx := -1
	depth := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '[':
			depth++
		case ']':
			depth--
		case ':':
			if depth == 0 {
				colonIdx = i
				goto found
			}
		}
	}
found:
	if colonIdx < 0 {
		return false, false, false, "", "", "", "", "", "", "", "", "", nil, nil, nil, nil, nil, nil, false, false
	}

	targetStr := strings.TrimSpace(line[:colonIdx])
	prereqStr := strings.TrimSpace(line[colonIdx+1:])

	if targetStr == "" {
		return false, false, false, "", "", "", "", "", "", "", "", "", nil, nil, nil, nil, nil, nil, false, false
	}

	// Extract [fingerprint: ...] annotation
	if idx := strings.Index(targetStr, "[fingerprint:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			fingerprint = strings.TrimSpace(targetStr[idx+len("[fingerprint:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [deps: <format>] annotation
	if idx := strings.Index(targetStr, "[deps:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			depsFormat = strings.TrimSpace(targetStr[idx+len("[deps:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [scan-format: <format>] annotation (must be checked before
	// [scan: …] so the longer key wins).
	if idx := strings.Index(targetStr, "[scan-format:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			scanFormat = strings.TrimSpace(targetStr[idx+len("[scan-format:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [scan: <command>] annotation
	if idx := strings.Index(targetStr, "[scan:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			scan = strings.TrimSpace(targetStr[idx+len("[scan:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [writes: <spec>] annotation (e.g. "manifest path/to/manifest"
	// or "trace"). The recipe produces a set of outputs not known
	// statically; cv reads them post-run (DESIGN.md §11).
	if idx := strings.Index(targetStr, "[writes:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			writes = strings.TrimSpace(targetStr[idx+len("[writes:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [reads: <glob>...] — declared read envelope (DESIGN.md §11).
	if idx := strings.Index(targetStr, "[reads:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			reads = strings.TrimSpace(targetStr[idx+len("[reads:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [pool: <name>] — the machine-wide pool whose slot the recipe
	// holds while it runs (DESIGN.md §12).
	if idx := strings.Index(targetStr, "[pool:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			pool = strings.TrimSpace(targetStr[idx+len("[pool:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [needs: <spec>] — machine capacity required before starting
	// the recipe (e.g. [needs: mem=8G cpu=4]).
	if idx := strings.Index(targetStr, "[needs:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			needs = strings.TrimSpace(targetStr[idx+len("[needs:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Extract [preempt: kill | pause | never] — whether higher-priority
	// work may pause or stop this recipe.
	if idx := strings.Index(targetStr, "[preempt:"); idx >= 0 {
		end := strings.Index(targetStr[idx:], "]")
		if end >= 0 {
			preempt = strings.TrimSpace(targetStr[idx+len("[preempt:") : idx+end])
			targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+end+1:])
		}
	}

	// Check for [keep] annotation
	if idx := strings.Index(targetStr, "[keep]"); idx >= 0 {
		keep = true
		targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+len("[keep]"):])
	}

	// Check for [once] annotation
	if idx := strings.Index(targetStr, "[once]"); idx >= 0 {
		once = true
		targetStr = strings.TrimSpace(targetStr[:idx] + targetStr[idx+len("[once]"):])
	}

	targets, targetQuoted = scannedTexts(scanWords(targetStr))
	for i, target := range targets {
		if target == "[portable]" && !targetQuoted[i] {
			portable = true
			targets = append(targets[:i], targets[i+1:]...)
			targetQuoted = append(targetQuoted[:i], targetQuoted[i+1:]...)
			break
		}
	}

	// A top-level | separates order-only prerequisites. A | inside double
	// quotes or a $[function] is part of that word. An apostrophe is not a quote.
	normalStr, orderOnlyStr := cutOrderOnly(prereqStr)
	prereqs, prereqQuoted = scannedTexts(scanWords(normalStr))
	orderOnlyPrereqs, orderQuoted = scannedTexts(scanWords(orderOnlyStr))

	return isTask, keep, once, fingerprint, depsFormat, scan, scanFormat, writes, reads, pool, needs, preempt, targets, prereqs, orderOnlyPrereqs, targetQuoted, prereqQuoted, orderQuoted, portable, true
}

func parseInclude(line string, lineNum int) (Node, error) {
	rest := strings.TrimPrefix(line, "include ")
	parts := splitRuleWords(rest)
	if len(parts) == 0 {
		return nil, fmt.Errorf("line %d: include requires a path", lineNum)
	}

	inc := Include{Path: parts[0], Line: lineNum}
	if len(parts) >= 3 && parts[1] == "as" {
		inc.Alias = parts[2]
	}
	return inc, nil
}

func parseCondExpr(line string) (CondBranch, error) {
	if line == "else" {
		return CondBranch{Op: "else"}, nil
	}

	var rest, op string
	if after, ok := strings.CutPrefix(line, "if "); ok {
		rest, op = after, "if"
	} else if after, ok := strings.CutPrefix(line, "elif "); ok {
		rest, op = after, "elif"
	} else {
		return CondBranch{}, fmt.Errorf("expected if/elif/else, got: %s", line)
	}

	if parts := strings.SplitN(rest, " == ", 2); len(parts) == 2 {
		return CondBranch{Op: op, Left: strings.TrimSpace(parts[0]), Cmp: "==", Right: strings.TrimSpace(parts[1])}, nil
	}
	if parts := strings.SplitN(rest, " != ", 2); len(parts) == 2 {
		return CondBranch{Op: op, Left: strings.TrimSpace(parts[0]), Cmp: "!=", Right: strings.TrimSpace(parts[1])}, nil
	}

	return CondBranch{}, fmt.Errorf("expected comparison (== or !=), got: %s", rest)
}

func isValidVarName(name string) bool {
	if name == "" {
		return false
	}
	for i, c := range name {
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c == '{' || c == '}') {
				return false
			}
		}
	}
	return true
}

// containsVarRef reports whether value contains a variable reference to name,
// i.e. $name (followed by non-identifier or end) or ${name}.
func containsVarRef(value, name string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] != '$' {
			continue
		}
		i++
		if i >= len(value) {
			break
		}
		switch {
		case value[i] == '{':
			end := strings.IndexByte(value[i:], '}')
			if end >= 0 && value[i+1:i+end] == name {
				return true
			}
		case isIdentStart(value[i]):
			start := i
			for i < len(value) && isIdentCont(value[i]) {
				i++
			}
			if value[start:i] == name {
				return true
			}
			i-- // loop will increment
		}
	}
	return false
}

// gateAnnotations are a rule's human-gate annotations (DESIGN.md §12, "Human gates").
type gateAnnotations struct {
	prompt  string // [gate: "<prompt>"]
	until   string // [until: <check>]
	timeout string // [gate-timeout: <duration>]
	seen    bool   // any of them appeared
}

// extractGateAnnotations removes [gate: …], [until: …] and
// [gate-timeout: …] from the target side of a rule header and returns the
// header without them. A value ends at the bracket that closes the
// annotation, skipping brackets inside quotes and nested pairs, so
// `[until: [ -r "$$HOME/x" ]]` and `[gate: "Ship [beta]?"]` both work.
// A line that is not a rule header comes back unchanged.
func extractGateAnnotations(line string) (string, gateAnnotations, error) {
	var g gateAnnotations
	for _, key := range []string{"[gate:", "[until:", "[gate-timeout:"} {
		for {
			colon := ruleColon(line)
			idx := strings.Index(line, key)
			if idx < 0 || (colon >= 0 && idx > colon) {
				break
			}
			end := closingBracket(line[idx:])
			if end < 0 {
				return line, g, fmt.Errorf("%s has no closing ']'", key)
			}
			value := strings.TrimSpace(line[idx+len(key) : idx+end])
			line = strings.TrimRight(line[:idx], " \t") + " " + strings.TrimLeft(line[idx+end+1:], " \t")
			line = strings.TrimSpace(line)
			g.seen = true
			switch key {
			case "[gate:":
				if g.prompt != "" {
					return line, g, fmt.Errorf("a rule has one [gate:]")
				}
				g.prompt = unquote(value)
				if g.prompt == "" {
					return line, g, fmt.Errorf("[gate:] needs a prompt, e.g. [gate: \"Ship build 1.4?\"]")
				}
			case "[until:":
				if g.until != "" {
					return line, g, fmt.Errorf("a rule has one [until:]")
				}
				g.until = value
				if g.until == "" {
					return line, g, fmt.Errorf("[until:] needs a check command")
				}
			case "[gate-timeout:":
				g.timeout = value
			}
		}
	}
	if g.prompt == "" && (g.until != "" || g.timeout != "") {
		return line, g, fmt.Errorf("[until:] and [gate-timeout:] belong to a gated rule; add [gate: \"<prompt>\"]")
	}
	// "!deploy :" after removal reads the same as "!deploy:".
	if g.seen {
		line = strings.Replace(line, " :", ":", 1)
	}
	return line, g, nil
}

// ruleColon is the index of the colon that separates targets from
// prerequisites, ignoring colons inside brackets and quotes; -1 if none.
func ruleColon(line string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			if depth > 0 {
				quote = c
			}
		case c == '[':
			depth++
		case c == ']':
			depth--
		case c == ':' && depth == 0:
			return i
		}
	}
	return -1
}

// closingBracket returns the index in s (which starts with '[') of the
// bracket that closes it, or -1.
func closingBracket(s string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[':
			depth++
		case c == ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// reservedCapture rejects a pattern capture that uses a name the engine
// binds itself. The error names the capture and the rule.
func reservedCapture(pattern, rule string) error {
	p, ok, err := ParsePattern(pattern)
	if err != nil || !ok {
		return err
	}
	for _, c := range p.Captures {
		if _, reserved := automaticVars[c]; reserved {
			return fmt.Errorf("pattern capture %q on rule %q is an automatic variable", c, rule)
		}
	}
	return nil
}

// scannedWord is one word of a rule header. quoted is decided here, before
// any variable expands: a double-quoted word stays one word afterwards.
// An apostrophe is a character, as it was in v0.26.0.
type scannedWord struct {
	text   string
	quoted bool
}

func scanWords(s string) []scannedWord {
	var words []scannedWord
	var b strings.Builder
	quoted := false
	inQuote := false
	depth := 0
	flush := func() {
		if b.Len() == 0 && !quoted {
			return
		}
		words = append(words, scannedWord{b.String(), quoted})
		b.Reset()
		quoted = false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote:
			if c == '"' {
				inQuote = false
			} else {
				b.WriteByte(c)
			}
		case depth > 0:
			b.WriteByte(c)
			switch c {
			case '"':
				inQuote = true
			case '$':
				if i+1 < len(s) && s[i+1] == '[' {
					depth++
					b.WriteByte('[')
					i++
				}
			case ']':
				depth--
			}
		case c == '"':
			inQuote = true
			quoted = true
		case c == '$' && i+1 < len(s) && s[i+1] == '[':
			depth++
			b.WriteByte('$')
			b.WriteByte('[')
			i++
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			flush()
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return words
}

func scannedTexts(ws []scannedWord) (texts []string, quoted []bool) {
	for _, w := range ws {
		texts = append(texts, w.text)
		quoted = append(quoted, w.quoted)
	}
	return texts, quoted
}

func quotedAt(flags []bool, i int) bool {
	return i < len(flags) && flags[i]
}

// splitRuleWords splits a list on whitespace. A double-quoted string is one
// path, and a $[function call] is one word. An apostrophe does not quote.
func splitRuleWords(s string) []string {
	texts, _ := scannedTexts(scanWords(s))
	return texts
}

// cutOrderOnly splits prerequisites from order-only prerequisites at a
// top-level |. A bar inside quotes or a $[function] stays in the word.
func cutOrderOnly(s string) (normal, orderOnly string) {
	var quote byte
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"':
			quote = c
		case c == '$' && i+1 < len(s) && s[i+1] == '[':
			depth++
			i++
		case c == ']' && depth > 0:
			depth--
		case c == '|' && depth == 0:
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

// expandRuleWord expands one target or prerequisite. A word that was
// quoted in the cvfile stays one word. An unquoted word that expands is
// split on whitespace the way v0.26.0 did, apostrophes included.
func expandRuleWord(v *Vars, token string, quoted bool) []string {
	expanded := v.Expand(token)
	if expanded == "" {
		return nil
	}
	if quoted || !strings.Contains(token, "$") {
		return []string{expanded}
	}
	return strings.Fields(expanded)
}

// unquote strips one pair of matching surrounding quotes.
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
