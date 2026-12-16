// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Execute the documented invocation through the actual CLI. The compiler
// stand-in makes the macOS-specific example usable on Linux too.
func TestPublishedBenchmarkCommand(t *testing.T) {
	data, err := os.ReadFile("../../DESIGN.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), "## 16. Example: full project")
	if !ok {
		t.Fatal("missing project")
	}
	blocks := strings.Split(section, "```")
	if len(blocks) < 5 {
		t.Fatal("missing benchmark invocation")
	}
	dir := project(t, blocks[1])
	for _, name := range []string{"src/csp.cc", "src/channel.cc", "src/runtime.cpp", "src/reactor.cc", "src/stack_pool.cc", "bench/example.bench.cc"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compiler := `#!/bin/sh
while [ "$#" -gt 1 ]; do
 if [ "$1" = -o ]; then
  printf '#!/bin/sh\necho ran > bench-ran\n' > "$2"
  chmod +x "$2"
  exit 0
 fi
 shift
done
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "c++"), []byte(compiler), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(blocks[3], "\n") {
		text, _, _ := strings.Cut(line, "#")
		if !strings.HasPrefix(text, "$ cv ") || !strings.Contains(text, "bench:release") {
			continue
		}
		args := strings.Fields(strings.TrimPrefix(text, "$ cv "))
		cmd := runCV(dir, args...)
		cmd.Env = append(cmd.Env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "bench-ran")); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("benchmark command missing")
}
