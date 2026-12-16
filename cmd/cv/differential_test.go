// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// v0.26.0 is an immutable input, independent of PATH and the current tag.
// TestMain owns the temporary directory containing both binaries.
const referenceCommit = "7c10eddc6e127d7c7a4b801e9809cc9b85680055"

var buildReference = sync.OnceValues(func() (string, error) {
	dir := filepath.Join(filepath.Dir(cvBin), "v0.26.0")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	src, err := exec.Command("git", "-C", "../..", "archive", "--format=tar", referenceCommit).Output()
	if err != nil {
		return "", fmt.Errorf("archive cv v0.26.0 at %s (fetch this commit in a shallow checkout): %w", referenceCommit, err)
	}
	unpack := exec.Command("tar", "-x", "-C", dir)
	unpack.Stdin = bytes.NewReader(src)
	if out, err := unpack.CombinedOutput(); err != nil {
		return "", fmt.Errorf("extract reference: %w: %s", err, out)
	}
	bin := filepath.Join(dir, "cv")
	build := exec.Command("go", "build", "-mod=readonly", "-ldflags", "-X main.version=v0.26.0", "-o", bin, "./cmd/cv")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build reference: %w: %s", err, out)
	}
	return bin, nil
})

func referenceBinary(t *testing.T) string {
	t.Helper()
	bin, err := buildReference()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestDifferentialAgainstRelease(t *testing.T) {
	reference := referenceBinary(t)
	cases := []struct {
		name string
		run  func(t *testing.T, bin, dir string) (int, string)
	}{
		{"plain", diffBuild("out: in\n    cp $input $target\n", map[string]string{"in": "hi\n"}, "out")},
		{"one-source-pattern", diffBuild("{name}.o: {name}.cc\n    cp $input $target\n\n{name}.o: {name}.cpp\n    cp $input $target\n", map[string]string{"foo.cc": "cc\n"}, "foo.o")},
		{"quoted-path", diffBuild("\"my file\": \"in file\"\n    cp \"$input\" \"$target\"\n", map[string]string{"in file": "q\n"}, "my file")},
		{"apostrophe", diffBuild("app: O'Brien foo.c\n    echo \"$inputs\" > app\n", map[string]string{"O'Brien": "a\n", "foo.c": "b\n"}, "app")},
		{"jobs-attached", diffBuild("!all:\n    echo ok > out\n", nil, "-j8", "all")},
		{"jobs-after-target", diffBuild("!bench:\n    echo ok > bench\n", nil, "bench", "-j0")},
		{"null-state", diffNullState},
		{"fingerprint-input", diffFingerprintInput},
		{"reserved-capture", diffBuild("{target}.copy: {target}.src\n    cp \"$input\" \"$target\"\n", map[string]string{"demo.src": "s\n", "demo": "keep\n"}, "demo.copy")},
		{"generated-prereq", diffGeneratedPrereq},
		{"undefined-var", diffBuild("out:\n    printf '%s\\n' \"$missing\" > out\n", nil, "out")},
		{"configured-prerequisite", diffBuild(configGoals, nil, "all")},
		{"configured-once", diffConfiguredOnce},
		{"config-appends", diffBuild("common = -Wall\nflags = $common\nflags += -Wextra\nconfig dbg:\n    flags += -g\n!show:\n    echo \"$flags\" > out\n", nil, "show:dbg")},
		{"config-shell-once", diffBuild("number = $[shell echo eval >> count; echo 1]\nconfig dbg:\n    flag = yes\n!show:\n    echo $number > out\n", nil, "show:dbg")},
		{"append-shell-once", diffBuild(configAssignments, nil, "show:asan")},
		{"mixed-goals", diffBuild(configGoals, nil, "show", "show:dbg")},
		{"configured-graph", diffBuild(configGoals, nil, "-graph", "all")},
		{"configured-dry-run", diffDry},
		{"capture-braces", diffBuild("{name}.o: {name}.c\n    echo \"$name ${name}\" > $target\n", map[string]string{"x.c": "x"}, "x.o")},
		{"quoted-expansion", diffBuild("dir = a path\napp: \"$dir/one\"\n    cp \"$input\" app\n", map[string]string{"a path/one": "one"}, "app")},
		{"function-argument", diffBuild("fn objpath(src):\n    return $[patsubst src/%.c,build/%.o,$src]\nsrc = src/x.c\n!show:\n    echo $[objpath $src] > out\n", nil, "show")},
		{"config-end", diffBuild("config dbg:\n    flag = yes\nend\n!show:\n    echo $flag > out\n", nil, "show:dbg")},
		{"jobs-as-value", diffBuild("", map[string]string{"-j8": "!show:\n    echo right > out\n"}, "-f", "-j8", "show")},
		{"order-only", diffBuild("{n}.o: good | absent\n    false\n{n}.o: good\n    cp good $target\n", map[string]string{"good": "ok"}, "x.o")},
		{"explicit-alias", diffBuild("!x.o: ok\n{n}.o: {n}.c\n    false\n", map[string]string{"ok": "ok"}, "x.o")},
		{"missing-output", diffBuild("x:\n    true\n", nil, "x")},
		{"null-record", diffBuild("!deploy [once]:\n    echo ran >> out\n", map[string]string{".cv/state.json": "{\"targets\":{\"deploy\":null}}"}, "deploy")},
		{"chained-fingerprint", diffChainedFingerprint},
		{"warning-count", diffWarnings},
		{"capture-why", diffWhy},
	}

	want := readDiffList(t)
	for _, c := range cases {
		different := want[c.name]
		delete(want, c.name)
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			aExit, aFiles := c.run(t, reference, t.TempDir())
			bExit, bFiles := c.run(t, cvBin, t.TempDir())
			refuses := slices.Contains([]string{"jobs-after-target", "missing-output", "null-state", "null-record", "reserved-capture"}, c.name)
			if aExit < 0 || bExit < 0 || (bExit != 0) != refuses || (aExit != bExit || aFiles != bFiles) != different {
				t.Fatalf("expected difference %v, expected refusal %v\nreference exit %d files %q\nbranch exit %d files %q", different, refuses, aExit, aFiles, bExit, bFiles)
			}
		})
	}
	if len(want) > 0 {
		t.Errorf("listed differences have no fixture: %v", want)
	}
}

func readDiffList(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("testdata/differential.txt")
	if err != nil {
		t.Fatalf("reading differential list: %v", err)
	}
	names := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names[line] = true
	}
	return names
}

func diffEnv(dir string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.Getenv("TMPDIR")}
	env = append(env, "CV_STATE_HOME="+filepath.Join(dir, ".registry"), "CV_CONFIG_HOME="+filepath.Join(dir, ".config"))
	return env
}

func diffInvoke(bin, dir string, args ...string) int {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = diffEnv(dir)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

func diffFiles(t *testing.T, dir string) string {
	var lines []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel == ".cv" || rel == ".registry" || rel == ".config" {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("%s=%q", rel, string(data)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func writeFixtureFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeCV(t *testing.T, dir, src string, files map[string]string) {
	writeFixtureFile(t, dir, "cvfile", src)
	for name, body := range files {
		writeFixtureFile(t, dir, name, body)
	}
}

func diffNullState(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "!deploy [once]:\n    echo ran >> out\n", nil)
	if diffInvoke(bin, dir, "deploy") != 0 {
		t.Fatal("initial deploy failed")
	}
	writeFixtureFile(t, dir, ".cv/state.json", "null")
	code := diffInvoke(bin, dir, "deploy")
	return code, diffFiles(t, dir)
}

func diffFingerprintInput(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "app.img [fingerprint: cat stamp]: Dockerfile\n    echo ran >> runs\n", map[string]string{"stamp": "v1\n", "Dockerfile": "FROM one\n"})
	if diffInvoke(bin, dir, "app.img") != 0 {
		t.Fatal("initial image build failed")
	}
	writeFixtureFile(t, dir, "Dockerfile", "FROM two\n")
	code := diffInvoke(bin, dir, "app.img")
	return code, diffFiles(t, dir)
}

func diffGeneratedPrereq(t *testing.T, bin, dir string) (int, string) {
	cv := "{name}.out: {name}.gen\n    cp $input $target\n\n{name}.out: {name}.c\n\n{name}.gen: {name}.seed\n    cp $input $target\n"
	writeCV(t, dir, cv, map[string]string{"foo.c": "c\n", "foo.seed": "seed\n"})
	code := diffInvoke(bin, dir, "foo.out")
	return code, diffFiles(t, dir)
}

const configGoals = "mode = normal\nconfig dbg:\n    mode = debug\n!all: show:dbg\n!show:\n    echo $mode > $mode\n"

func diffBuild(src string, files map[string]string, args ...string) func(*testing.T, string, string) (int, string) {
	return func(t *testing.T, bin, dir string) (int, string) {
		writeCV(t, dir, src, files)
		code := diffInvoke(bin, dir, args...)
		return code, diffFiles(t, dir)
	}
}

func diffConfiguredOnce(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "config dbg:\n    mode = debug\n!deploy [once]:\n    echo $mode >> runs\n", nil)
	if diffInvoke(bin, dir, "deploy:dbg") != 0 {
		t.Fatal("initial build failed")
	}
	code := diffInvoke(bin, dir, "deploy:dbg")
	return code, diffFiles(t, dir)
}

func diffDry(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, configGoals, nil)
	code := diffInvoke(bin, dir, "-n", "all")
	_, err := os.Stat(filepath.Join(dir, ".cv"))
	return code, fmt.Sprintf("created .cv=%v\n%s", err == nil, diffFiles(t, dir))
}

func diffChainedFingerprint(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "image [fingerprint: cat stamp]:\n    echo image >> runs\napp: image\n    echo app >> runs\n    touch app\n", map[string]string{"stamp": "v1"})
	for range 2 {
		if diffInvoke(bin, dir, "app") != 0 {
			t.Fatal("initial build failed")
		}
	}
	writeFixtureFile(t, dir, "stamp", "v2")
	code := diffInvoke(bin, dir, "app")
	return code, diffFiles(t, dir)
}

func diffWarnings(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "{name}.out:\n    echo $missing $missing > $target\n", nil)
	cmd := exec.Command(bin, "a.out", "b.out")
	cmd.Dir, cmd.Env = dir, diffEnv(dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	n := bytes.Count(out, []byte("undefined variable"))
	if bin == cvBin && n != 1 {
		t.Fatalf("expected one warning, got %s", out)
	}
	return 0, fmt.Sprintf("%d warnings\n%s", n, diffFiles(t, dir))
}

func diffWhy(t *testing.T, bin, dir string) (int, string) {
	writeCV(t, dir, "{name}.o: {name}.c\n    echo ${name} > $target\n", map[string]string{"x.c": "x"})
	if diffInvoke(bin, dir, "x.o") != 0 {
		t.Fatal("initial build failed")
	}
	cmd := exec.Command(bin, "--why", "x.o")
	cmd.Dir, cmd.Env = dir, diffEnv(dir)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if bin == cvBin && !strings.Contains(string(out), "is up to date") {
		t.Fatalf("stale after build: %s", out)
	}
	return 0, string(out)
}
