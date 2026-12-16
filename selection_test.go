// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"strings"
	"testing"
)

func TestSelectionFollowsEveryPrerequisite(t *testing.T) {
	for _, tc := range []struct{ name, alternative string }{
		{"order-only", "{n}.out: good | absent\n    false\n"},
		{"explicit", "x.c: impossible\n    touch $target\n{n}.out: {n}.c\n    false\n"},
		{"nested order", "{n}.c: good | absent\n    touch $target\n{n}.out: {n}.c\n    false\n"},
		{"merged", "{n}.c: good\n    touch $target\n{n}.c: absent\n{n}.out: {n}.c\n    false\n"},
		{"cycle", "{n}.out: {n}.c\n    false\n{n}.c: {n}.out\n    false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := buildCvfile(t, tc.alternative+"good:\n    touch $target\n{n}.out: good\n    touch $target\n", "x.out")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat("x.out"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckOnlySelectedFileOutputs(t *testing.T) {
	for _, tc := range []struct{ name, src, target, missing string }{
		{"explicit task", "!x.out: ok\nok:\n    touch ok\n{n}.out: {n}.seed\n    false\n", "x.out", ""},
		{"pattern task", "!test-{n}:\n    true\n", "test-x", ""},
		{"file", "x:\n    true\n", "x", "x"},
		{"pattern", "{n}.out:\n    true\n", "x.out", "x.out"},
		{"multi", "x y:\n    touch x\n", "x", "y"},
		{"fingerprint", "x [fingerprint: echo 1]:\n    true\n", "x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := buildCvfile(t, tc.src, tc.target)
			if tc.missing == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "did not produce \""+tc.missing+"\"") {
				t.Fatalf("missing %s: %v", tc.missing, err)
			}
		})
	}
}

func TestAutomaticNamesCannotEnterViaExpansion(t *testing.T) {
	f, err := Parse(strings.NewReader("output = {target}.copy\n$output: {name}.src\n    cp $input $target\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = BuildGraph(f, NewVars(), &BuildState{}, nil); err == nil || !strings.Contains(err.Error(), "automatic variable") {
		t.Fatalf("expanded capture: %v", err)
	}
}

func TestConfiguredCaptureCannotUseAnAutomaticName(t *testing.T) {
	f, err := Parse(strings.NewReader("out = {name}.out\nconfig bad:\n    out = {target}.out\n$out: {name}.src\n    cp $input $target\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildGraph(f, NewVars(), &BuildState{}, []string{"bad"}); err == nil || !strings.Contains(err.Error(), "automatic variable") {
		t.Fatalf("configured capture: %v", err)
	}
}

func TestSetupCanBeRequestedInItsOwnConfiguration(t *testing.T) {
	err := buildCvfile(t, "config dbg:\n    requires setup\n!setup:\n    true\n{n}.o: setup:dbg\n    touch $target\n{n}.o: missing\n    false\n", "x.o")
	if err != nil {
		t.Fatal(err)
	}
}
