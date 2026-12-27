// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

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
		return []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"files":{"cached":{"id":{"dev":99,"ino":%d}},"gone":{"id":{"ino":1}}},"record_parent":{"dev":%d,"ino":%d}}`, tree, dev, ino, st.Ino, dev, pino))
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
		if _, err := restore(base); err == nil {
			t.Fatal("accepted bad record")
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, bad) {
			t.Fatal("changed bad record", err)
		}
	}
	if err := os.WriteFile(path, record(dir.Dev+1, dir.Ino, parent.Ino), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := restore(base); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, record(dir.Dev, dir.Ino, parent.Ino)) {
		t.Fatal(string(got), err)
	}
	current := append(record(dir.Dev, dir.Ino, parent.Ino), '\n')
	if err := os.WriteFile(path, current, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(base); err != nil {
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
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(tree, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(tree, "a"), &st); err != nil {
		t.Fatal(err)
	}
	// Model reuse deterministically: both directory numbers agree, but
	// the old b no longer occupies the recorded inode.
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
			if _, err := restore(base); err == nil {
				t.Error("rebound uncorroborated tree")
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(b, got) {
				t.Error("record changed", err)
			}
		})
	}
}
