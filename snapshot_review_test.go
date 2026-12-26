// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 🎯T72.1 security review, round 2. Every "secret" here is made up, and
// every path written or removed is under t.TempDir().

const fakeSecret = "FAKE-SECRET made up for a test\n"

func resetHooks(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { snapshotHooks.listed, snapshotHooks.git, snapshotHooks.dir = nil, nil, nil })
}

// swapForLink moves dir/name aside and puts a symlink to target there.
func swapForLink(t testing.TB, dir, name, target string) {
	t.Helper()
	p := filepath.Join(dir, name)
	must(t, os.Rename(p, p+".real"))
	must(t, os.Symlink(target, p))
}

func mustNotSend(t *testing.T, s *Snapshot, content string) {
	t.Helper()
	if s == nil {
		return
	}
	for _, e := range s.Entries {
		if e.SHA256 == hashString(content) {
			t.Errorf("%q is in the snapshot with the withheld content", e.Path)
		}
	}
}

func TestSnapshotDirectorySwappedForALinkAfterListing(t *testing.T) {
	resetHooks(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	put(t, dir, ".gitignore", ".aws/\n")
	put(t, dir, "sub/a.txt", "source")
	put(t, dir, ".aws/a.txt", fakeSecret)
	git(t, dir, "add", ".")
	snapshotHooks.listed = func() { swapForLink(t, dir, "sub", ".aws") }
	s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir})
	mustNotSend(t, s, fakeSecret)
	if err == nil {
		t.Error("a directory changed under the snapshot and it did not say so")
	}
}

func TestSnapshotSubmoduleSwappedForALinkBeforeGit(t *testing.T) {
	resetHooks(t)
	sub := t.TempDir()
	git(t, sub, "init", "-q")
	put(t, sub, "lib.c", "lib")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-qm", "x")
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "submodule", "add", "-q", sub, "vendor/sub")
	put(t, dir, ".gitignore", "stash/\n")
	put(t, dir, "stash/notes", fakeSecret)
	git(t, filepath.Join(dir, "stash"), "init", "-q")
	git(t, filepath.Join(dir, "stash"), "add", ".")
	git(t, dir, "add", ".gitignore")
	swapped := false
	snapshotHooks.git = func(at string) {
		if !swapped && filepath.Base(at) == "sub" {
			swapped = true
			swapForLink(t, dir, "vendor/sub", "../stash")
		}
	}
	s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir})
	if !swapped {
		t.Fatal("git never ran in the submodule")
	}
	mustNotSend(t, s, fakeSecret)
	if err == nil {
		t.Error("git was sent through a link and the snapshot did not say so")
	}
}

func TestSnapshotStandaloneWalkDoesNotFollowASwappedDirectory(t *testing.T) {
	resetHooks(t)
	dir := t.TempDir()
	put(t, dir, "src/a.txt", "source")
	put(t, dir, ".aws/a.txt", fakeSecret)
	swapped := false
	snapshotHooks.dir = func(rel string) {
		if !swapped && rel == "src" {
			swapped = true
			swapForLink(t, dir, "src", ".aws")
		}
	}
	s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir, Inputs: []string{"src/**"}})
	if !swapped {
		t.Fatal("the walk never reached src")
	}
	mustNotSend(t, s, fakeSecret)
	if err == nil {
		t.Error("the walk was sent through a link and did not say so")
	}
}

// fetchAll is what Fetch hands to the wire.
func fetchAll(b Blobs, sha string) ([]byte, error) {
	var sent bytes.Buffer
	err := b.Fetch(context.Background(), []string{sha}, func(_ string, r io.Reader) error {
		_, err := io.Copy(&sent, r)
		return err
	})
	return sent.Bytes(), err
}

func trackedRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	for p, content := range files {
		put(t, dir, p, content)
	}
	git(t, dir, "add", ".")
	return dir
}

// The sender, not only the receiver, checks what goes on the wire.
func TestFetchSendsOnlyTheSnapshotsBytes(t *testing.T) {
	key := "-----BEGIN " + "PRIVATE KEY" + "-----\n" + fakeSecret
	for name, change := range map[string]func(t *testing.T, dir string){
		"rewritten as a key": func(t *testing.T, dir string) { put(t, dir, "sub/a.txt", key) },
		"same size":          func(t *testing.T, dir string) { put(t, dir, "sub/a.txt", "FAKE!!") },
		"large": func(t *testing.T, dir string) {
			put(t, dir, "sub/a.txt", key+strings.Repeat("x", 2<<20))
		},
		"file is a link": func(t *testing.T, dir string) {
			put(t, dir, "other", fakeSecret)
			must(t, os.Remove(filepath.Join(dir, "sub/a.txt")))
			must(t, os.Symlink("../other", filepath.Join(dir, "sub/a.txt")))
		},
		"directory is a link": func(t *testing.T, dir string) {
			put(t, dir, ".aws/a.txt", fakeSecret)
			swapForLink(t, dir, "sub", ".aws")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := trackedRepo(t, map[string]string{"sub/a.txt": "source"})
			s := take(t, dir)
			change(t, dir)
			sent, err := fetchAll(s.TreeBlobs(dir), hashString("source"))
			if len(sent) != 0 {
				t.Errorf("sent %d bytes that are not in the snapshot", len(sent))
			}
			if err == nil {
				t.Error("no error")
			}
		})
	}
}

// A file that was classified from a cached hash is classified again from
// the bytes that are sent.
func TestFetchRefusesAPrivateKey(t *testing.T) {
	key := "-----BEGIN " + "PRIVATE KEY" + "-----\n" + fakeSecret
	dir := t.TempDir()
	put(t, dir, "a", key)
	s := &Snapshot{Entries: []SnapshotEntry{{Path: "a", Type: EntryFile, Size: int64(len(key)), SHA256: hashString(key)}}}
	sent, err := fetchAll(s.TreeBlobs(dir), hashString(key))
	if len(sent) != 0 || err == nil {
		t.Fatalf("sent %d bytes of a private key, error %v", len(sent), err)
	}
}

func TestSyncDoesNotChangeFilesThroughASwappedDirectory(t *testing.T) {
	for name, next := range map[string]map[string]string{
		"removal":      {"z": "two"},
		"replacement":  {"sub/a.txt": "new", "z": "one"},
		"mode or copy": {"sub/a.txt": "source", "sub/b": "source", "z": "two"},
	} {
		t.Run(name, func(t *testing.T) {
			ws := newWorkspace(t)
			src := trackedRepo(t, map[string]string{"sub/a.txt": "source", "z": "one"})
			syncTo(t, ws, src)
			put(t, ws.Dir(), "build/a.txt", "output of a build")
			to := trackedRepo(t, next)
			s := take(t, to)
			blobs := blobsFunc(func(ctx context.Context, hs []string, put func(string, io.Reader) error) error {
				swapForLink(t, ws.Dir(), "sub", "build")
				return s.TreeBlobs(to).Fetch(ctx, hs, put)
			})
			if name == "removal" {
				put(t, to, "y", "so that something is fetched")
				git(t, to, "add", "y")
				s = take(t, to)
			}
			ws.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: blobs})
			data, err := os.ReadFile(filepath.Join(ws.Dir(), "build/a.txt"))
			if err != nil || string(data) != "output of a build" {
				t.Errorf("sync changed a build output through the link: %q, %v", data, err)
			}
			if _, err := os.Lstat(filepath.Join(ws.Dir(), "build/b")); err == nil {
				t.Error("sync wrote into the linked directory")
			}
		})
	}
}

// A tree that declares nothing is never sent whole, and a file git does not
// track is not sent unless the project declares it.
func TestSnapshotSendsOnlyWhatIsTrackedOrDeclared(t *testing.T) {
	secrets := map[string]string{}
	for _, p := range []string{".mcp.json", "deploy/terraform.tfstate", "kubeconfig", ".pgpass", ".zsh_history",
		".claude/.credentials.json", "browser/Default/Cookies", "notes.yaml", "wg0.conf"} {
		secrets[p] = fakeSecret + p
	}
	for _, mode := range []string{"standalone", "git"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if mode == "git" {
				dir = trackedRepo(t, map[string]string{"main.go": "package main\n"})
			}
			for p, content := range secrets {
				put(t, dir, p, content)
			}
			s, err := TakeSnapshot(context.Background(), &SnapshotArgs{Dir: dir})
			if err == nil {
				for p := range secrets {
					if slices.Contains(paths(s), p) {
						t.Errorf("sent %q", p)
					}
				}
				t.Error("files were left behind with no error")
			}
		})
	}
}
