// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 🎯T72.1. Every path these tests write or remove is under t.TempDir().

func put(t testing.TB, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func git(t testing.TB, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "protocol.file.allow=always",
		"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// declareAll names every file under dir outright, as a project that reads
// them all would. "cvfile" is there so that an empty tree declares something.
func declareAll(t testing.TB, dir string) []string {
	t.Helper()
	inputs := []string{"cvfile"}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		inputs = append(inputs, escapeGlob(filepath.ToSlash(rel)))
		return err
	}))
	return inputs
}

func take(t testing.TB, dir string) *Snapshot {
	t.Helper()
	s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir, Inputs: declareAll(t, dir), Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func paths(s *Snapshot) []string {
	var out []string
	for _, e := range s.Entries {
		out = append(out, e.Path)
	}
	return out
}

func withheld(s *Snapshot) []string {
	var out []string
	for _, w := range s.Withheld {
		out = append(out, w.Path)
	}
	return out
}

func newWorkspace(t testing.TB) *Workspace {
	t.Helper()
	root := t.TempDir()
	ws, err := OpenWorkspace(filepath.Join(root, "ws"), filepath.Join(root, "ws.json"))
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func syncTo(t testing.TB, ws *Workspace, src string) (*Snapshot, *SyncStats) {
	t.Helper()
	s := take(t, src)
	st, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)})
	if err != nil {
		t.Fatal(err)
	}
	return s, st
}

// readTree describes every file under dir by reading it, with no help
// from the snapshot code: path -> kind, executable bit and content.
func readTree(t testing.TB, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == ".cv" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			got[rel] = "link " + target
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		kind := "file "
		if info.Mode()&0o100 != 0 {
			kind = "exec "
		}
		got[rel] = kind + string(data)
		return err
	}))
	return got
}

func sameTree(t testing.TB, want, got string) {
	t.Helper()
	w, g := readTree(t, want), readTree(t, got)
	if !maps.Equal(w, g) {
		for k := range w {
			if w[k] != g[k] {
				t.Errorf("%q differs or is missing in %s", k, got)
			}
		}
		for k := range g {
			if _, ok := w[k]; !ok {
				t.Errorf("%q is in %s only", k, got)
			}
		}
		t.Fatal("trees differ")
	}
}

func TestSnapshotListsTrackedAndUnignoredFiles(t *testing.T) {
	sub := t.TempDir()
	git(t, sub, "init", "-q")
	put(t, sub, "lib.c", "lib")
	put(t, sub, ".gitignore", "*.o\n")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-qm", "x")

	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, ".gitignore", "out/\n")
	put(t, dir, "tracked", "committed")
	put(t, dir, "gone", "tracked, then deleted")
	put(t, dir, "run.sh", "#!/bin/sh\n")
	must(t, os.Chmod(filepath.Join(dir, "run.sh"), 0o755))
	must(t, os.Symlink("tracked", filepath.Join(dir, "link")))
	git(t, dir, "submodule", "add", "-q", sub, "vendor/sub")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "x")
	put(t, dir, "tracked", "edited, not committed")
	must(t, os.Remove(filepath.Join(dir, "gone")))
	put(t, dir, "new file é.txt", "untracked")
	put(t, dir, "out/ignored", "no")
	put(t, dir, "vendor/sub/untracked", "u")
	put(t, dir, "vendor/sub/x.o", "no")
	put(t, dir, "clone/inner", "another repository's file")
	git(t, filepath.Join(dir, "clone"), "init", "-q")

	s := take(t, dir)
	want := []string{".gitignore", ".gitmodules", "link", "new file é.txt", "run.sh", "tracked",
		"vendor/sub/.gitignore", "vendor/sub/lib.c", "vendor/sub/untracked"}
	if got := paths(s); !slices.Equal(got, want) {
		t.Fatalf("paths = %q\nwant    %q", got, want)
	}
	// A file that is left out is always named, never silently missing: the
	// nested repository, and the ignored files the inputs name.
	if got := withheld(s); !slices.Equal(got, []string{"clone", "out/ignored", "vendor/sub/x.o"}) {
		t.Errorf("withheld = %q", got)
	}
	for _, e := range s.Entries {
		sum := func(b string) string { h := sha256.Sum256([]byte(b)); return hex.EncodeToString(h[:]) }
		switch e.Path {
		case "tracked":
			if e.Type != EntryFile || e.Exec || e.Size != 21 || e.SHA256 != sum("edited, not committed") {
				t.Errorf("tracked: %+v", e)
			}
		case "run.sh":
			if !e.Exec {
				t.Errorf("run.sh lost its executable bit")
			}
		case "link":
			if e.Type != EntrySymlink || e.Target != "tracked" || e.SHA256 != sum("tracked") {
				t.Errorf("link: %+v", e)
			}
		}
	}

	before := s.RootHash
	put(t, dir, "tracked", "edited, not committeD")
	if take(t, dir).RootHash == before {
		t.Error("the root hash did not change with a file's content")
	}
}

func TestSnapshotNamesASubmoduleThatIsNotCheckedOut(t *testing.T) {
	sub := t.TempDir()
	git(t, sub, "init", "-q")
	put(t, sub, "lib.c", "lib")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-qm", "x")
	origin := t.TempDir()
	git(t, origin, "init", "-q")
	git(t, origin, "submodule", "add", "-q", sub, "sub")
	git(t, origin, "commit", "-qm", "x")
	dir := filepath.Join(t.TempDir(), "clone")
	git(t, origin, "clone", "-q", origin, dir)
	s := take(t, dir)
	if len(s.Withheld) != 1 || s.Withheld[0].Path != "sub" || !strings.Contains(s.Withheld[0].Reason, "not checked out") {
		t.Fatalf("withheld = %+v", s.Withheld)
	}
}

func TestSnapshotWithNoGitListsEveryFile(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, ".gitignore", "a\n") // means nothing without a repository
	put(t, dir, "a", "")
	put(t, dir, "b/c", "c")
	must(t, syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600))
	s := take(t, dir)
	if got := paths(s); !slices.Equal(got, []string{".gitignore", "a", "b/c"}) {
		t.Fatalf("paths = %q", got)
	}
	if got := withheld(s); !slices.Equal(got, []string{"pipe"}) {
		t.Errorf("withheld = %q", got)
	}
}

// A directory another repository ignores is not that repository's: asking
// it for the files would answer "none".
func TestSnapshotOfADirectoryAnOuterRepositoryIgnores(t *testing.T) {
	outer := t.TempDir()
	git(t, outer, "init", "-q")
	put(t, outer, ".gitignore", "ws/\n")
	put(t, outer, "ws/a", "a")
	if got := paths(take(t, filepath.Join(outer, "ws"))); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("paths = %q", got)
	}
}

// If git cannot answer, the snapshot fails. Falling back to "every file"
// would send the ignored ones, secrets included.
func TestSnapshotFailsWhenGitDoes(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, ".git", "gitdir: /nonexistent/gitdir\n")
	put(t, dir, "a", "a")
	if s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir}); err == nil {
		t.Fatalf("took a snapshot of a broken repository: %q", paths(s))
	}
}

// cv is run from git hooks, where git exports GIT_DIR and GIT_INDEX_FILE.
func TestSnapshotIgnoresTheCallersGitEnvironment(t *testing.T) {
	other, dir := t.TempDir(), t.TempDir()
	git(t, other, "init", "-q")
	git(t, dir, "init", "-q")
	put(t, dir, ".gitignore", "a\n")
	put(t, dir, "a", "tracked although ignored, so only this index knows it")
	git(t, dir, "add", "-f", "a")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	if got := paths(take(t, dir)); !slices.Equal(got, []string{".gitignore", "a"}) {
		t.Fatalf("paths = %q", got)
	}
}

func TestSnapshotWithholdsCredentialNames(t *testing.T) {
	secret := []string{".env", ".env.local", "sub/.envrc", "a.pem", "b.KEY", "c.p12", "d.keystore", ".netrc",
		".npmrc", "id_ed25519", "id_rsa", "sub/ID_ECDSA", "id_dsa", "id_ecdsa_sk", "id_ed25519_sk", "credentials.json", "credentials-prod.json", "AuthKey_X.p8",
		"application_default_credentials.json", "service-account-dev.json", "client_secret_1.json", "cache.keychain", "login.keychain-db",
		"dev.token", "token.json", "production.env", ".docker/config.json", ".kube/config", ".config/gh/hosts.yml", ".cargo/credentials.toml"}
	dirs := []string{".ssh", "sub/.azure", "project/.config/gcloud"}
	plain := []string{"environment", "keys.go", "credentials.go", "valid_id.go", "pem.txt", "id_pool.h", "id_pool.c", "id_test/fixture",
		"id_rsa_test.go", "id_dsa.c", "id_ecdsa.go", "id_ed25519.pub", "id_rsa.pub"}
	for _, mode := range []string{"git", "no git"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			for _, p := range append(slices.Clone(secret), plain...) {
				put(t, dir, p, p)
			}
			for _, p := range dirs {
				put(t, dir, p+"/config", "dummy")
			}
			put(t, dir, ".cv/state.json", "{}")
			if mode == "git" {
				git(t, dir, "init", "-q")
				git(t, dir, "add", "-f", ".")
			}
			s := take(t, dir)
			want := slices.Sorted(slices.Values(plain))
			if got := paths(s); !slices.Equal(got, want) {
				t.Fatalf("sent %q, want %q", got, want)
			}
			got := withheld(s)
			for _, p := range append(slices.Clone(secret), dirs...) {
				if !slices.Contains(got, p) {
					t.Errorf("%q was withheld without saying so: %q", p, got)
				}
			}
		})
	}
}

func awkwardTree(t testing.TB) string {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, "plain", "plain\r\nbytes\x00\xff")
	put(t, dir, "empty", "")
	put(t, dir, "with space/and 'quote' \"two\"", "q")
	put(t, dir, "uni/žluťoučký/日本", "u")
	put(t, dir, "new\nline", "n")
	put(t, dir, "bin/tool", "#!/bin/sh\n")
	put(t, dir, "copy1", "same content")
	put(t, dir, "copy2", "same content")
	put(t, dir, "deleted", "x")
	must(t, os.Chmod(filepath.Join(dir, "bin/tool"), 0o755))
	must(t, os.Symlink("../plain", filepath.Join(dir, "bin/link")))
	must(t, os.Symlink("/nonexistent/elsewhere", filepath.Join(dir, "dangling")))
	must(t, os.Symlink("uni", filepath.Join(dir, "dirlink")))
	git(t, dir, "add", ".")
	must(t, os.Remove(filepath.Join(dir, "deleted")))
	return dir
}

func TestMaterialisedSnapshotIsTheSameTree(t *testing.T) {
	src := awkwardTree(t)
	ws := newWorkspace(t)
	s, st := syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	if back := take(t, ws.Dir()); back.RootHash != s.RootHash {
		t.Fatalf("root hash %s came back as %s", s.RootHash, back.RootHash)
	}
	// The two copies of one content travel once.
	distinct := int64(len("plain\r\nbytes\x00\xff" + "q" + "u" + "n" + "#!/bin/sh\n" + "same content"))
	if st.FetchedBytes != distinct {
		t.Errorf("fetched %d bytes, want %d", st.FetchedBytes, distinct)
	}
}

func TestResyncMovesOnlyWhatChanged(t *testing.T) {
	src := t.TempDir()
	git(t, src, "init", "-q")
	put(t, src, "same", "same")
	put(t, src, "edited", "before")
	put(t, src, "dir/gone", "gone")
	put(t, src, "tool", "tool")
	put(t, src, "old/name", "moved, not edited")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	in := func(p string) string { return filepath.Join(ws.Dir(), p) }

	put(t, ws.Dir(), "out/built.o", "object")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, p := range []string{"same", "tool", "out/built.o"} {
		must(t, os.Chtimes(in(p), past, past))
	}

	put(t, src, "edited", "after!")
	put(t, src, "added", "added")
	must(t, os.RemoveAll(filepath.Join(src, "dir")))
	must(t, os.Chmod(filepath.Join(src, "tool"), 0o755))
	must(t, os.Rename(filepath.Join(src, "old"), filepath.Join(src, "new")))
	_, st := syncTo(t, ws, src)

	if st.FetchedFiles != 2 || st.FetchedBytes != int64(len("after!")+len("added")) {
		t.Errorf("fetched %d files, %d bytes; want the edited and the added one", st.FetchedFiles, st.FetchedBytes)
	}
	if st.Written != 3 || st.Removed != 2 {
		t.Errorf("wrote %d and removed %d, want 3 and 2", st.Written, st.Removed)
	}
	if _, err := os.Lstat(in("dir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the emptied directory is still there")
	}
	for _, p := range []string{"same", "tool", "out/built.o"} {
		info, err := os.Stat(in(p))
		if err != nil || !info.ModTime().Equal(past) {
			t.Errorf("%s: mtime moved (%v)", p, err)
		}
	}
	if b, _ := os.ReadFile(in("out/built.o")); string(b) != "object" {
		t.Errorf("the build output is %q", b)
	}
	must(t, os.RemoveAll(in("out")))
	sameTree(t, src, ws.Dir())

	_, st = syncTo(t, ws, src)
	if st.Written+st.Removed+st.FetchedFiles+st.ModeChanged != 0 {
		t.Errorf("an unchanged tree was not left alone: %+v", st)
	}
}

// A leg can rewrite a source file (a formatter, a generator). The next leg
// must still start from the snapshot, whatever the last manifest said.
func TestResyncRestoresFilesTheWorkspaceChanged(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "aaaa")
	put(t, src, "b", "bbbb")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	info, err := os.Stat(filepath.Join(ws.Dir(), "a"))
	must(t, err)
	put(t, ws.Dir(), "a", "AAAA") // same size, and the same mtime
	must(t, os.Chtimes(filepath.Join(ws.Dir(), "a"), info.ModTime(), info.ModTime()))
	must(t, os.Remove(filepath.Join(ws.Dir(), "b")))
	_, st := syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	if st.Written != 2 {
		t.Errorf("wrote %d files, want 2", st.Written)
	}
}

// Written files are new to the workspace whatever their mtime at the source,
// so a tool that compares mtimes rebuilds from them.
func TestWrittenFilesAreNewerThanBuildOutputs(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "1")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	put(t, ws.Dir(), "a.o", "built from 1")
	out, err := os.Stat(filepath.Join(ws.Dir(), "a.o"))
	must(t, err)
	time.Sleep(20 * time.Millisecond)
	put(t, src, "a", "2")
	old := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(filepath.Join(src, "a"), old, old))
	syncTo(t, ws, src)
	in, err := os.Stat(filepath.Join(ws.Dir(), "a"))
	must(t, err)
	if !in.ModTime().After(out.ModTime()) {
		t.Errorf("the new source (%v) is not newer than the output (%v)", in.ModTime(), out.ModTime())
	}
}

func TestResyncAcrossTypeChanges(t *testing.T) {
	src := t.TempDir()
	put(t, src, "x", "file")
	put(t, src, "d/inner", "in a directory")
	put(t, src, "Name", "case")
	ws := newWorkspace(t)
	syncTo(t, ws, src)

	must(t, os.Remove(filepath.Join(src, "x")))
	put(t, src, "x/now/a/dir", "deep")
	must(t, os.RemoveAll(filepath.Join(src, "d")))
	must(t, os.Symlink("x", filepath.Join(src, "d")))
	must(t, os.Rename(filepath.Join(src, "Name"), filepath.Join(src, "name")))
	syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())

	// And back: d is a symlink whose snapshot successor is a directory.
	// Following it would write inside x.
	must(t, os.Remove(filepath.Join(src, "d")))
	put(t, src, "d/inner", "in a directory again")
	syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
}

func TestSyncNeverWritesOutsideTheWorkspace(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	put(t, outside, "f", "precious")
	put(t, src, "a/f", "1")
	put(t, src, "a/g", "1")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	// A recipe replaces a source directory with a link out of the workspace.
	must(t, os.RemoveAll(filepath.Join(ws.Dir(), "a")))
	must(t, os.Symlink(outside, filepath.Join(ws.Dir(), "a")))
	must(t, os.Remove(filepath.Join(src, "a/f")))
	put(t, src, "a/g", "2")
	syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	if got := readTree(t, outside); len(got) != 1 || got["f"] != "file precious" {
		t.Fatalf("the directory outside is now %q", got)
	}

	for _, p := range []string{"../escape", "/abs", "a/../../b", ".git/hooks/pre-commit", ".GIT/config", ".cv/state.json", "a//b", ""} {
		s := &Snapshot{Entries: []SnapshotEntry{{Path: p, Type: EntrySymlink, Target: "x", Size: 1, SHA256: hashString("x")}}}
		s.RootHash = s.computeRoot()
		if _, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)}); err == nil {
			t.Errorf("a manifest naming %q was accepted", p)
		}
	}
	s := take(t, src)
	s.Entries[0].Exec = !s.Entries[0].Exec
	if _, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)}); err == nil {
		t.Error("a manifest that does not match its root hash was accepted")
	}
}

func TestWorkspaceRefusesADirectoryItDidNotMake(t *testing.T) {
	root := t.TempDir()
	put(t, root, "project/work", "precious")
	if _, err := OpenWorkspace(filepath.Join(root, "project"), filepath.Join(root, "s.json")); err == nil {
		t.Fatal("adopted a directory with files in it")
	}
	if _, err := OpenWorkspace(filepath.Join(root, "ws"), filepath.Join(root, "ws", "s.json")); err == nil {
		t.Fatal("accepted its own record inside the workspace")
	}
}

type blobsFunc func(ctx context.Context, sha256s []string, put func(string, io.Reader) error) error

func (f blobsFunc) Fetch(ctx context.Context, sha256s []string, put func(string, io.Reader) error) error {
	return f(ctx, sha256s, put)
}

// A sync that fails while fetching has changed nothing, says so, and does
// not fetch again what it already has.
func TestInterruptedSyncResumes(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "old")
	put(t, src, "z", "zzz")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	before := readTree(t, ws.Dir())

	put(t, src, "a", "first")
	put(t, src, "b", "second")
	must(t, os.Remove(filepath.Join(src, "z")))
	s := take(t, src)
	_, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: blobsFunc(func(ctx context.Context, hs []string, put func(string, io.Reader) error) error {
		if len(hs) != 2 {
			t.Errorf("asked for %d contents, want 2", len(hs))
		}
		if err := s.TreeBlobs(src).Fetch(ctx, hs[:1], put); err != nil {
			return err
		}
		return errors.New("link dropped")
	})})
	if err == nil || !strings.Contains(err.Error(), "link dropped") {
		t.Fatalf("err = %v", err)
	}
	if after := readTree(t, ws.Dir()); !maps.Equal(before, after) {
		t.Errorf("a failed fetch changed the workspace: %q", after)
	}
	// Meanwhile something is built from the older tree.
	time.Sleep(20 * time.Millisecond)
	put(t, ws.Dir(), "a.o", "built from old")
	built, err := os.Stat(filepath.Join(ws.Dir(), "a.o"))
	must(t, err)
	time.Sleep(20 * time.Millisecond)
	// A new process opens the same workspace.
	ws, err = OpenWorkspace(ws.dir, ws.statePath)
	must(t, err)
	_, st := syncTo(t, ws, src)
	for _, p := range []string{"a", "b"} {
		if info, err := os.Stat(filepath.Join(ws.Dir(), p)); err != nil || !info.ModTime().After(built.ModTime()) {
			t.Errorf("%s is not newer than what was built before it arrived (%v)", p, err)
		}
	}
	must(t, os.Remove(filepath.Join(ws.Dir(), "a.o")))
	if st.FetchedFiles != 1 {
		t.Errorf("fetched %d files after resuming, want the one that was missing", st.FetchedFiles)
	}
	sameTree(t, src, ws.Dir())
}

// Bytes that do not match the manifest never reach the workspace. That is
// a lying sender, and also a file edited after its snapshot was taken.
func TestSyncRefusesContentThatIsNotTheSnapshots(t *testing.T) {
	src := t.TempDir()
	put(t, src, "earlier", "goes away with the next snapshot")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	before := readTree(t, ws.Dir())
	must(t, os.Remove(filepath.Join(src, "earlier")))
	put(t, src, "a", "as it was")
	s := take(t, src)
	put(t, src, "a", "as it is!")
	_, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)})
	if !errors.Is(err, ErrBlobMismatch) || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("err = %v, want ErrBlobMismatch naming the file", err)
	}
	if got := readTree(t, ws.Dir()); !maps.Equal(got, before) {
		t.Errorf("the workspace holds %q", got)
	}

	// Content that never comes, or that was not asked for, is as bad.
	s = take(t, src)
	for name, send := range map[string]map[string]string{
		"nothing":          {},
		"something else":   {hashString("other"): "other"},
		"the wrong length": {s.Entries[0].SHA256: "as it is! and more"},
	} {
		_, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: blobsFunc(func(_ context.Context, _ []string, put func(string, io.Reader) error) error {
			for h, content := range send {
				if err := put(h, strings.NewReader(content)); err != nil {
					return err
				}
			}
			return nil
		})})
		if got := readTree(t, ws.Dir()); err == nil || !maps.Equal(got, before) {
			t.Errorf("sent %s: err = %v, and the workspace holds %q", name, err, got)
		}
	}

	_, st := syncTo(t, ws, src)
	if st.Written != 1 {
		t.Errorf("wrote %d after a new snapshot", st.Written)
	}
	sameTree(t, src, ws.Dir())
}

func TestSyncRefusesToDeleteBuildOutputsInTheWay(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "a")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	put(t, ws.Dir(), "gen/built", "output")
	put(t, src, "gen", "now a file")
	s := take(t, src)
	_, err := ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)})
	if err == nil || !strings.Contains(err.Error(), "gen/built") {
		t.Fatalf("err = %v, want one naming gen/built", err)
	}
	if b, _ := os.ReadFile(filepath.Join(ws.Dir(), "gen/built")); string(b) != "output" {
		t.Errorf("the output is %q", b)
	}
}

// 🎯T72.1's consistency rule. The hook edits the file after its bytes were
// read and before it is stat-ed again, at the same size.
func TestFileChangedWhileHashingIsHashedAgain(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "a", strings.Repeat("1", 100))
	edits := 0
	snapshotHashed = func(p string) {
		if edits++; edits <= 2 {
			if err := os.WriteFile(p, bytes.Repeat([]byte{byte('1' + edits)}, 100), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { snapshotHashed = nil })
	s := take(t, dir)
	if edits != 3 {
		t.Errorf("hashed %d times, want 3", edits)
	}
	if want := hashString(strings.Repeat("3", 100)); s.Entries[0].SHA256 != want {
		t.Errorf("the entry does not name what is on disk")
	}

	snapshotHashed = func(p string) { edits++; put(t, dir, "a", strings.Repeat("x", edits)) }
	if _, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir}); err == nil || !strings.Contains(err.Error(), "a") {
		t.Errorf("a file that never settles gave err = %v", err)
	}
}

func TestSnapshotCacheSkipsUnchangedFilesOnly(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "a", "aaaa")
	put(t, dir, "b", "bbbb")
	file := filepath.Join(t.TempDir(), "cache.json")
	snap := func() (*Snapshot, int) {
		n := 0
		snapshotHashed = func(string) { n++ }
		defer func() { snapshotHashed = nil }()
		cache := LoadSnapshotCache(file) // as a new process would
		s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir, Cache: cache, Inputs: declareAll(t, dir)})
		must(t, err)
		must(t, cache.Save(file))
		return s, n
	}
	first, n := snap()
	if n != 2 {
		t.Fatalf("hashed %d files at first, want 2", n)
	}
	firstRecord, err := os.Stat(file)
	must(t, err)
	if again, n := snap(); n != 0 || again.RootHash != first.RootHash {
		t.Errorf("hashed %d files of an unchanged tree", n)
	}
	warmRecord, err := os.Stat(file)
	must(t, err)
	if !os.SameFile(firstRecord, warmRecord) {
		t.Error("rewrote an unchanged snapshot cache")
	}
	// Same size and same mtime: (path, mtime, size) cannot see this edit.
	info, err := os.Stat(filepath.Join(dir, "a"))
	must(t, err)
	put(t, dir, "a", "AAAA")
	must(t, os.Chtimes(filepath.Join(dir, "a"), info.ModTime(), info.ModTime()))
	if s, n := snap(); n != 1 || s.RootHash == first.RootHash {
		t.Errorf("an edit that kept size and mtime was missed (hashed %d)", n)
	}
	must(t, os.WriteFile(file, []byte("not json"), 0o644))
	if _, n := snap(); n != 2 {
		t.Errorf("hashed %d files with a corrupt cache, want 2", n)
	}
}

func TestSyncVerifiesManifestMetadata(t *testing.T) {
	src := t.TempDir()
	put(t, src, "file", "bytes")
	must(t, os.Symlink("file", filepath.Join(src, "link")))
	ws := newWorkspace(t)
	original, _ := syncTo(t, ws, src)
	for name, edit := range map[string]func([]SnapshotEntry){
		"file size":   func(es []SnapshotEntry) { es[0].Size++ },
		"file target": func(es []SnapshotEntry) { es[0].Target = "link" },
		"link size":   func(es []SnapshotEntry) { es[1].Size++ },
		"link exec":   func(es []SnapshotEntry) { es[1].Exec = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := *original
			s.Entries = slices.Clone(s.Entries)
			edit(s.Entries)
			s.RootHash = s.computeRoot()
			if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: &s, Blobs: s.TreeBlobs(src)}); err == nil {
				t.Fatal("certified an impossible snapshot")
			}
		})
	}
}

func TestSyncSeparatesHardLinkedModes(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "same")
	put(t, src, "b", "same")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	a, b := filepath.Join(ws.Dir(), "a"), filepath.Join(ws.Dir(), "b")
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.Link(a, outside))
	must(t, os.Remove(b))
	must(t, os.Link(a, b))
	must(t, os.Chmod(filepath.Join(src, "a"), 0o755))
	syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	info, err := os.Stat(outside)
	must(t, err)
	if info.Mode().Perm() != 0o644 {
		t.Fatal("changed the mode of a hard link outside the workspace")
	}
}

func TestSyncResumedContentDoesNotShareMetadata(t *testing.T) {
	src := t.TempDir()
	put(t, src, "a", "same")
	s := take(t, src)
	ws := newWorkspace(t)
	outside := t.TempDir()
	put(t, outside, "key", "same")
	key := filepath.Join(outside, "key")
	must(t, os.Chmod(key, 0o755))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	must(t, os.Chtimes(key, past, past))
	must(t, os.MkdirAll(filepath.Join(ws.Dir(), syncDir), 0o755))
	must(t, os.Link(key, filepath.Join(ws.Dir(), stagedName(s.Entries[0].SHA256))))
	_, st := syncTo(t, ws, src)
	sameTree(t, src, ws.Dir())
	info, err := os.Stat(key)
	must(t, err)
	if st.FetchedFiles != 0 || !info.ModTime().Equal(past) || info.Mode().Perm() != 0o755 {
		t.Fatalf("resume changed its hard-linked source or fetched again: %+v, %v", st, info)
	}
}

func TestSyncRejectsUnsearchableOwnedDirectory(t *testing.T) {
	src := t.TempDir()
	put(t, src, "d/sub/file", "owned")
	ws := newWorkspace(t)
	syncTo(t, ws, src)
	dir := filepath.Join(ws.Dir(), "d")
	must(t, os.Chmod(dir, 0o600))
	t.Cleanup(func() { must(t, os.Chmod(dir, 0o755)) })
	if _, err := os.Lstat(filepath.Join(dir, "sub")); !errors.Is(err, fs.ErrPermission) {
		t.Skip("test identity can search the directory")
	}
	if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: take(t, t.TempDir())}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("wanted the search error, got %v", err)
	}
}

func TestSyncRejectsReplacedRoots(t *testing.T) {
	for _, replacement := range []string{"workspace", "record parent", "record"} {
		t.Run(replacement, func(t *testing.T) {
			base, outside := t.TempDir(), t.TempDir()
			must(t, os.Mkdir(filepath.Join(base, "records"), 0o755))
			ws, err := OpenWorkspace(filepath.Join(base, "ws"), filepath.Join(base, "records", "ws.json"))
			must(t, err)
			switch replacement {
			case "workspace":
				must(t, os.Rename(ws.dir, ws.dir+".old"))
				must(t, os.Symlink(outside, ws.dir))
			case "record parent":
				parent := filepath.Dir(ws.statePath)
				must(t, os.Rename(parent, parent+".old"))
				must(t, os.Symlink(outside, parent))
			case "record":
				must(t, os.Rename(ws.statePath, ws.statePath+".old"))
				must(t, os.Symlink(filepath.Join(outside, "record"), ws.statePath))
			}
			if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: take(t, t.TempDir())}); err == nil {
				t.Fatal("accepted a substituted path")
			}
			if got := readTree(t, outside); len(got) != 0 {
				t.Fatalf("wrote outside the workspace: %v", got)
			}
		})
	}
}

func TestSyncProtectsUnownedCollisions(t *testing.T) {
	for _, target := range []string{"gen", "gen/child"} {
		t.Run(target, func(t *testing.T) {
			src := t.TempDir()
			put(t, src, target, "source")
			ws := newWorkspace(t)
			put(t, ws.Dir(), "gen", "output")
			before := readTree(t, ws.Dir())
			s := take(t, src)
			if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)}); err == nil {
				t.Fatal("accepted a collision with build output")
			}
			reopened, err := OpenWorkspace(ws.dir, ws.statePath)
			must(t, err)
			syncTo(t, reopened, t.TempDir())
			if after := readTree(t, ws.Dir()); !maps.Equal(before, after) {
				t.Fatalf("changed the build output: %v", after)
			}
		})
	}
}

func TestSyncPreservesStateDirCollision(t *testing.T) {
	ws := newWorkspace(t)
	put(t, ws.Dir(), ".cv", "output")
	src := t.TempDir()
	put(t, src, "file", "content")
	s := take(t, src)
	put(t, src, "file", "edited")
	if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)}); err == nil {
		t.Fatal("accepted the sync")
	}
	b, err := os.ReadFile(filepath.Join(ws.Dir(), ".cv"))
	must(t, err)
	if string(b) != "output" {
		t.Fatal("changed the output")
	}
}

func TestSnapshotUsesGitWorkingTreeSpelling(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "core.ignorecase", "true")
	put(t, dir, "Dir/Foo", "tracked")
	git(t, dir, "add", ".")
	if _, err := os.Stat(filepath.Join(dir, "dir")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem distinguishes directory case")
	}
	must(t, os.Rename(filepath.Join(dir, "Dir", "Foo"), filepath.Join(dir, "Dir", "foo")))
	must(t, os.Rename(filepath.Join(dir, "Dir"), filepath.Join(dir, "dir")))
	if got := paths(take(t, dir)); !slices.Equal(got, []string{"dir/foo"}) {
		t.Fatalf("snapshot names %v, want dir/foo", got)
	}
}

func TestSyncRefusesFilesystemAliases(t *testing.T) {
	for _, names := range [][2]string{{"B", "b"}, {"é", "e\u0301"}} {
		t.Run(names[0], func(t *testing.T) {
			probe := t.TempDir()
			put(t, probe, names[0], "one")
			if _, err := os.Lstat(filepath.Join(probe, names[1])); errors.Is(err, fs.ErrNotExist) {
				t.Skip("filesystem permits both names")
			}
			ws := newWorkspace(t)
			s := &Snapshot{Entries: []SnapshotEntry{
				linkEntry(names[0]+"/one", "target"),
				linkEntry(names[1]+"/two", "target"),
			}}
			slices.SortFunc(s.Entries, func(a, b SnapshotEntry) int { return strings.Compare(a.Path, b.Path) })
			s.RootHash = s.computeRoot()
			if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: s}); err == nil {
				t.Fatal("accepted two spellings of the same directory")
			}
			if got, err := os.ReadDir(ws.Dir()); err != nil || len(got) != 0 {
				t.Fatalf("changed workspace before refusing: %v, %v", got, err)
			}
		})
	}
}

// Every key here is fabricated: a header line followed by the word "fake".
func TestSnapshotWithholdsPrivateKeyContentAndNestedGit(t *testing.T) {
	dir := t.TempDir()
	cache := &SnapshotCache{}
	header := func(kind string) string { return "-----BEGIN " + kind + "PRIVATE KEY-----\nfake\n" }
	cert := "-----BEGIN CERTIFICATE-----\n"
	secret := map[string]string{
		"renamed":   header("OPENSSH "),
		"bom":       "\ufeff\r\n  " + header("RSA "),
		"pgp":       "-----BEGIN PGP PRIVATE KEY" + " BLOCK-----\nfake\n",
		"ssh2":      "---- BEGIN SSH2 ENCRYPTED PRIVATE KEY" + " ----\nfake\n",
		"putty":     "PuTTY-User-Key-File-" + "3: ssh-ed25519\nfake\n",
		"bundle":    cert + strings.Repeat("x", 32*1024-len(cert)-3) + header(""),
		"account-1": `{"type": "service_account", "private_key": "-----BEGIN ` + `PRIVATE KEY-----\nfake\n"}`,
	}
	plain := map[string]string{
		"id_pool.c":   "source",
		"testcert.go": "package x\n\nconst key = `" + header("RSA ") + "`\n",
		"notes.md":    "A key file starts with\n" + header(""),
		"ca.crt":      cert + "fake\n",
		"data.json":   `{"private_key": null}`,
		"public":      "-----BEGIN PUBLIC KEY-----\nfake\n",
		"empty":       "",
	}
	for p, content := range secret {
		put(t, dir, p, content)
	}
	for p, content := range plain {
		put(t, dir, p, content)
	}
	put(t, dir, "nested/.gitignore", "ignored\n")
	put(t, dir, "nested/ignored", "do not send")
	git(t, filepath.Join(dir, "nested"), "init", "-q")
	for range 2 { // the second pass answers from the cache
		s, err := TakeSnapshot(t.Context(), &SnapshotArgs{Dir: dir, Cache: cache, Inputs: declareAll(t, dir)})
		must(t, err)
		if want := slices.Sorted(maps.Keys(plain)); !slices.Equal(paths(s), want) {
			t.Errorf("sent %q, want %q", paths(s), want)
		}
		for p := range secret {
			if !slices.Contains(withheld(s), p) {
				t.Errorf("%q was not reported withheld: %q", p, withheld(s))
			}
		}
	}
}

func TestSyncRecoveryOnlyOwnsInstalledPaths(t *testing.T) {
	ws := newWorkspace(t)
	root, err := os.OpenRoot(ws.dir)
	must(t, err)
	defer root.Close()
	records, err := os.OpenRoot(filepath.Dir(ws.statePath))
	must(t, err)
	defer records.Close()
	must(t, root.MkdirAll(syncDir, 0o700))
	put(t, ws.dir, syncDir+"/owned-a", "first prepared source")
	put(t, ws.dir, syncDir+"/owned-b", "second prepared source")
	put(t, ws.dir, "b", "unrelated build output")
	ws.state.Pending = map[string]string{"a": "owned-a", "b": "owned-b"}
	must(t, ws.save(records))
	// The first rename happened. The second one did not.
	must(t, root.Link(syncDir+"/owned-a", "a"))
	reopened, err := OpenWorkspace(ws.dir, ws.statePath)
	must(t, err)
	syncTo(t, reopened, t.TempDir())
	if got := readTree(t, ws.dir); !maps.Equal(got, map[string]string{"b": "file unrelated build output"}) {
		t.Fatalf("recovery claimed a planned path or forgot an installed one: %v", got)
	}
}

func TestSnapshotReclassifiesLegacyDigest(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "renamed")
	put(t, dir, "renamed", "-----BEGIN "+"PRIVATE KEY"+"-----\nfake")
	time.Sleep(fineTick)
	info, err := os.Stat(name)
	must(t, err)
	legacy, ok := statOf(info)
	if !ok {
		t.Skip("hash caching requires filesystem identity")
	}
	legacy.SHA256 = hashString("legacy cache")
	canonical, err := filepath.EvalSymlinks(dir)
	must(t, err)
	cache := &SnapshotCache{dir: canonical, files: map[string]hashedFile{"renamed": legacy}}
	s, err := TakeSnapshot(t.Context(), &SnapshotArgs{Dir: dir, Cache: cache, Inputs: declareAll(t, dir)})
	must(t, err)
	if len(s.Entries) != 0 || !slices.Equal(withheld(s), []string{"renamed"}) {
		t.Fatalf("trusted the legacy hash without classifying its content: %v", paths(s))
	}
}

func TestSnapshotUsesSubmoduleWorkingTreeSpelling(t *testing.T) {
	sub := t.TempDir()
	git(t, sub, "init", "-q")
	put(t, sub, "source", "content")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-qm", "submodule")
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "core.ignorecase", "true")
	git(t, dir, "submodule", "add", "-q", sub, "Vendor/Sub")
	// A case-only working-tree change can leave the gitlink spelling unchanged.
	if _, err := os.Stat(filepath.Join(dir, "vendor")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem distinguishes directory case")
	}
	must(t, os.Rename(filepath.Join(dir, "Vendor", "Sub"), filepath.Join(dir, "Vendor", "sub")))
	must(t, os.Rename(filepath.Join(dir, "Vendor"), filepath.Join(dir, "vendor")))
	if got := paths(take(t, dir)); !slices.Equal(got, []string{".gitmodules", "vendor/sub/source"}) {
		t.Fatalf("snapshot names %q", got)
	}
}

func TestWorkspaceWithoutBirthIsSingleUse(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		ws := newWorkspace(t)
		// Model the fresh, recordless state returned on a filesystem
		// without birth times, even on hosts where they are available.
		must(t, os.Remove(ws.statePath))
		ws.record = nil
		ws.state.DirBirth, ws.state.ParentBirth = 0, 0
		if !errors.Is(ws.state.checkBirth(0, 0), errBirthUnavailable) {
			t.Fatal("accepted missing birth times")
		}
		src := t.TempDir()
		put(t, src, "file", "source")
		want := "source"
		if occupied {
			want = "foreign"
			put(t, ws.Dir(), "file", want)
		} else {
			syncTo(t, ws, src)
		}
		if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: take(t, t.TempDir())}); err == nil {
			t.Fatal("reused a nonempty workspace without birth times")
		}
		got, err := os.ReadFile(filepath.Join(ws.Dir(), "file"))
		if err != nil || string(got) != want {
			t.Fatalf("lost %q: %q, %v", want, got, err)
		}
	}
}

func TestWorkspaceIdentityEvidence(t *testing.T) {
	for _, change := range []string{"path", "tree birth", "parent birth", "legacy", "missing tree birth", "missing parent birth", "record contents"} {
		t.Run(change, func(t *testing.T) {
			ws := newWorkspace(t)
			src := t.TempDir()
			put(t, src, "owned", "keep")
			syncTo(t, ws, src)
			switch change {
			case "path":
				ws.state.Dir += "-other"
			case "tree birth":
				ws.state.DirBirth++
			case "parent birth":
				ws.state.ParentBirth++
			case "legacy":
				// An earlier hook may already have rewritten both devices.
				ws.state.DirBirth, ws.state.ParentBirth = 0, 0
			case "missing tree birth":
				ws.state.DirBirth = 0
			case "missing parent birth":
				ws.state.ParentBirth = 0
			case "record contents":
				must(t, os.WriteFile(ws.statePath, []byte("{}"), 0600))
			}
			if change != "record contents" {
				data, err := json.Marshal(ws.state)
				must(t, err)
				must(t, os.WriteFile(ws.statePath, data, 0600))
				if _, err := OpenWorkspace(ws.dir, ws.statePath); err == nil {
					t.Error("reopened a mismatched workspace")
				}
				if change == "path" {
					return
				}
				ws.record, err = os.Lstat(ws.statePath)
				must(t, err)
			}
			if _, err := ws.Sync(t.Context(), &SyncArgs{Snapshot: take(t, t.TempDir())}); err == nil {
				t.Error("accepted stale ownership")
			}
			got, err := os.ReadFile(filepath.Join(ws.dir, "owned"))
			if err != nil || string(got) != "keep" {
				t.Fatal("lost file", err)
			}
		})
	}
}
