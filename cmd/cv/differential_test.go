// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
		run  func(bin, dir string) (int, string)
	}{
		{"plain", diffPlain},
		{"one-source-pattern", diffOneSource},
		{"quoted-path", diffQuoted},
		{"apostrophe", diffApostrophe},
		{"jobs-attached", diffJobsAttached},
		{"jobs-after-target", diffJobsAfterTarget},
		{"null-state", diffNullState},
		{"fingerprint-input", diffFingerprintInput},
		{"reserved-capture", diffReservedCapture},
		{"generated-prereq", diffGeneratedPrereq},
		{"undefined-var", diffUndefined},
	}

	var got []string
	for _, c := range cases {
		aDir := t.TempDir()
		bDir := t.TempDir()
		aExit, aFiles := c.run(reference, aDir)
		bExit, bFiles := c.run(cvBin, bDir)
		if aExit != bExit || aFiles != bFiles {
			got = append(got, c.name)
			t.Logf("%s: reference exit %d files %q\nbranch exit %d files %q", c.name, aExit, aFiles, bExit, bFiles)
		}
	}
	sort.Strings(got)
	want := readDiffList(t)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("differences:\n%s\nchecked-in list:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func readDiffList(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("testdata/differential.txt")
	if err != nil {
		t.Fatalf("reading differential list: %v", err)
	}
	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		names = append(names, line)
	}
	sort.Strings(names)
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

func diffFiles(dir string) string {
	var lines []string
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			if rel == ".cv" || rel == ".registry" || rel == ".config" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if strings.HasPrefix(rel, ".cv") || strings.HasPrefix(rel, ".registry") || strings.HasPrefix(rel, ".config") {
			return nil
		}
		data, _ := os.ReadFile(path)
		lines = append(lines, fmt.Sprintf("%s=%q", rel, string(data)))
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func writeCV(dir, cvfile string, files map[string]string) {
	os.WriteFile(filepath.Join(dir, "cvfile"), []byte(cvfile), 0o644)
	for name, body := range files {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
}

func diffPlain(bin, dir string) (int, string) {
	writeCV(dir, "out: in\n    cp $input $target\n", map[string]string{"in": "hi\n"})
	code := diffInvoke(bin, dir, "out")
	return code, diffFiles(dir)
}

func diffOneSource(bin, dir string) (int, string) {
	writeCV(dir, "{name}.o: {name}.cc\n    cp $input $target\n\n{name}.o: {name}.cpp\n    cp $input $target\n", map[string]string{"foo.cc": "cc\n"})
	code := diffInvoke(bin, dir, "foo.o")
	return code, diffFiles(dir)
}

func diffQuoted(bin, dir string) (int, string) {
	writeCV(dir, "\"my file\": \"in file\"\n    cp \"$input\" \"$target\"\n", map[string]string{"in file": "q\n"})
	code := diffInvoke(bin, dir, "my file")
	return code, diffFiles(dir)
}

func diffApostrophe(bin, dir string) (int, string) {
	writeCV(dir, "app: O'Brien foo.c\n    printf '%s\\n' $inputs > app\n", map[string]string{"O'Brien": "a\n", "foo.c": "b\n"})
	code := diffInvoke(bin, dir, "app")
	return code, diffFiles(dir)
}

func diffJobsAttached(bin, dir string) (int, string) {
	writeCV(dir, "!all:\n    echo ok > out\n", nil)
	code := diffInvoke(bin, dir, "-j8", "all")
	return code, diffFiles(dir)
}

func diffJobsAfterTarget(bin, dir string) (int, string) {
	writeCV(dir, "!bench:\n    echo ok > bench\n", nil)
	code := diffInvoke(bin, dir, "bench", "-j0")
	return code, diffFiles(dir)
}

func diffNullState(bin, dir string) (int, string) {
	writeCV(dir, "!deploy [once]:\n    echo ran >> out\n", nil)
	diffInvoke(bin, dir, "deploy")
	os.WriteFile(filepath.Join(dir, ".cv", "state.json"), []byte("null"), 0o644)
	code := diffInvoke(bin, dir, "deploy")
	return code, diffFiles(dir)
}

func diffFingerprintInput(bin, dir string) (int, string) {
	writeCV(dir, "app.img [fingerprint: cat stamp]: Dockerfile\n    echo ran >> runs\n", map[string]string{"stamp": "v1\n", "Dockerfile": "FROM one\n"})
	diffInvoke(bin, dir, "app.img")
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM two\n"), 0o644)
	code := diffInvoke(bin, dir, "app.img")
	return code, diffFiles(dir)
}

func diffReservedCapture(bin, dir string) (int, string) {
	writeCV(dir, "{target}.copy: {target}.src\n    cp \"$input\" \"$target\"\n", map[string]string{"demo.src": "s\n", "demo": "keep\n"})
	code := diffInvoke(bin, dir, "demo.copy")
	return code, diffFiles(dir)
}

func diffGeneratedPrereq(bin, dir string) (int, string) {
	cv := "{name}.out: {name}.gen\n    cp $input $target\n\n{name}.out: {name}.c\n\n{name}.gen: {name}.seed\n    cp $input $target\n"
	writeCV(dir, cv, map[string]string{"foo.c": "c\n", "foo.seed": "seed\n"})
	code := diffInvoke(bin, dir, "foo.out")
	return code, diffFiles(dir)
}

func diffUndefined(bin, dir string) (int, string) {
	writeCV(dir, "out:\n    printf '%s\\n' \"$missing\" > out\n", nil)
	code := diffInvoke(bin, dir, "out")
	return code, diffFiles(dir)
}
