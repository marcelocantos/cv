// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 🎯T72.1: what leaves the machine is what git tracks and what the project
// declares. Every path written or removed is under t.TempDir().

func takeWith(t *testing.T, dir string, inputs ...string) (*Snapshot, string, error) {
	t.Helper()
	var log bytes.Buffer
	s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir, Inputs: inputs, Log: &log})
	return s, log.String(), err
}

func TestSnapshotFailsForUntrackedFilesNothingDeclares(t *testing.T) {
	sub := t.TempDir()
	git(t, sub, "init", "-q")
	put(t, sub, "lib.c", "lib")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-qm", "x")
	dir := trackedRepo(t, map[string]string{".gitignore": "out/\n", "main.go": "package main\n"})
	git(t, dir, "submodule", "add", "-q", sub, "vendor/sub")
	put(t, dir, "new.go", "package main\n")
	put(t, dir, "notes.txt", "mine")
	put(t, dir, "gen/[1].go", "package gen\n")
	put(t, dir, "vendor/sub/scratch.c", "s")
	put(t, dir, "out/built", "ignored")

	s, _, err := takeWith(t, dir)
	var undeclared *UndeclaredFilesError
	if s != nil || !errors.As(err, &undeclared) {
		t.Fatalf("snapshot %v, error %v", s, err)
	}
	want := []string{"gen/[1].go", "new.go", "notes.txt", "vendor/sub/scratch.c"}
	if !slices.Equal(undeclared.Paths, want) {
		t.Fatalf("undeclared = %q, want %q", undeclared.Paths, want)
	}
	for _, word := range append([]string{"git add -N", "without a runner"}, want...) {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("the error does not say %q: %s", word, err)
		}
	}

	// A declaration covers some, intent-to-add the rest.
	_, _, err = takeWith(t, dir, "*.go", "gen/*.go", "vendor/**")
	if !errors.As(err, &undeclared) || !slices.Equal(undeclared.Paths, []string{"notes.txt"}) {
		t.Fatalf("after declaring the sources: %v", err)
	}
	git(t, dir, "add", "-N", "notes.txt")
	s, _, err = takeWith(t, dir, "*.go", "gen/*.go", "vendor/**")
	must(t, err)
	want = []string{".gitignore", ".gitmodules", "gen/[1].go", "main.go", "new.go", "notes.txt", "vendor/sub/lib.c", "vendor/sub/scratch.c"}
	if got := paths(s); !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

func TestSnapshotOfAStandaloneTreeIsItsDeclaredSet(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"cvfile", "src/a.go", "src/deep/b.go", "src/.env", "src/id_rsa", "other/c.go", ".aws/config", "notes"} {
		put(t, dir, p, p)
	}
	for _, catchAll := range [][]string{nil, {"**"}, {"*"}, {"**/*"}, {"*/**"}, {"/etc/passwd", "../x"}} {
		if s, _, err := takeWith(t, dir, catchAll...); !errors.Is(err, ErrNothingDeclared) {
			t.Errorf("inputs %q: snapshot %v, error %v", catchAll, s, err)
		}
	}
	s, log, err := takeWith(t, dir, "cvfile", "./src/**")
	must(t, err)
	if got := paths(s); !slices.Equal(got, []string{"cvfile", "src/a.go", "src/deep/b.go"}) {
		t.Fatalf("sent %q", got)
	}
	var missed []string
	for _, w := range s.WithheldInputs() {
		missed = append(missed, w.Path)
		if !strings.Contains(log, w.Path) {
			t.Errorf("dispatch did not show %q: %s", w.Path, log)
		}
	}
	if !slices.Equal(missed, []string{"src/.env", "src/id_rsa"}) {
		t.Errorf("withheld inputs = %q", missed)
	}
}

// What a goal's inputs name and the snapshot leaves out is shown when it is
// taken, whatever the reason: a name, a key's header, or git's ignore rules.
func TestSnapshotShowsWithheldInputs(t *testing.T) {
	dir := trackedRepo(t, map[string]string{
		".gitignore":       "local.conf\n",
		".env":             "A=1",
		"testdata/key.pem": "fake",
		"testdata/plain":   "-----BEGIN " + "PRIVATE KEY" + "-----\n" + fakeSecret,
		"unrelated.pem":    "fake",
		"main.go":          "package main\n",
	})
	put(t, dir, "local.conf", "ignored")
	s, log, err := takeWith(t, dir, ".env", "testdata/*", "local.conf", "missing")
	must(t, err)
	var missed []string
	for _, w := range s.WithheldInputs() {
		missed = append(missed, w.Path)
		if !strings.Contains(log, w.Path) || !strings.Contains(log, w.Reason) {
			t.Errorf("dispatch did not show %q (%s): %s", w.Path, w.Reason, log)
		}
	}
	if want := []string{".env", "local.conf", "testdata/key.pem", "testdata/plain"}; !slices.Equal(missed, want) {
		t.Errorf("withheld inputs = %q, want %q", missed, want)
	}
	if strings.Contains(log, "unrelated.pem") || !strings.Contains(log, "1 other path(s)") {
		t.Errorf("the rest should be counted, not listed: %s", log)
	}
}

func TestDeclaredInputs(t *testing.T) {
	dir := t.TempDir()
	for p, content := range map[string]string{
		"cvfile": `include extra.cv
obj/{name}.o [reads: include/{name}/**]: src/{name}.c
    cc
app: obj/a.o notes[1].txt
    link
!test [reads: testdata/** $extra]: app
    go test
!other: unrelated.txt
    true
`,
		"extra.cv": "extra = fixtures/*.json\n",
		"src/a.c":  "", "notes[1].txt": "", "unrelated.txt": "",
	} {
		put(t, dir, p, content)
	}
	t.Chdir(dir)
	f, err := os.Open("cvfile")
	must(t, err)
	defer f.Close()
	ast, err := Parse(f)
	must(t, err)
	g, err := BuildGraph(ast, NewVars(), nil, nil)
	must(t, err)
	got, err := g.DeclaredInputs([]string{"test"})
	must(t, err)
	want := []string{"cvfile", "cvfile.baseline.json", "extra.cv", "fixtures/*.json", "include/a/**", `notes\[1].txt`, "src/a.c", "testdata/**"}
	if !slices.Equal(got, want) {
		t.Fatalf("declared = %q\nwant       %q", got, want)
	}
	// Naming the cvfile is not a declaration on its own.
	if none, err := g.DeclaredInputs(nil); err != nil || len(none) != 0 {
		t.Errorf("with no goal: %q, %v", none, err)
	}
	if _, err := g.DeclaredInputs([]string{"no-such-goal"}); err == nil {
		t.Error("an unknown goal declared inputs")
	}

	// The declarations are what a standalone copy of this tree sends.
	s, _, err := takeWith(t, dir, got...)
	must(t, err)
	if want := []string{"cvfile", "extra.cv", "notes[1].txt", "src/a.c"}; !slices.Equal(paths(s), want) {
		t.Fatalf("sent %q, want %q", paths(s), want)
	}
}

// A large file is checked through a temporary file, which is gone at once.
func TestSyncCarriesALargeFileAndLeavesNoSpool(t *testing.T) {
	src := trackedRepo(t, map[string]string{"big": strings.Repeat("large\n", 1<<19)})
	ws := newWorkspace(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	left, err := filepath.Glob(filepath.Join(tmp, "cv-blob-*"))
	must(t, err)
	if len(left) != 0 {
		t.Errorf("left behind %q", left)
	}
}

// A workspace file has exactly the mode it is installed with: the work that
// ran there may have changed more than the owner's executable bit.
func TestResyncRestoresEveryModeBit(t *testing.T) {
	ws := newWorkspace(t)
	src := trackedRepo(t, map[string]string{"a": "a", "b": "b", "run": "#!/bin/sh\n"})
	must(t, os.Chmod(filepath.Join(src, "run"), 0o700))
	syncTo(t, ws, src)
	modes := map[string]os.FileMode{"a": 0o600, "b": 0o664, "run": 0o744}
	for p, mode := range modes {
		must(t, os.Chmod(filepath.Join(ws.Dir(), p), mode))
	}
	_, stats := syncTo(t, ws, src)
	if stats.ModeChanged != 3 || stats.FetchedFiles != 0 {
		t.Errorf("stats = %+v", stats)
	}
	got := map[string]os.FileMode{}
	for p := range maps.Keys(modes) {
		info, err := os.Stat(filepath.Join(ws.Dir(), p))
		must(t, err)
		got[p] = info.Mode()
	}
	if want := map[string]os.FileMode{"a": 0o644, "b": 0o644, "run": 0o755}; !maps.Equal(got, want) {
		t.Errorf("modes = %v, want %v", got, want)
	}
}

func TestWorkspaceUnderWSLMustBeOnExt4(t *testing.T) {
	const drvfs = 0x01021997 // 9p, how WSL2 mounts a Windows drive
	wsl := "5.15.153.1-microsoft-standard-WSL2\n"
	if err := checkWorkspaceFS("/mnt/c/runner", wsl, drvfs); err == nil || !strings.Contains(err.Error(), "ext4") {
		t.Errorf("a Windows drive was accepted: %v", err)
	}
	if err := checkWorkspaceFS("/home/r/ws", wsl, ext4Magic); err != nil {
		t.Error(err)
	}
	if err := checkWorkspaceFS("/tmp/ws", "6.8.0-generic\n", 0x01021994); err != nil {
		t.Errorf("not WSL, so not refused: %v", err)
	}
}

func TestSnapshotNamesGlobWithheldInputs(t *testing.T) {
	dir := trackedRepo(t, map[string]string{".gitignore": "ignored/\n"})
	put(t, dir, "ignored/data.txt", "fixture")
	git(t, dir, "init", "-q", "nested")
	put(t, dir, "nested/source.go", "package nested")
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,missing-submodule")
	snap, log, err := takeWith(t, dir, "ignored/*.txt", "**/nested/*.go", "**/missing-submodule/*.go")
	must(t, err)
	var names []string
	for _, w := range snap.WithheldInputs() {
		names = append(names, w.Path)
	}
	if want := []string{"ignored/data.txt", "missing-submodule", "nested"}; !slices.Equal(names, want) {
		t.Fatalf("reported names %q, want %q; log:\n%s", names, want, log)
	}
}
