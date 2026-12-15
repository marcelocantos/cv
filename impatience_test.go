// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAFloorCarriesItsReason(t *testing.T) {
	f, err := ParseFloor(`6m "TLC liveness: fairness tableau over 240k states"`)
	if err != nil || f.Min != 6*time.Minute || f.Reason != "TLC liveness: fairness tableau over 240k states" {
		t.Fatalf("ParseFloor = %+v, %v", f, err)
	}
	for _, bad := range []string{"6m", `6m ""`, "soon \"why\"", "-1m \"why\"", ""} {
		if _, err := ParseFloor(bad); err == nil {
			t.Errorf("ParseFloor(%q) accepted", bad)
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
	f.Path = path
	g, err := BuildGraph(f, NewVars(), &BuildState{Targets: map[string]*TargetState{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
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

func TestFloorAnnotationReachesTheResolvedRule(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cvfile")
	src := "!gate [floor: 6m \"TLC [liveness]: 240k states\"] [pool: lab]: build\n    run-gate\n\n" +
		"build/{name}.o [floor: 2s \"one small file\"]: src/{name}.c\n    cc\n"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	g := buildTestGraph(t, path)
	gate := floorOf(t, g, "gate")
	if gate == nil || gate.Min != 6*time.Minute || gate.Reason != "TLC [liveness]: 240k states" || gate.Rule != "gate" || gate.File != path {
		t.Fatalf("gate floor %+v", gate)
	}
	if obj := floorOf(t, g, "build/x.o"); obj == nil || obj.Min != 2*time.Second || obj.Rule != "build/{name}.o" {
		t.Fatalf("pattern rule floor %+v", obj)
	}
	for _, bad := range []string{"!gate [floor: 6m]:\n    x\n", "!gate [floor: 6m \"a\"] [floor: 1m \"b\"]:\n    x\n", "!gate [expect: 6m \"a\"]:\n    x\n"} {
		if _, err := Parse(strings.NewReader(bad)); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
}

// gitRepo makes a repository in dir holding files, committed.
func gitRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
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
	gitRepo(t, dir, map[string]string{"cvfile": "!gate [floor: 30s \"replays 3 fixtures\"]:\n    x\n\n!lint [floor: 5s \"one pass over 40 files\"]:\n    x\n"})
	if err := os.WriteFile(path, []byte("!gate [floor: 40m \"it always takes this long\"]:\n    x\n\n!lint [floor: 2s \"one pass over 40 files, cached\"]:\n    x\n\n!new [floor: 1h \"brand new\"]:\n    x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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

	untracked := filepath.Join(dir, "other.cvfile")
	if err := os.WriteFile(untracked, []byte("!x [floor: 1h \"mine\"]:\n    x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, why := c.effective(floorOf(t, buildTestGraph(t, untracked), "x")); f != nil || !strings.Contains(why, "not in git at HEAD") {
		t.Fatalf("untracked cvfile: %+v (%s); want no floor", f, why)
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
