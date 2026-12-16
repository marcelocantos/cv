// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 🎯T48: what the documents promise. A pattern capture is a recipe
// variable, and a pattern rule applies only when its prerequisites can
// be supplied, so the documented examples are not ambiguous.

func TestPatternCaptureIsARecipeVariable(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.Mkdir("src", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("src/foo.c", []byte("int foo;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// DESIGN.md §4: captures bind as variables, and ${cc_$arch} is the
	// variable whose name is cc_ plus the capture.
	cvfile := `
cc_arm64 = clang
build/{arch}/{name}.o: src/{name}.c
    printf '%s %s\n' "$arch" "${cc_$arch}" > "$target"
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build("build/arm64/foo.o"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("build/arm64/foo.o")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "arm64 clang\n" {
		t.Fatalf("recipe saw %q, want %q", got, "arm64 clang\n")
	}
}

func TestEitherSourceIsNotAnAmbiguousPattern(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.MkdirAll("src", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("src/csp.cc", []byte("void csp() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
build/{name}.o: src/{name}.cc
    printf cc > "$target"

build/{name}.o: src/{name}.cpp
    printf cpp > "$target"
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := graph.Resolve("build/csp.o")
	if err != nil {
		t.Fatal(err)
	}
	if len(rule.prereqs) != 1 || rule.prereqs[0] != "src/csp.cc" {
		t.Fatalf("prereqs = %#v, want src/csp.cc", rule.prereqs)
	}
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build("build/csp.o"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("build/csp.o")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "cc" {
		t.Fatalf("built with %q, want the .cc recipe", got)
	}
}

func TestStdCAndCxxTogetherBuild(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.WriteFile("hello.c", []byte("int hello;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("greet.cc", []byte("int greet;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
include std/c.cv
include std/cxx.cv
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build("hello.o"); err != nil {
		t.Fatal(err)
	}
	if err := exec.Build("greet.o"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("hello.o"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("greet.o"); err != nil {
		t.Fatal(err)
	}
}

func TestDesignSection16Builds(t *testing.T) {
	src, err := designSection16()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	for _, d := range []string{"src", "test", "include", "third_party"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"src/csp.cc", "src/channel.cc", "src/reactor.cc", "src/stack_pool.cc", "src/runtime.cpp"} {
		if err := os.WriteFile(name, []byte("void "+strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))+"() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("test/main.cc", []byte("int main() { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := graph.DefaultTarget()
	if target == "" {
		t.Fatal("section 16 has no default target")
	}
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build(target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal(err)
	}
}

func TestConfigEndClosesTheConfigAndNotAnOuterConditional(t *testing.T) {
	file := `
config debug:
    cflags += -g
end
cflags += -Wall
`
	f, err := Parse(strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Stmts) != 2 {
		t.Fatalf("file-scope end: %d statements, want config and the following assignment", len(f.Stmts))
	}

	nested := `
if $cc == gcc
config debug:
    cflags += -g
end
cflags += -Wall
`
	f, err = Parse(strings.NewReader(nested))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Stmts) != 2 {
		t.Fatalf("end closed the conditional: %d statements, want the conditional and the assignment after it", len(f.Stmts))
	}
	if _, ok := f.Stmts[0].(Conditional); !ok {
		t.Fatalf("first statement is %T, want a conditional", f.Stmts[0])
	}
}

// TestDocumentedCvfilesParse is the net for the class of fault: a document
// example that the parser rejects. It parses every fenced block in the
// docs that is a cvfile rather than a shell session or another format.
func TestDocumentedCvfilesParse(t *testing.T) {
	var checked int
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, block := range cvfileBlocks(string(data)) {
			checked++
			if _, err := Parse(strings.NewReader(block)); err != nil {
				t.Errorf("%s example starting %q: %v", path, firstLine(block), err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no cvfile examples found")
	}
	t.Logf("parsed %d cvfile examples", checked)
}

// cvfileBlocks returns fenced blocks that are cvfiles: they contain a
// rule or an assignment, and they are not a shell transcript.
func cvfileBlocks(doc string) []string {
	lines := strings.Split(doc, "\n")
	var blocks []string
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
			continue
		}
		language := strings.TrimSpace(strings.TrimSpace(lines[i])[3:])
		var body []string
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "```" {
				break
			}
			body = append(body, lines[i])
		}
		block := strings.Join(body, "\n")
		if language != "cv" && language != "cvfile" && (language != "" || !looksLikeCvfile(block)) {
			continue
		}
		blocks = append(blocks, block+"\n")
	}
	return blocks
}

// Untagged fences can contain single statements with no recipe. Classify
// the opening statement independently of whether it parses successfully.
func looksLikeCvfile(block string) bool {
	for _, line := range strings.Split(block, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "$ ") || strings.HasPrefix(line, "cv ") {
			return false
		}
		for _, prefix := range []string{"include ", "config ", "fn ", "if ", "for ", "lazy ", "!"} {
			if strings.HasPrefix(line, prefix) {
				return true
			}
		}
		return strings.Contains(line, ": ") || strings.HasSuffix(line, ":") ||
			strings.Contains(line, " = ") || strings.Contains(line, " += ") || strings.Contains(line, " ?= ")
	}
	return false
}

func firstLine(block string) string {
	line, _, _ := strings.Cut(block, "\n")
	if len(line) > 60 {
		return line[:60]
	}
	return line
}

// designSection16 returns the cvfile in DESIGN.md section 16. The test
// builds that text, so a broken example fails the suite.
func designSection16() (string, error) {
	data, err := os.ReadFile("DESIGN.md")
	if err != nil {
		return "", err
	}
	const heading = "## 16. Example: full project"
	rest := string(data)
	i := strings.Index(rest, heading)
	if i < 0 {
		return "", os.ErrNotExist
	}
	rest = rest[i:]
	start := strings.Index(rest, "```\n")
	if start < 0 {
		return "", os.ErrNotExist
	}
	rest = rest[start+4:]
	end := strings.Index(rest, "\n```")
	if end < 0 {
		return "", os.ErrNotExist
	}
	return rest[:end+1], nil
}

func TestFenceScannerFindsPatternsAndShortRules(t *testing.T) {
	for _, src := range []string{"{name}.o: {name}.c\n    cc -o $target $input", "{name}.o: {name}.h", "!test-dist: test test:dist", "include lib/cvfile as lib", "cc = gcc"} {
		if got := cvfileBlocks("```\n" + src + "\n```\n"); len(got) != 1 || got[0] != src+"\n" {
			t.Errorf("missed %q: %q", src, got)
		}
	}
}
