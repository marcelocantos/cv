// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestABaselineIsCheckedWhenRead(t *testing.T) {
	good := `{"rules": {"gate": {"floor": "6m", "reason": "TLC liveness: fairness tableau over 240k states",
		"volume": {"measure": "state", "command": "echo 240000"},
		"typical": {"time": "7m", "volume": 240000, "machine": "x"},
		"changes": [{"at": "2026-12-16", "field": "typical", "from": "6m30s", "to": "7m", "reason": "added the fairness checks"}]}}}`
	b, err := ParseBaseline([]byte(good))
	if err != nil || b.Rules["gate"].Floor != "6m" || b.Rules["gate"].Typical.perUnit() != 7*time.Minute/240000 {
		t.Fatalf("ParseBaseline = %+v, %v", b, err)
	}
	for name, bad := range map[string]string{
		"floor without a reason":  `{"rules": {"gate": {"floor": "6m"}}}`,
		"floor that is no time":   `{"rules": {"gate": {"floor": "soon", "reason": "x"}}}`,
		"change without a reason": `{"rules": {"gate": {"changes": [{"field": "floor", "from": "1m", "to": "2m"}]}}}`,
		"unknown field":           `{"rules": {"gate": {"flor": "6m"}}}`,
		"volume without command":  `{"rules": {"gate": {"volume": {"measure": "test"}}}}`,
	} {
		if _, err := ParseBaseline([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func buildTestGraph(t *testing.T, path string) *Graph {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(strings.NewReader(string(src)))
	if err != nil {
		t.Fatal(err)
	}
	g, err := BuildGraph(f, NewVars(), &BuildState{Targets: map[string]*TargetState{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	g.ApplyBaseline(b, path+BaselineSuffix)
	return g
}

func floorOf(t *testing.T, g *Graph, target string) *Floor {
	t.Helper()
	r, err := g.Resolve(target)
	if err != nil {
		t.Fatal(err)
	}
	return r.floor
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Floors live in one place, the baseline beside the cvfile, keyed by the
// rule's targets as written.
func TestTheBaselineGivesRulesTheirFloors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cvfile")
	writeFile(t, path, "!gate [pool: lab]: build\n    run-gate\n\nbuild/{name}.o: src/{name}.c\n    cc\n")
	writeFile(t, path+BaselineSuffix, `{"rules": {"gate": {"floor": "6m", "reason": "TLC [liveness]: 240k states"}, "build/{name}.o": {"floor": "2s", "reason": "one small file"}}}`)
	g := buildTestGraph(t, path)
	gate := floorOf(t, g, "gate")
	if gate == nil || gate.Min != 6*time.Minute || gate.Reason != "TLC [liveness]: 240k states" || gate.Rule != "gate" || gate.File != path+BaselineSuffix {
		t.Fatalf("gate floor %+v", gate)
	}
	if obj := floorOf(t, g, "build/x.o"); obj == nil || obj.Min != 2*time.Second || obj.Rule != "build/{name}.o" {
		t.Fatalf("pattern rule floor %+v", obj)
	}
	if _, err := Parse(strings.NewReader("!gate [floor: 6m \"a\"]:\n    x\n")); err == nil {
		t.Error("a floor in the cvfile was accepted; floors live in the baseline")
	}
}

// gitRepo makes a repository in dir holding files, committed.
func gitRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), body)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-q", "-m", "floors"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=cv test", "-c", "user.email=cv@test", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// The measured agent cannot raise its own floor: a raise counts only once
// committed, a cut counts at once, and a floor never committed does not
// count at all.
func TestAFloorRisesOnlyByCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cvfile")
	gitRepo(t, dir, map[string]string{
		"cvfile":               "!gate:\n    x\n\n!lint:\n    x\n\n!new:\n    x\n",
		"cvfile.baseline.json": `{"rules": {"gate": {"floor": "30s", "reason": "replays 3 fixtures"}, "lint": {"floor": "5s", "reason": "one pass over 40 files"}}}`,
	})
	writeFile(t, path+BaselineSuffix, `{"rules": {"gate": {"floor": "40m", "reason": "it always takes this long"}, "lint": {"floor": "2s", "reason": "one pass over 40 files, cached"}, "new": {"floor": "1h", "reason": "brand new"}}}`)
	g := buildTestGraph(t, path)
	var c committedFloors

	gate, why := c.effective(floorOf(t, g, "gate"))
	if gate == nil || gate.Min != 30*time.Second || gate.Reason != "replays 3 fixtures" || !strings.Contains(gate.Note, "raises it to 40m, which counts once committed") {
		t.Fatalf("raised floor: %+v (%s); want the committed 30s, saying the raise does not count yet", gate, why)
	}
	if lint, _ := c.effective(floorOf(t, g, "lint")); lint == nil || lint.Min != 2*time.Second || !strings.Contains(lint.Note, "lowered from 5s") {
		t.Fatalf("lowered floor: %+v; want 2s at once", lint)
	}
	if f, why := c.effective(floorOf(t, g, "new")); f != nil || !strings.Contains(why, "not committed") {
		t.Fatalf("uncommitted floor: %+v (%s); want none, saying it is not committed", f, why)
	}

	other := filepath.Join(dir, "other.cvfile")
	writeFile(t, other, "!x:\n    x\n")
	writeFile(t, other+BaselineSuffix, `{"rules": {"x": {"floor": "1h", "reason": "mine"}}}`)
	if f, why := c.effective(floorOf(t, buildTestGraph(t, other), "x")); f != nil || !strings.Contains(why, "not in git at HEAD") {
		t.Fatalf("untracked baseline: %+v (%s); want no floor", f, why)
	}
}

// The `cv gate` runs in /Volumes/Storage/worktrees/sqlpipe-replica-faults
// on 2026-12-15: job id, start (local time), minutes taken, exit status,
// and the worker thread. Fix round 7 ran in one thread, rounds 8 to 10 in
// another.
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
	usual, _ := usualTime(cfg, runs)
	if usual != nil {
		t.Fatalf("two successful runs gave a usual time %+v; want none below %d", usual, cfg.MinHistory)
	}
	f := findLoop(cfg, "t3:worker", created, runs, usual)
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

// History spots a slower run; it says nothing about what is acceptable.
func TestTheUsualTimeSpotsASlowerRun(t *testing.T) {
	cfg := defaultImpatienceConfig()
	_, runs := sqlpipeHistory(t, "4147") // successful: 31.8, 43.6, 36.8
	runs = append([]*pastRun{{id: "x", ended: true, attempts: 1, created: time.Unix(0, 0), finished: time.Unix(0, 0).Add(47*time.Minute + 54*time.Second)}}, runs...)
	u, why := usualTime(cfg, runs)
	if u == nil {
		t.Fatalf("no usual time: %s", why)
	}
	if u.Median < 40*time.Minute || u.Median > 41*time.Minute || u.Runs != 4 || !(u.SlowAt > 45*time.Minute && u.SlowAt < 70*time.Minute) {
		t.Fatalf("usual %+v; want a median near 40m, slower past a usual 45m run and before 70m", u)
	}
	if !strings.Contains(u.describe(), "median of 4 successful runs here, 32m–48m") {
		t.Fatalf("describe: %s", u.describe())
	}
}

// A floor that an earlier run finished under is not a floor.
func TestAFloorThatRunsBeatIsFound(t *testing.T) {
	_, runs := sqlpipeHistory(t, "4147")
	oldest, fastest := beatenBy(runs, 35*time.Minute)
	if oldest == nil || oldest.id != "4053" || fastest.id != "4053" {
		t.Fatalf("beaten by %+v, fastest %+v; want 4053 (31.8m, successful)", oldest, fastest)
	}
	if oldest, _ := beatenBy(runs, 30*time.Minute); oldest != nil {
		t.Fatalf("a 30m floor was beaten by %s; only failed runs were faster", oldest.id)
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
	write("# tuned\nwaste_ratio: 5\nloop_iteration: 5m\nloop_runs: 4\nno_floor_after: 20m  # long builds\nenabled: true\n")
	cfg, err := loadImpatienceConfig()
	if err != nil || cfg.WasteRatio != 5 || cfg.LoopIteration != 5*time.Minute || cfg.LoopRuns != 4 || cfg.NoFloorAfter != 20*time.Minute {
		t.Fatalf("config %+v, %v", cfg, err)
	}
	write("loop_iteration: 5m\nwaste_ratio: 1\n")
	cfg, err = loadImpatienceConfig()
	if err == nil || !strings.Contains(err.Error(), ":2:") || cfg != defaultImpatienceConfig() {
		t.Fatalf("bad line: %+v, %v; want the defaults and an error naming line 2", cfg, err)
	}
}

// floorRuns is n successful runs of a step with the given floor recorded,
// newest first, a day apart, each taking took and keeping busy of 16 cores
// busy.
func floorRuns(n int, floor, took time.Duration, busy float64) []*pastRun {
	var runs []*pastRun
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		created := now.Add(-time.Duration(i+1) * time.Hour)
		runs = append(runs, &pastRun{id: strconv.Itoa(100 - i), dir: strconv.Itoa(100 - i), created: created, finished: created.Add(took), attempts: 1, ended: true,
			record: &JobImpatience{Floor: &Floor{Min: floor, Rule: "gate"}, Use: &RunUse{Wall: took, CPU: time.Duration(busy * 16 * float64(took)), Cores: 16}}})
	}
	return runs
}

// No floor is final on its say-so: a standing floor is challenged again
// after enough runs, unless cv's own measurement proves it.
func TestAStandingFloorIsChallengedUntilAMeasurementProvesIt(t *testing.T) {
	cfg := defaultImpatienceConfig()
	w := &jobWatch{cfg: cfg, dir: t.TempDir(), now: func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) }}
	floor := &Floor{Min: 30 * time.Second, Rule: "gate", Reason: "replays 3 fixtures"}

	if r := w.reviewFloor(floor, floorRuns(cfg.RechallengeRuns-2, floor.Min, 5*time.Minute, 0.05)); r != nil {
		t.Fatalf("challenged after %d runs in a day: %+v", cfg.RechallengeRuns-1, r)
	}
	r := w.reviewFloor(floor, floorRuns(cfg.RechallengeRuns-1, floor.Min, 5*time.Minute, 0.05))
	if r == nil || r.cycle != 1 || r.runs != cfg.RechallengeRuns || r.ratio != 10 || r.anchor.id != strconv.Itoa(100-cfg.RechallengeRuns+2) {
		t.Fatalf("review at run %d: %+v", cfg.RechallengeRuns, r)
	}
	text := w.reviewText(floor, r)
	for _, want := range []string{"has stood for 20 runs", "take 10× it", "I think it can come down", "split a model", "kept 0.8 of 16 cores busy", "points at waiting or serial work", "3 runs in a row sit within 1.5× it with 75% of the cores busy"} {
		if !strings.Contains(text, want) {
			t.Errorf("review text lacks %q:\n%s", want, text)
		}
	}

	// At the floor with the cores busy: proven, not challenged.
	if r := w.reviewFloor(floor, floorRuns(cfg.RechallengeRuns-1, floor.Min, 36*time.Second, 0.9)); r != nil {
		t.Fatalf("a floor its runs meet with the cores busy was challenged: %+v", r)
	}
	if !strings.Contains(w.record.Proven, "at 1.2×, 90% of cores busy") {
		t.Fatalf("proof recorded as %q", w.record.Proven)
	}

	// Runs under an earlier floor value do not count toward this one.
	runs := append(floorRuns(3, floor.Min, 5*time.Minute, 0.05), floorRuns(30, time.Minute, 5*time.Minute, 0.05)[3:]...)
	if r := w.reviewFloor(floor, runs); r != nil {
		t.Fatalf("runs under the old floor counted toward the new one: %+v", r)
	}
}

func TestAnIdleRunSaysSo(t *testing.T) {
	idle := &RunUse{Wall: 40 * time.Minute, CPU: 40 * time.Minute, Cores: 16, Load: 3}
	if d := idle.describe(); !strings.Contains(d, "kept 1.0 of 16 cores busy") || !strings.Contains(d, "points at waiting or serial work") || strings.Contains(d, "starved") {
		t.Fatalf("idle run: %s", d)
	}
	starved := &RunUse{Wall: 40 * time.Minute, CPU: 40 * time.Minute, Cores: 16, Load: 90}
	if d := starved.describe(); !strings.Contains(d, "load was 90, so it may also have been starved") {
		t.Fatalf("starved run: %s", d)
	}
	busy := &RunUse{Wall: 10 * time.Minute, CPU: 140 * time.Minute, Cores: 16, Load: 14}
	if d := busy.describe(); strings.Contains(d, "points at") {
		t.Fatalf("busy run: %s", d)
	}
}
