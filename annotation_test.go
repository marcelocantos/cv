// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"strings"
	"testing"
)

// 🎯T2.7: an annotation cv does not implement is an error, not a target
// named after it.
func TestAnUnknownAnnotationIsAnError(t *testing.T) {
	for _, src := range []string{
		"foo.o [verify]: foo.c\n    cc -c foo.c\n",
		"foo.o [sandbox: strict]: foo.c\n    cc -c foo.c\n",
		"[verify] foo.o: foo.c\n    cc -c foo.c\n",
	} {
		_, err := Parse(strings.NewReader(src))
		if err == nil || !strings.Contains(err.Error(), "unknown annotation") {
			t.Errorf("Parse(%q) = %v, want an unknown-annotation error", src, err)
		}
	}
	// The annotations cv does implement still parse.
	f, err := Parse(strings.NewReader("foo.o [keep] [pool: lab] [deps: gcc]: foo.c\n    cc -c foo.c\n"))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := f.Stmts[0].(Rule); !ok || len(r.Targets) != 1 || r.Targets[0] != "foo.o" {
		t.Fatalf("parsed %+v, want one rule for foo.o", f.Stmts)
	}
}
