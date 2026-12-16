// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 🎯T48: DESIGN.md offers `cv -j8`. The attached form is the same flag as
// `-j 8`, and that number is how many recipes run at once.

func TestAttachedJobsFlagRunsThatManyRecipes(t *testing.T) {
	// Four recipes, two at a time. Each holds its slot long enough that
	// the other of the pair is inside the recipe too, and records the
	// high-water mark under a mkdir lock.
	var b strings.Builder
	b.WriteString("all:")
	for i := 1; i <= 4; i++ {
		b.WriteString(" t" + strconv.Itoa(i))
	}
	b.WriteString("\n    echo done > all\n\n")
	for i := 1; i <= 4; i++ {
		name := "t" + strconv.Itoa(i)
		b.WriteString(name + ":\n")
		b.WriteString("    while ! mkdir lock 2>/dev/null; do :; done\n")
		b.WriteString("    n=$$(cat n 2>/dev/null || echo 0); n=$$((n+1)); echo \"$$n\" > n\n")
		b.WriteString("    m=$$(cat m 2>/dev/null || echo 0); if [ \"$$n\" -gt \"$$m\" ]; then echo \"$$n\" > m; fi\n")
		b.WriteString("    rmdir lock\n")
		b.WriteString("    sleep 0.4\n")
		b.WriteString("    while ! mkdir lock 2>/dev/null; do :; done\n")
		b.WriteString("    n=$$(cat n); echo $$((n-1)) > n\n")
		b.WriteString("    rmdir lock\n")
	}
	dir := project(t, b.String())

	out, err := runCV(dir, "-j2", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -j2: %v\n%s", err, out)
	}
	m, err := os.ReadFile(filepath.Join(dir, "m"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(m)) != "2" {
		t.Fatalf("high-water mark with -j2 = %q, want 2", m)
	}

	dir = project(t, b.String())
	out, err = runCV(dir, "-j8", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -j8: %v\n%s", err, out)
	}
	m, err = os.ReadFile(filepath.Join(dir, "m"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(m)) != "4" {
		t.Fatalf("high-water mark with -j8 and 4 recipes = %q, want 4 (the flag was not accepted as 8)", m)
	}
}
