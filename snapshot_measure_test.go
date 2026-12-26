// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestMeasureSnapshot times the snapshot of real trees and proves each copy
// byte for byte. It reads the trees and writes only under a temporary
// directory. The numbers it gave are in docs/design/cross-machine-snapshot.md.
//
//	CV_SNAPSHOT_MEASURE=$HOME/a:$HOME/b go test -run TestMeasureSnapshot -v .
func TestMeasureSnapshot(t *testing.T) {
	list := os.Getenv("CV_SNAPSHOT_MEASURE")
	if list == "" {
		t.Skip("set CV_SNAPSHOT_MEASURE to a colon-separated list of working trees")
	}
	t.Logf("| Tree | Step | Files | Tree MB | Written | Fetched files | Fetched bytes | Wall s | CPU s | Load |")
	for _, src := range filepath.SplitList(list) {
		name := filepath.Base(src)
		work := t.TempDir()
		// Each step starts as a new cv process would: the cache and the
		// workspace's record are read from disk.
		step := func(label, src, ws string) *Snapshot {
			cacheFile, dir := filepath.Join(work, ws+".cache"), filepath.Join(work, ws)
			start, cpu := time.Now(), cpuSeconds()
			cache := LoadSnapshotCache(cacheFile)
			load := time.Since(start)
			var timing snapshotTimings
			s, err := takeSnapshot(context.Background(), &SnapshotArgs{Dir: src, Cache: cache}, &timing)
			must(t, err)
			saveStart := time.Now()
			must(t, cache.Save(cacheFile))
			save := time.Since(saveStart)
			taken := time.Since(start)
			w, err := OpenWorkspace(dir, dir+".json")
			must(t, err)
			syncStart := time.Now()
			st, err := w.Sync(context.Background(), &SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)})
			must(t, err)
			synced := time.Since(syncStart)
			t.Logf("| %s | %s | %d | %.1f | %d | %d | %d | %.2f (snapshot %.2f) | %.2f | %s |", name, label, st.Files, float64(s.Size())/1e6,
				st.Written, st.FetchedFiles, st.FetchedBytes, time.Since(start).Seconds(), taken.Seconds(), cpuSeconds()-cpu, currentLoad())
			t.Logf("%s %s: cache load %v, enumerate %v, stat/hash %v, manifest %v, cache save %v, workspace open %v, sync %v",
				name, label, load, timing.enumerate, timing.read, timing.manifest, save, syncStart.Sub(start)-taken, synced)
			for _, e := range s.Entries {
				sameFile(t, filepath.Join(src, e.Path), filepath.Join(dir, e.Path), e)
			}
			got := 0
			must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if p == filepath.Join(dir, stateDir) {
					return filepath.SkipDir
				}
				if !d.IsDir() {
					got++
				}
				return nil
			}))
			if got != len(s.Entries) {
				t.Errorf("%s holds %d files, want %d", dir, got, len(s.Entries))
			}
			return s
		}
		s := step("first", src, "copy")
		step("unchanged", src, "copy")
		if os.Getenv("CV_SNAPSHOT_WARM_ONLY") != "" {
			continue
		}
		reasons := map[string]int{}
		for _, w := range s.Withheld {
			reasons[w.Reason]++
		}
		t.Logf("%s withheld %d: %v", name, len(s.Withheld), reasons)

		// Ten edits are made to a copy that is its own repository, never
		// to the tree that was given.
		tree := filepath.Join(work, "copy")
		git(t, tree, "init", "-q")
		git(t, tree, "add", "-Af", ".")
		step("copy of the copy", tree, "second")
		step("no edits", tree, "second")
		edited := 0
		for i := 0; i < len(s.Entries) && edited < 10; i += max(1, len(s.Entries)/11) {
			if e := s.Entries[i]; e.Type == EntryFile {
				f, err := os.OpenFile(filepath.Join(tree, e.Path), os.O_APPEND|os.O_WRONLY, 0)
				must(t, err)
				_, err = f.WriteString("edited\n")
				must(t, err)
				must(t, f.Close())
				edited++
			}
		}
		step("ten edits", tree, "second")
		must(t, os.RemoveAll(work)) // t.TempDir's own directory, before the next tree
	}
}

func sameFile(t *testing.T, a, b string, e SnapshotEntry) {
	t.Helper()
	info, err := os.Lstat(b)
	must(t, err)
	if e.Type == EntrySymlink {
		if info.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s is not a link", e.Path)
		}
		x, _ := os.Readlink(a)
		if y, err := os.Readlink(b); err != nil || x != y {
			t.Errorf("link %s: %q, %q, %v", e.Path, x, y, err)
		}
		return
	}
	if !info.Mode().IsRegular() || fileEntry(e.Path, info, e.SHA256) != e {
		t.Errorf("%s does not have the expected type, size or mode", e.Path)
	}
	x, err := os.ReadFile(a)
	must(t, err)
	y, err := os.ReadFile(b)
	must(t, err)
	if !bytes.Equal(x, y) {
		t.Errorf("%s differs", e.Path)
	}
}

func cpuSeconds() float64 {
	var total float64
	for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
		var r syscall.Rusage
		if syscall.Getrusage(who, &r) == nil {
			for _, tv := range []syscall.Timeval{r.Utime, r.Stime} {
				total += float64(tv.Sec) + float64(tv.Usec)/1e6
			}
		}
	}
	return total
}

func currentLoad() string {
	load, _ := loadAverage()
	return fmt.Sprintf("%.0f", load)
}
