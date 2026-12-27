// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	record := func(dev, ino, pino uint64) []byte {
		return []byte(fmt.Sprintf(`{"dir":%q,"directory":{"dev":%d,"ino":%d},"files":{"cached":{"dev":99}},"record_parent":{"dev":%d,"ino":%d}}`, tree, dev, ino, dev, pino))
	}
	path := filepath.Join(slot, "tree.json")
	for _, bad := range [][]byte{record(1, dir.Ino+1, parent.Ino), record(1, dir.Ino, parent.Ino+1), []byte("bad")} {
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
}
