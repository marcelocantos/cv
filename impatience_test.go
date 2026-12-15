// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestADeclaredExpectationCarriesItsReason(t *testing.T) {
	e, err := ParseExpectation(`6m "TLC liveness: fairness tableau over 240k states"`)
	if err != nil || e.Expected != 6*time.Minute || e.OverdueAt != 7*time.Minute+30*time.Second || !e.Declared || e.Reason != "TLC liveness: fairness tableau over 240k states" {
		t.Fatalf("ParseExpectation = %+v, %v", e, err)
	}
	if e, err := ParseExpectation("90s unquoted reason from -expect"); err != nil || e.Reason != "unquoted reason from -expect" {
		t.Fatalf("unquoted: %+v, %v", e, err)
	}
	for _, bad := range []string{"6m", `6m ""`, "soon \"why\"", "-1m \"why\"", ""} {
		if _, err := ParseExpectation(bad); err == nil {
			t.Errorf("ParseExpectation(%q) accepted", bad)
		}
	}
}

func TestExpectAnnotationReachesTheResolvedRule(t *testing.T) {
	src := "!gate [expect: 6m \"TLC [liveness]: 240k states\"] [pool: lab]: build\n    run-gate\n\n" +
		"build/{name}.o [expect: 2s \"one small file\"]: src/{name}.c\n    cc\n"
	f, err := Parse(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	g, err := BuildGraph(f, NewVars(), &BuildState{Targets: map[string]*TargetState{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := g.Resolve("gate")
	if err != nil {
		t.Fatal(err)
	}
	if gate.expect == nil || gate.expect.Expected != 6*time.Minute || gate.expect.Reason != "TLC [liveness]: 240k states" || gate.pool != "lab" {
		t.Fatalf("gate rule: expect %+v, pool %q", gate.expect, gate.pool)
	}
	obj, err := g.Resolve("build/x.o")
	if err != nil || obj.expect == nil || obj.expect.Expected != 2*time.Second {
		t.Fatalf("pattern rule: %+v, %v", obj, err)
	}

	for _, bad := range []string{"!gate [expect: 6m]:\n    x\n", "!gate [expect: 6m \"a\"] [expect: 1m \"b\"]:\n    x\n"} {
		if _, err := Parse(strings.NewReader(bad)); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
}

// The `cv gate` runs in /Volumes/Storage/worktrees/sqlpipe-replica-faults
// on 2026-12-15, from one delegated thread: job id, start (local time),
// minutes taken, and exit status.
// Fix round 7 ran in one worker thread, rounds 8 to 10 in another.
var sqlpipeGateRuns = []struct {
	id      string
	start   string
	minutes float64
	exit    int
	owner   string
}{
	{"4053", "07:38", 31.8, 0, "t3:round7"},
	{"4091", "09:06", 43.6, 0, "t3:worker"},
	{"4116", "10:19", 20.8, 1, "t3:worker"},
	{"4123", "10:40", 31.3, 1, "t3:worker"},
	{"4128", "11:13", 36.8, 0, "t3:worker"},
	{"4147", "20:04", 47.9, 0, "t3:worker"},
}

// sqlpipeHistory is what history holds when job id starts: the runs
// before it, newest first.
func sqlpipeHistory(t *testing.T, id string) (created time.Time, runs []*pastRun) {
	t.Helper()
	for _, r := range sqlpipeGateRuns {
		start, err := time.Parse("2006-01-02 15:04", "2026-12-15 "+r.start)
		if err != nil {
			t.Fatal(err)
		}
		if r.id == id {
			return start, runs
		}
		took := time.Duration(r.minutes * float64(time.Minute))
		runs = append([]*pastRun{{id: r.id, dir: r.id, owner: r.owner, created: start, finished: start.Add(took), exitCode: r.exit, attempts: 1, ended: true}}, runs...)
	}
	t.Fatalf("no run %s", id)
	return
}

// Today's case: the third 40-minute gate in under three hours is a loop,
// found as job 4116 starts, though round 7's thread ran the first of them:
// the loop belongs to the work, not to one worker. Later runs of the same
// burst share its anchor, so a thread is told once; the evening run is a
// new start, not a loop.
func TestTodaysSqlpipeGateLoopIsFoundAtTheThirdRun(t *testing.T) {
	cfg := defaultImpatienceConfig()
	created, runs := sqlpipeHistory(t, "4116")
	learned, _ := learnedExpectation(cfg, runs)
	if learned != nil {
		t.Fatalf("two successful runs gave a learned expectation %+v; want none below %d", learned, cfg.MinHistory)
	}
	f := findLoop(cfg, "t3:worker", created, runs, learned)
	if f == nil {
		t.Fatal("no loop found at job 4116")
	}
	if len(f.runs) != 2 || f.others != 1 || f.anchor.id != "4053" || f.cost < 37*time.Minute || f.cost > 38*time.Minute {
		t.Fatalf("loop at 4116: %d earlier runs (%d by others), anchor %s, cost %s; want 2 (1), 4053, about 37m40s", len(f.runs), f.others, f.anchor.id, f.cost)
	}

	created, runs = sqlpipeHistory(t, "4123")
	if f := findLoop(cfg, "t3:worker", created, runs, nil); f == nil || f.anchor.id != "4053" {
		t.Fatalf("job 4123: %+v; want the same burst, anchored on 4053", f)
	}

	created, runs = sqlpipeHistory(t, "4147")
	if f := findLoop(cfg, "t3:worker", created, runs, nil); f != nil {
		t.Fatalf("job 4147, nine hours after the last run, was called a loop: %+v", f)
	}
}

// A 40-minute gate that always takes 40 minutes is not late; the same gate
// at 70 minutes is.
func TestALearnedExpectationIsTheUsualRangeNotAFixedTime(t *testing.T) {
	cfg := defaultImpatienceConfig()
	_, runs := sqlpipeHistory(t, "4147") // successful: 31.8, 43.6, 36.8
	runs = append([]*pastRun{{id: "x", ended: true, attempts: 1, created: time.Unix(0, 0), finished: time.Unix(0, 0).Add(47*time.Minute + 54*time.Second)}}, runs...)
	e, why := learnedExpectation(cfg, runs)
	if e == nil {
		t.Fatalf("no expectation: %s", why)
	}
	if e.Declared || e.Expected < 40*time.Minute || e.Expected > 41*time.Minute {
		t.Fatalf("learned %+v; want a median near 40m", e)
	}
	if !(e.OverdueAt > 45*time.Minute && e.OverdueAt < 70*time.Minute) {
		t.Fatalf("overdue at %s; want past a usual 45m run and before 70m", e.OverdueAt)
	}
	if !strings.Contains(e.Source, "learned from 4 successful runs") || !strings.Contains(e.Source, "32m–48m") {
		t.Fatalf("source %q", e.Source)
	}

	// A command that takes seconds is not overdue after seconds more.
	var quick []*pastRun
	for i := 0; i < 5; i++ {
		quick = append(quick, &pastRun{ended: true, attempts: 1, created: time.Unix(0, 0), finished: time.Unix(5, 0)})
	}
	if e, _ := learnedExpectation(cfg, quick); e == nil || e.OverdueAt < e.Expected+cfg.OverdueMargin {
		t.Fatalf("quick command: %+v; want overdue no sooner than the margin", e)
	}
}

func TestImpatienceSettingsAreReadAndABadLineFallsBack(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", dir)
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, impatienceFileName), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("# tuned\nloop_iteration: 5m\nloop_runs: 4\nunstated_after: 20m  # long builds\nenabled: true\n")
	cfg, err := loadImpatienceConfig()
	if err != nil || cfg.LoopIteration != 5*time.Minute || cfg.LoopRuns != 4 || cfg.Unstated != 20*time.Minute {
		t.Fatalf("config %+v, %v", cfg, err)
	}
	write("loop_iteration: 5m\nloop_runs: lots\n")
	cfg, err = loadImpatienceConfig()
	if err == nil || !strings.Contains(err.Error(), ":2:") || cfg != defaultImpatienceConfig() {
		t.Fatalf("bad line: %+v, %v; want the defaults and an error naming line 2", cfg, err)
	}
}
