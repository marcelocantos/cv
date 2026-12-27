// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/cv"
	"golang.org/x/sys/unix"
)

func birth(t *testing.T, path string) int64 {
	t.Helper()
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
		t.Fatalf("need filesystem birth time for %s: %v", path, err)
	}
	return st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
}

func TestRestore(t *testing.T) {
	base := t.TempDir()
	slot := filepath.Join(base, strings.Repeat("f", 64))
	tree := filepath.Join(slot, "tree")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := localDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := localDir(slot)
	if err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(tree, "cached")
	if err := os.WriteFile(cached, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(cached, &st); err != nil {
		t.Fatal(err)
	}
	record := func(dev, ino, pino uint64) []byte {
		return []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"directory_birth_ns":%d,"files":{"cached":{"id":{"dev":99,"ino":%d}},"gone":{"id":{"ino":1}}},"record_parent":{"dev":%d,"ino":%d},"record_parent_birth_ns":%d}`, tree, dev, ino, birth(t, tree), st.Ino, dev, pino, birth(t, slot)))
	}
	path := filepath.Join(slot, "tree.json")
	valid := record(dir.Dev+1, dir.Ino, parent.Ino)
	for _, bad := range [][]byte{
		record(0, dir.Ino, parent.Ino),
		bytes.Replace(valid, []byte(tree), []byte(tree+"-other"), 1),
		bytes.Replace(valid, []byte(`"record_parent":{"dev":`), []byte(`"record_parent":{"dev":1`), 1),
		record(1, dir.Ino+1, parent.Ino), record(1, dir.Ino, parent.Ino+1), []byte("bad")} {
		if err := os.WriteFile(path, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := updateSlots(base, false); err == nil {
			t.Fatal("accepted bad record")
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, bad) {
			t.Fatal("changed bad record", err)
		}
	}
	if err := os.WriteFile(path, record(dir.Dev+1, dir.Ino, parent.Ino), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := updateSlots(base, false); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, record(dir.Dev, dir.Ino, parent.Ino)) {
		t.Fatal(string(got), err)
	}
	current := append(record(dir.Dev, dir.Ino, parent.Ino), '\n')
	if err := os.WriteFile(path, current, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := updateSlots(base, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(current, got) {
		t.Fatal("rewrote current record", err)
	}
}

func TestReusedTreeInode(t *testing.T) {
	base := t.TempDir()
	slot := filepath.Join(base, strings.Repeat("a", 64))
	tree := filepath.Join(slot, "tree")
	if err := os.MkdirAll(tree, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := localDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := localDir(slot)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the legacy record across a real same-device replacement.
	path := filepath.Join(slot, "tree.json")
	legacy := func(ino uint64) []byte {
		return []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"record_parent":{"dev":%d,"ino":%d}}`, tree, dir.Dev, ino, parent.Dev, parent.Ino))
	}
	original := dir
	before := legacy(original.Ino)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("filesystem clock did not advance past the record")
		}
		time.Sleep(time.Millisecond)
		if err := os.Remove(tree); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(tree, 0700); err != nil {
			t.Fatal(err)
		}
		dir, err = localDir(tree)
		if err != nil || dir.Dev != parent.Dev {
			t.Fatal("expected replacement on same device", err)
		}
		if dir.Birth > info.ModTime().UnixNano() {
			break
		}
	}
	// If the allocator didn't recycle the inode, simulate only that
	// collision, preserving the real record's original write time.
	if original.Ino != dir.Ino {
		before = legacy(dir.Ino)
		if err := os.WriteFile(path, before, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := updateSlots(base, true); err == nil || !strings.Contains(err.Error(), "newer than tree.json") {
		t.Fatalf("expected refusal for a replacement newer than the record, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, before) {
		t.Fatal("changed legacy record", err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(tree, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(tree, "a"), &st); err != nil {
		t.Fatal(err)
	}
	// Match the live inodes to isolate each birth check.
	treeBirth, parentBirth := birth(t, tree), birth(t, slot)
	for name, times := range map[string][2]int64{
		"full collision":   {original.Birth, parentBirth},
		"parent collision": {treeBirth, parentBirth - 1},
		"legacy":           {},
		"missing parent":   {treeBirth, 0},
		"missing tree":     {0, parentBirth},
	} {
		t.Run(name, func(t *testing.T) {
			for _, dev := range []uint64{dir.Dev + 1, dir.Dev} {
				b := []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"record_parent":{"dev":%d,"ino":%d},"directory_birth_ns":%d,"record_parent_birth_ns":%d,"files":{"a":{"id":{"dev":%d,"ino":%d}}}}`, tree, dev, dir.Ino, dev, parent.Ino, times[0], times[1], dev, st.Ino))
				path := filepath.Join(slot, "tree.json")
				if err := os.WriteFile(path, b, 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := updateSlots(base, false); err == nil {
					t.Errorf("accepted reused identities on device %d", dev)
				}
				if dev != dir.Dev || times != [2]int64{} {
					if _, err := updateSlots(base, true); err == nil {
						t.Error("anchored a changed device, partial record or changed birth")
					}
				}
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(b, got) {
					t.Error("record changed", err)
				}
			}
		})
	}
	for name, files := range map[string]string{
		"replaced": fmt.Sprintf(`{"a":{"id":{"ino":%d}},"b":{"id":{"ino":%d}}}`, st.Ino, st.Ino),
		"missing":  `{"gone":{"id":{"ino":1}}}`,
		"empty":    `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			b := []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"record_parent":{"dev":%d,"ino":%d},"files":%s}`, tree, dir.Dev+1, dir.Ino, dir.Dev+1, parent.Ino, files))
			path := filepath.Join(slot, "tree.json")
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := updateSlots(base, false); err == nil {
				t.Error("rebound uncorroborated tree")
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(b, got) {
				t.Error("record changed", err)
			}
		})
	}
}

func TestAnchorAndRestoreDirtyWorkspace(t *testing.T) {
	base, src := t.TempDir(), t.TempDir()
	slot := filepath.Join(base, strings.Repeat("b", 64))
	tree, path := filepath.Join(slot, "tree"), filepath.Join(slot, "tree.json")
	if err := os.Mkdir(slot, 0700); err != nil {
		t.Fatal(err)
	}
	ws, err := cv.OpenWorkspace(tree, path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, b []byte) {
		t.Helper()
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(src, "source"), []byte("original"))
	s, err := cv.TakeSnapshot(t.Context(), &cv.SnapshotArgs{Dir: src, Inputs: []string{"source"}})
	if err != nil {
		t.Fatal(err)
	}
	args := &cv.SyncArgs{Snapshot: s, Blobs: s.TreeBlobs(src)}
	if _, err := ws.Sync(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if birth(t, tree) > info.ModTime().UnixNano() || birth(t, slot) > info.ModTime().UnixNano() {
		t.Fatal("genuine workspace is newer than its synced record")
	}
	read := func() map[string]json.RawMessage {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	save := func(fields map[string]json.RawMessage) {
		t.Helper()
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		write(path, b)
	}
	legacy := read()
	delete(legacy, "directory_birth_ns")
	delete(legacy, "record_parent_birth_ns")
	legacy["future"] = json.RawMessage("123")
	save(legacy)
	if _, err := updateSlots(base, true); err != nil {
		t.Fatal(err)
	}
	// Enrollment must survive a process exit before any further Sync.
	fields := read()
	for key, dir := range map[string]string{"directory_birth_ns": tree, "record_parent_birth_ns": slot} {
		if string(fields[key]) != fmt.Sprint(birth(t, dir)) {
			t.Fatalf("missing or wrong %s: %s", key, fields[key])
		}
	}
	for key, raw := range legacy {
		if !bytes.Equal(raw, fields[key]) {
			t.Fatalf("anchor changed %s", key)
		}
	}
	// Model a different previous device and a build which replaced the
	// only tracked file. Its output must survive the next installation.
	for _, key := range []string{"directory", "record_parent"} {
		var id map[string]uint64
		if err := json.Unmarshal(fields[key], &id); err != nil {
			t.Fatal(err)
		}
		id["dev"]++
		fields[key], err = json.Marshal(id)
		if err != nil {
			t.Fatal(err)
		}
	}
	save(fields)
	output := filepath.Join(tree, "output")
	if err := os.Rename(filepath.Join(tree, "source"), output); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(tree, "source"), []byte("dirty"))
	if _, err := updateSlots(base, false); err != nil {
		t.Fatal(err)
	}
	ws, err = cv.OpenWorkspace(tree, path)
	if err != nil || ws.Root() != s.RootHash {
		t.Fatal("lost warm snapshot", err)
	}
	if stats, err := ws.Sync(t.Context(), args); err != nil || stats.Written != 1 {
		t.Fatal("did not restore dirty source", stats, err)
	}
	if stats, err := ws.Sync(t.Context(), args); err != nil || stats.FetchedBytes != 0 || stats.Written != 0 {
		t.Fatal("unchanged workspace went cold", stats, err)
	}
	if b, err := os.ReadFile(output); err != nil || string(b) != "original" {
		t.Fatal("lost build output", err)
	}
}
