// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review of engine-faults ca4ac7c. Each test failed on that commit.

func TestDesignSection4StatesTheSelectionRule(t *testing.T) {
	data, err := os.ReadFile("DESIGN.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	start := strings.Index(text, "### Multiple matching patterns")
	end := strings.Index(text, "## 5. Multi-output")
	if start < 0 || end < start {
		t.Fatal("section 4 selection text not found")
	}
	section := text[start:end]
	for _, phrase := range []string{"no recipe", "viable", "can build", "error"} {
		if !strings.Contains(strings.ToLower(section), phrase) {
			t.Errorf("selection section does not mention %q", phrase)
		}
	}
}

func TestFenceScannerKeepsItsPlace(t *testing.T) {
	doc := "```sh\necho hi\n```\n\n```\napp: foo\n    echo x\n```\n"
	var found bool
	for _, block := range cvfileBlocks(doc) {
		if _, err := Parse(strings.NewReader(block)); err != nil {
			t.Errorf("block %q: %v", firstLine(block), err)
			continue
		}
		if strings.Contains(block, "app:") {
			found = true
		}
	}
	if !found {
		t.Fatal("the cvfile after a language-tagged fence was not parsed")
	}
}

func TestAgentGuideExamplesDoWhatTheySay(t *testing.T) {
	guide, err := os.ReadFile("agents-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(guide)

	// C project: objects land where the pattern rule can build them.
	cproj := fencedBlockContaining(t, "agents-guide.md", "wildcard src/*.c")
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err := os.Mkdir("src", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("src/main.c", []byte("int main(){return 0;}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "clang"), []byte("#!/bin/sh\nout=\nprev=\nfor a in \"$@\"; do if [ \"$prev\" = -o ]; then out=$a; fi; prev=$a; done\nif [ -n \"$out\" ]; then echo ok > \"$out\"; fi\nexit 0\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f, err := Parse(strings.NewReader(cproj))
	if err != nil {
		t.Fatal(err)
	}
	vars := NewVars()
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, vars, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1}).Build("build/app"); err != nil {
		t.Fatalf("C project: %v", err)
	}

	os.Chdir(old)
	// objpath returns the object path, not the source path.
	fn := fencedBlockContaining(t, "agents-guide.md", "fn objpath")
	cvfile := fn + "src = src/main.c\nout = $[objpath $src]\n"
	f, err = Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	vars = NewVars()
	if _, err := BuildGraph(f, vars, &BuildState{Targets: map[string]*TargetState{}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := vars.Get("out"); got != "build/main.o" {
		t.Fatalf("objpath = %q, want build/main.o", got)
	}

	// The multi-config commands name targets the cvfile defines.
	multi := extractBetween(t, text, "### Multi-config project", "## Key differences")
	var commands []string
	for _, line := range strings.Split(multi, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "cv ") {
			commands = append(commands, line)
		}
	}
	mf := fencedBlockContaining(t, "agents-guide.md", "!test: $builddir/app")
	f, err = Parse(strings.NewReader(mf))
	if err != nil {
		t.Fatal(err)
	}
	vars = NewVars()
	graph, err = BuildGraph(f, vars, &BuildState{Targets: map[string]*TargetState{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range commands {
		if i := strings.Index(cmd, "#"); i >= 0 {
			cmd = cmd[:i]
		}
		fields := strings.Fields(cmd)
		for _, arg := range fields[1:] {
			if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "#") {
				continue
			}
			name, _, _ := strings.Cut(arg, ":")
			if _, err := graph.Resolve(name); err != nil {
				t.Errorf("command %q asks for %q: %v", cmd, name, err)
			}
		}
	}
}

func extractBetween(t *testing.T, text, start, end string) string {
	t.Helper()
	i := strings.Index(text, start)
	j := strings.Index(text, end)
	if i < 0 || j < i {
		t.Fatalf("missing %q .. %q", start, end)
	}
	return text[i:j]
}

func TestGeneratedPatternPrerequisiteKeepsItsRecipe(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	if err := os.WriteFile("foo.c", []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("foo.seed", []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bar.c", []byte("bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bar.hin", []byte("header\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cvfile := `
{name}.out: {name}.gen
    cp $input $target

{name}.out: {name}.c

{name}.gen: {name}.seed
    cp $input $target

{name}.o: {name}.c
    cp $input $target

{name}.o: {name}.h

{name}.h: {name}.hin
    cp $input $target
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
	if err := exec.Build("foo.out"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("foo.out")
	if err != nil {
		t.Fatalf("foo.out was not built (exit was success): %v", err)
	}
	if string(got) != "seed\n" {
		t.Fatalf("foo.out = %q, want the generated gen file", got)
	}
	gen, err := os.ReadFile("foo.gen")
	if err != nil || string(gen) != "seed\n" {
		t.Fatalf("foo.gen = %q, %v", gen, err)
	}

	if err := exec.Build("bar.o"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("bar.h"); err != nil {
		t.Fatalf("generated header disappeared from the graph: %v", err)
	}
	rule, err := graph.Resolve("bar.o")
	if err != nil {
		t.Fatal(err)
	}
	if !containsStr(rule.prereqs, "bar.h") {
		t.Fatalf("prereqs = %#v, want the generated header merged in", rule.prereqs)
	}
	_ = filepath.Separator
}

func TestUndefinedWarningOncePerRule(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	var b strings.Builder
	b.WriteString("{n}.o: {n}.c\n    echo $missing > $target\nall:")
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("f%02d", i)
		if err := os.WriteFile(name+".c", []byte("c\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		b.WriteString(" " + name + ".o")
	}
	b.WriteString("\n    echo done > all\n")
	f, err := Parse(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	count := func(dry bool) int {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		oldErr := os.Stderr
		os.Stderr = w
		vars := NewVars()
		state := loadState(t, "")
		graph, err := BuildGraph(f, vars, state, nil)
		if err != nil {
			os.Stderr = oldErr
			t.Fatal(err)
		}
		exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1, DryRun: dry})
		err = exec.Build("all")
		w.Close()
		os.Stderr = oldErr
		out, _ := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !dry {
			_ = state.Save("")
		}
		return strings.Count(string(out), "undefined variable")
	}
	if n := count(false); n != 1 {
		t.Fatalf("build warned %d times, want 1", n)
	}
	if n := count(false); n != 1 {
		t.Fatalf("cached build warned %d times, want 1", n)
	}
	if n := count(true); n != 1 {
		t.Fatalf("dry run warned %d times, want 1", n)
	}
}

func TestCaptureBraceAndWhyAgree(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	if err := os.WriteFile("foo.c", []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cvfile := `
build/{name}.o: {name}.c
    printf '%s\n' "$name" "${name}" > "$target"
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
	if err := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1}).Build("build/foo.o"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("build/foo.o")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "foo\nfoo\n" {
		t.Fatalf("recipe saw %q, want both capture forms to be foo", got)
	}
	reasons, err := graph.WhyRebuild("build/foo.o")
	if err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 0 {
		t.Fatalf("--why after a successful build: %v", reasons)
	}
}

func TestCaptureCannotTakeAnAutomaticName(t *testing.T) {
	for _, name := range automaticVars {
		cvfile := "{" + name + "}.copy: {" + name + "}.src\n    cp \"$input\" \"$target\"\n"
		_, err := Parse(strings.NewReader(cvfile))
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), ".copy") {
			t.Errorf("capture %q: error = %v, want one that names the capture and the rule", name, err)
		}
	}
}

func TestDesignDockerExampleRebuildsWhenDockerfileChanges(t *testing.T) {
	example := fencedBlockContaining(t, "DESIGN.md", "docker inspect --format")
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "docker.log")
	script := "#!/bin/sh\nif [ \"$1\" = inspect ]; then echo id-1; exit 0; fi\necho build >> \"" + log + "\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("build", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("build/app", []byte("app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("Dockerfile", []byte("FROM one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	f, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	build := func() {
		t.Helper()
		vars := NewVars()
		state := loadState(t, "")
		graph, err := BuildGraph(f, vars, state, nil)
		if err != nil {
			t.Fatal(err)
		}
		exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
		if err := exec.Build("app.img"); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(""); err != nil {
			t.Fatal(err)
		}
	}
	build()
	if err := os.WriteFile("Dockerfile", []byte("FROM two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build()
	data, _ := os.ReadFile(log)
	n := strings.Count(string(data), "build")
	if n != 2 {
		t.Fatalf("docker build ran %d times, want 2 (the Dockerfile is a prerequisite of the DESIGN example)\nexample:\n%s", n, example)
	}
}

func TestSection16ConfigurationsBuildIntoTheirOwnDirectories(t *testing.T) {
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

	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Stand-in for the compiler and the link: record the command line
	// into the -o file so the test can see which objects were linked.
	stub := "#!/bin/sh\nout=\nprev=\nfor a in \"$@\"; do\n  if [ \"$prev\" = -o ]; then out=$a; fi\n  prev=$a\ndone\nif [ -n \"$out\" ]; then printf '#!/bin/sh\\nexit 0\\n# %s\\n' \"$*\" > \"$out\"; chmod +x \"$out\"; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "c++"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, d := range []string{"src", "test", "bench", "include", "third_party", "scripts"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"src/csp.cc", "src/channel.cc", "src/reactor.cc", "src/stack_pool.cc", "src/runtime.cpp", "test/main.cc", "bench/main.cc"} {
		if err := os.WriteFile(name, []byte("void x() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	check := func(configs []string, target, dirName, flag string) {
		t.Helper()
		sub, err := os.MkdirTemp(dir, "tree")
		if err != nil {
			t.Fatal(err)
		}
		// Each configuration starts from a clean tree: copy sources.
		for _, name := range []string{"src", "test", "bench", "include", "third_party", "scripts", "bin"} {
			// bin is absolute; sources are read from dir via the cvfile's relative paths.
			_ = name
		}
		old, _ := os.Getwd()
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		defer os.Chdir(old)
		os.RemoveAll(".cv")
		os.RemoveAll("build")
		os.RemoveAll("build-asan")
		os.RemoveAll("build-debug-asan")
		os.RemoveAll("build-dist")
		os.RemoveAll("build-release")

		f, err := Parse(strings.NewReader(src))
		if err != nil {
			t.Fatal(err)
		}
		vars := NewVars()
		state := &BuildState{Targets: make(map[string]*TargetState)}
		graph, err := BuildGraph(f, vars, state, configs)
		if err != nil {
			t.Fatalf("configs %v: %v", configs, err)
		}
		exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
		for _, req := range append(graph.ConfigRequires(), target) {
			if err := exec.Build(req); err != nil {
				t.Fatalf("configs %v building %s: %v", configs, req, err)
			}
		}
		out := filepath.Join(dirName, "csp_tests")
		if target == "bench" {
			out = filepath.Join(dirName, "csp_bench")
		}
		body, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("configs %v: %v", configs, err)
		}
		text := string(body)
		if !strings.Contains(text, flag) {
			t.Fatalf("configs %v link line missing %q:\n%s", configs, flag, text)
		}
		other := filepath.Join(dirName, "src/csp.o")
		if !strings.Contains(text, other) {
			t.Fatalf("configs %v linked something other than %s:\n%s", configs, other, text)
		}
		if strings.Contains(text, " build/src/") || strings.Contains(text, "\tbuild/src/") {
			t.Fatalf("configs %v linked the unsanitised build/ objects:\n%s", configs, text)
		}
		_ = sub
	}
	check([]string{"asan"}, "test", "build-asan", "-fsanitize=address")
	check([]string{"debug", "asan"}, "test", "build-debug-asan", "-fsanitize=address")
	check([]string{"dist"}, "test", "build-dist", "build-dist/src/csp.o")
	check([]string{"release"}, "bench", "build-release", "-DNDEBUG")

	// !test-dist: test test:dist — the configured name is not a file.
	os.RemoveAll(".cv")
	for _, name := range []string{"build", "build-asan", "build-debug-asan", "build-dist", "build-release"} {
		os.RemoveAll(name)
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
	exec := NewExecutor(graph, state, vars, &ExecutorArgs{Jobs: 1})
	if err := exec.Build("test-dist"); err != nil {
		t.Fatalf("test-dist: %v", err)
	}
	body, err := os.ReadFile("build-dist/csp_tests")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "build-dist/src/csp.o") {
		t.Fatalf("test-dist did not build the dist configuration:\n%s", body)
	}
}

func fencedBlockContaining(t *testing.T, path, needle string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rest := string(data)
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			t.Fatalf("%s has no fenced block containing %q", path, needle)
		}
		rest = rest[start:]
		nl := strings.Index(rest, "\n")
		if nl < 0 {
			t.Fatal("unclosed fence")
		}
		body := rest[nl+1:]
		end := strings.Index(body, "\n```")
		if end < 0 {
			t.Fatal("unclosed fence")
		}
		block := body[:end+1]
		if strings.Contains(block, needle) {
			return block
		}
		rest = body[end+4:]
	}
}

func TestLoadStateKeepsItsSignature(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	s := LoadState("")
	if s == nil || s.Targets == nil {
		t.Fatal("a missing state file is an empty database")
	}
	if err := os.MkdirAll(".cv", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".cv/state.json", []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s = LoadState(""); s == nil {
		t.Fatal("LoadState cannot report a refused file and must still return a database")
	}
	if _, err := ReadState(""); err == nil {
		t.Fatal("ReadState accepted null")
	}
	got, _ := os.ReadFile(".cv/state.json")
	if string(got) != "null" {
		t.Fatalf("state file = %q, the wrapper rewrote it", got)
	}
}

func TestStateFileMustHaveTheShapeCvWrites(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	f, err := Parse(strings.NewReader("!deploy [once]:\n    echo ran >> runs\n"))
	if err != nil {
		t.Fatal(err)
	}
	state := &BuildState{Targets: make(map[string]*TargetState)}
	graph, err := BuildGraph(f, NewVars(), state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewExecutor(graph, state, NewVars(), &ExecutorArgs{Jobs: 1}).Build("deploy"); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(""); err != nil {
		t.Fatal(err)
	}
	// What cv itself writes for an empty database is accepted.
	probe := &BuildState{Targets: map[string]*TargetState{}}
	if err := probe.Save("probe"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(StateFile("probe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".cv/state.json", raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(""); err != nil {
		t.Fatalf("empty state cv writes was refused: %v", err)
	}

	for _, bad := range []string{"null", "{}", `{"targets":null}`} {
		if err := os.WriteFile(".cv/state.json", []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadState(""); err == nil {
			t.Errorf("%s was accepted as a build database", bad)
		}
		got, err := os.ReadFile(".cv/state.json")
		if err != nil || string(got) != bad {
			t.Errorf("%s was rewritten or deleted: %q %v", bad, got, err)
		}
	}
	// A completed deployment must not run again because the file was replaced with null.
	if err := os.WriteFile(".cv/state.json", []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(""); err == nil {
		t.Fatal("null state was accepted")
	}
	runs, _ := os.ReadFile("runs")
	if string(runs) != "ran\n" {
		t.Fatalf("deploy ran again: %q", runs)
	}
}

func TestPrerequisiteFingerprintIsItsIdentity(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	if err := os.WriteFile("stamp", []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cvfile := `
image [fingerprint: cat stamp]:
    echo img >> image-runs
app: image
    echo app >> app-runs
    echo ok > app
`
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	build := func() {
		t.Helper()
		state := loadState(t, "")
		graph, err := BuildGraph(f, NewVars(), state, nil)
		if err != nil {
			t.Fatal(err)
		}
		exec := NewExecutor(graph, state, NewVars(), &ExecutorArgs{Jobs: 1})
		if err := exec.Build("app"); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(""); err != nil {
			t.Fatal(err)
		}
	}
	build()
	build()
	app, _ := os.ReadFile("app-runs")
	if string(app) != "app\n" {
		t.Fatalf("unchanged image rebuilt the deployment: %q", app)
	}
	// A same-named file must not hide a fingerprint change.
	if err := os.WriteFile("image", []byte("placeholder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("stamp", []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	build()
	app, _ = os.ReadFile("app-runs")
	if string(app) != "app\napp\n" {
		t.Fatalf("changed image fingerprint did not rebuild the deployment: %q", app)
	}
}

func TestQuotedExpansionStaysOneWord(t *testing.T) {
	cvfile := `
dir = a path
app: "$dir/one" O'Brien foo.c
    echo $inputs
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
	rule, err := graph.Resolve("app")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a path/one", "O'Brien", "foo.c"}
	if strings.Join(rule.prereqs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("prereqs = %#v, want %#v", rule.prereqs, want)
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func TestLoadStateRefusalSurvivesCompatibilityAPI(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir(".cv", 0o755); err != nil {
		t.Fatal(err)
	}
	path := StateFile("")
	if err := os.WriteFile(path, []byte(`{"targets":{"deploy":null}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	state := LoadState("")
	f, err := Parse(strings.NewReader("!deploy [once]:\n    echo ran > effect\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildGraph(f, NewVars(), state, nil); err == nil {
		t.Error("built a graph on unreadable state")
	}
	if err := state.Save(""); err == nil {
		t.Error("overwrote unreadable state")
	}
}
