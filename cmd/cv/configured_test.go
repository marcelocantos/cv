// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestConfiguredOnceSharedByParents(t *testing.T) {
	dir := project(t, `
config dbg:
    flags += -g
!all: a b
!a: deploy:dbg
!b: deploy:dbg
!deploy [once]:
    echo ran >> log.txt
    sleep 0.1
`)
	for range 2 {
		if out, err := runCV(dir, "-j1", "all").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if n := logCount(t, dir, "ran"); n != 1 {
			t.Fatalf("deploy ran %d times", n)
		}
	}
}

func TestConfiguredSiblingsShareSlotsAndRecords(t *testing.T) {
	dir := project(t, `
config dbg:
    flag = yes
!all: a:dbg b:dbg c
!a [once]:
    mkdir lock; echo a >> log.txt; sleep 0.1; rmdir lock
!b [once]:
    mkdir lock; echo b >> log.txt; sleep 0.1; rmdir lock
!c [once]:
    mkdir lock; echo c >> log.txt; sleep 0.1; rmdir lock
`)
	for range 2 {
		if out, err := runCV(dir, "-j1", "all").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	for _, name := range []string{"a", "b", "c"} {
		if n := logCount(t, dir, name); n != 1 {
			t.Errorf("%s ran %d times", name, n)
		}
	}
}

func TestConfiguredPlan(t *testing.T) {
	dir := project(t, `
builddir = out
config dbg:
    flags += -g
!all: show:dbg plain
!plain:
    echo plain
!show: $builddir/file
$builddir/file:
    echo "$flags" > $target
`)
	snapshot := func() map[string]string {
		files := map[string]string{}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			var data []byte
			if !d.IsDir() {
				data, err = os.ReadFile(path)
				if err != nil {
					return err
				}
			}
			files[path] = fmt.Sprintf("%v %v %q", info.Mode(), info.ModTime(), data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := snapshot()
	for _, args := range [][]string{{"-n", "all"}, {"-n", "plain", "show:dbg"}, {"-graph", "all"}} {
		out, err := runCV(dir, args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "out-dbg/file") {
			t.Errorf("%v: %v %s", args, err, out)
		}
		if after := snapshot(); !reflect.DeepEqual(before, after) {
			t.Errorf("%v changed the tree, now %v", args, after)
		}
	}
}

func TestMixedGoalsKeepTheirOwnConfig(t *testing.T) {
	dir := project(t, `
mode = normal
config dbg:
    mode = debug
!show:
    echo "$mode" >> log.txt
`)
	if out, err := runCV(dir, "show", "show:dbg").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, line := range []string{"normal", "debug"} {
		if n := logCount(t, dir, line); n != 1 {
			t.Errorf("%s appeared %d times", line, n)
		}
	}
}

func TestOnceTracksConfiguredPrerequisite(t *testing.T) {
	dir := project(t, `
config dbg:
    mode = debug
!deploy [once]: prepare:dbg
    echo deploy >> log.txt
!prepare [once]: input
    echo prepare >> log.txt
`)
	for _, val := range []string{"first", "first", "changed"} {
		if err := os.WriteFile(filepath.Join(dir, "input"), []byte(val), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := runCV(dir, "deploy").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	for _, line := range []string{"prepare", "deploy"} {
		if n := logCount(t, dir, line); n != 2 {
			t.Errorf("%s ran %d times", line, n)
		}
	}
}

func TestConfiguredOrderOnlyPlan(t *testing.T) {
	dir := project(t, "config dbg:\n    requires setup\n!setup:\n    echo ready\n!all: | show:dbg\n!show:\n    echo ok\n")
	for _, target := range []string{"all", "show:dbg"} {
		out, err := runCV(dir, "-graph", target).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "show:dbg") || !strings.Contains(string(out), "setup:dbg") {
			t.Errorf("%s: %v %s", target, err, out)
		}
	}
}

func TestRepeatedConfigNamesShareOneState(t *testing.T) {
	dir := project(t, "config dbg:\n    flags += -g\n!all: deploy:dbg deploy:dbg+dbg\n!deploy [once]:\n    echo $flags >> log.txt\n")
	if out, err := runCV(dir, "all").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "log.txt")); err != nil || string(b) != "-g\n" {
		t.Fatalf("deployments %q: %v", b, err)
	}
}
