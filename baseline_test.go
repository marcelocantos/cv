// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A baseline loosens only with a logged reason, in a commit or in the
// working copy; it tightens freely.
func TestTheBaselineRatchets(t *testing.T) {
	dir := t.TempDir()
	cvfile := filepath.Join(dir, "cvfile")
	m := machineClass()
	v1 := `{"rules": {"gate": {"floor": "30s", "reason": "replays 3 fixtures", "typical": {"time": "2m", "machine": "` + m + `"}}}}`
	gitRepo(t, dir, map[string]string{"cvfile": "!gate:\n    x\n", "cvfile.baseline.json": v1})
	commit := func(body, msg string) {
		writeFile(t, cvfile+BaselineSuffix, body)
		gitIn(t, dir, "commit", "-qam", msg)
	}
	check := func(want ...string) {
		t.Helper()
		found, err := CheckBaseline(cvfile)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != len(want) {
			t.Fatalf("found %q; want %d finding(s) %q", found, len(want), want)
		}
		for i, w := range want {
			if !strings.Contains(found[i], w) {
				t.Fatalf("finding %q lacks %q", found[i], w)
			}
		}
	}
	check()

	commit(`{"rules": {"gate": {"floor": "20s", "reason": "replays 3 fixtures, cached", "typical": {"time": "1m", "machine": "`+m+`"}}}}`, "tighter")
	check()

	commit(`{"rules": {"gate": {"floor": "5m", "reason": "it always takes this long", "typical": {"time": "1m", "machine": "`+m+`"}}}}`, "raise")
	check("last commit: rule \"gate\": floor 20s → 5m with no change logged for it")

	commit(`{"rules": {"gate": {"floor": "5m", "reason": "TLC liveness added", "typical": {"time": "6m", "machine": "`+m+`"},
		"changes": [{"at": "2026-12-16", "field": "typical", "from": "1m", "to": "6m", "reason": "TLC liveness added"}]}}}`, "slower, with a reason")
	check()

	writeFile(t, cvfile+BaselineSuffix, `{"rules": {}}`)
	check("working copy: rule \"gate\" was removed")
}

// fakeRun records a finished detached job of `cv rule` in dir, as cv's
// history reads it.
func fakeRun(t *testing.T, home string, id int, dir, rule string, start time.Time, took time.Duration, exit int) {
	t.Helper()
	jd := filepath.Join(home, strconv.Itoa(id))
	if err := os.MkdirAll(jd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(jd, "job.json"), &Job{ID: strconv.Itoa(id), Dir: dir, Args: []string{rule}, Created: start, Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(jd, "result"), &jobResult{ExitCode: exit, Finished: start.Add(took)}); err != nil {
		t.Fatal(err)
	}
}

// cv -baseline writes the machine's measurements: faster goes in, slower
// is held back without a reason and logged with one.
func TestUpdateBaselineTightensFreelyAndLoosensWithAReason(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	t.Setenv("CV_CONFIG_HOME", t.TempDir())
	home := filepath.Join(state, "jobs")
	dir := t.TempDir()
	cvfile := filepath.Join(dir, "cvfile")
	writeFile(t, cvfile, "!test:\n    x\n")
	writeFile(t, cvfile+BaselineSuffix, `{"rules": {"test": {"floor": "10s", "reason": "412 unit tests, no network", "volume": {"measure": "test", "command": "echo 412 tests"}}}}`)
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.Local)
	update := func(reason string) string {
		var out bytes.Buffer
		if err := UpdateBaseline(&BaselineUpdateArgs{CVFile: cvfile, Reason: reason, Now: now, Out: &out}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	id := 1
	runs := func(took ...time.Duration) {
		for _, d := range took {
			fakeRun(t, home, id, dir, "test", now.Add(-time.Duration(100-id)*time.Hour), d, 0)
			id++
		}
	}

	runs(20*time.Second, 15*time.Second, 18*time.Second)
	if out := update(""); !strings.Contains(out, "best 15s") || !strings.Contains(out, "typical 18s over 3 runs") {
		t.Fatalf("first update:\n%s", out)
	}
	b, _ := LoadBaseline(cvfile)
	if r := b.Rules["test"]; r.Typical.Volume != 412 || r.Typical.Machine != machineClass() || r.Best.Time != "15s" || r.Best.Volume != 0 || r.Floor != "10s" {
		t.Fatalf("baseline after the first update: %+v %+v", r.Typical, r.Best)
	}

	runs(12*time.Second, 12*time.Second, 13*time.Second)
	if out := update(""); !strings.Contains(out, "best 15s → 12s") || !strings.Contains(out, "typical 18s → 13s") {
		t.Fatalf("faster runs went in without a reason? update said:\n%s", out)
	}

	runs(5*time.Minute, 5*time.Minute, 5*time.Minute, 5*time.Minute, 5*time.Minute)
	if out := update(""); !strings.Contains(out, "typical held back: 13s → 5m is slower; give -reason") {
		t.Fatalf("a slower typical went in with no reason:\n%s", out)
	}
	if b, _ := LoadBaseline(cvfile); b.Rules["test"].Typical.Time != "13s" {
		t.Fatalf("typical is %s; want it held at 13s", b.Rules["test"].Typical.Time)
	}
	if out := update("moved the integration tests in"); !strings.Contains(out, "typical 13s → 5m, logged with your reason") {
		t.Fatalf("with a reason:\n%s", out)
	}
	b, _ = LoadBaseline(cvfile)
	if r := b.Rules["test"]; r.Typical.Time != "5m" || len(r.Changes) != 1 || r.Changes[0].Reason != "moved the integration tests in" || r.Changes[0].Field != "typical" {
		t.Fatalf("baseline after accepting the slower time: %+v, changes %+v", r.Typical, r.Changes)
	}
}

// Time per unit catches code that got slower; total time catches the cost
// to progress, which more units do not excuse.
func TestDriftTellsUnitCostFromTotalTime(t *testing.T) {
	cfg := defaultImpatienceConfig()
	m := machineClass()
	base := &BaselineRule{Volume: &VolumeSpec{Measure: "test", Command: "x"}, Typical: &Timing{Time: "15s", Volume: 100, Machine: m, Commit: "abc1234", At: "2026-11-01"}, Best: &Timing{Time: "12s"}}
	w := &jobWatch{id: "9", job: Job{Dir: "/repo", Args: []string{"test"}}, cfg: cfg}
	recent := func(took time.Duration, volume int64) []*pastRun {
		var runs []*pastRun
		for i := 0; i < 5; i++ {
			runs = append(runs, &pastRun{ended: true, attempts: 1, created: time.Unix(0, 0), finished: time.Unix(0, 0).Add(took), record: &JobImpatience{Volume: volume}})
		}
		return runs
	}

	slower := driftFrom(cfg, base, "cvfile.baseline.json", recent(5*time.Minute, 100), 0)
	if slower == nil || !slower.unitUp {
		t.Fatalf("same tests, 20× the time: %+v", slower)
	}
	if text := w.baselineText(slower); !strings.Contains(text, "Time per unit of work rose from 150ms to 3.0s per test") || !strings.Contains(text, "typical 15s at abc1234 on 2026-11-01; best 12s") {
		t.Fatalf("unit text:\n%s", text)
	}

	grown := driftFrom(cfg, base, "cvfile.baseline.json", recent(5*time.Minute, 2000), 0)
	if grown == nil || grown.unitUp || !grown.totalUp || !grown.volumeUp {
		t.Fatalf("20× the tests, 20× the time: %+v", grown)
	}
	text := w.baselineText(grown)
	for _, want := range []string{"Time per test is flat", "the volume grew from 100 to 2000", "More tests do not excuse more time", "Do the new tests earn their time?", "slower tier", "cv -baseline -reason"} {
		if !strings.Contains(text, want) {
			t.Errorf("volume text lacks %q:\n%s", want, text)
		}
	}

	if d := driftFrom(cfg, base, "cvfile.baseline.json", recent(16*time.Second, 100), 0); d != nil {
		t.Fatalf("a run near its baseline drifted: %+v", d)
	}
	other := *base
	other.Typical = &Timing{Time: "15s", Volume: 100, Machine: "plan9/mips, 1 cores"}
	if d := driftFrom(cfg, &other, "cvfile.baseline.json", recent(5*time.Minute, 100), 0); d != nil {
		t.Fatalf("a baseline from another kind of machine was compared: %+v", d)
	}
}
