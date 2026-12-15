// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=cv test", "-c", "user.email=cv@test", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The commit a job starts at is read from the repository's own files, in
// every layout git leaves them.
func TestGitHeadReadsTheCommitWithoutGit(t *testing.T) {
	repo := t.TempDir()
	gitRepo(t, repo, map[string]string{"cvfile": "!x:\n    true\n"})
	head := gitIn(t, repo, "rev-parse", "HEAD")
	sub := filepath.Join(repo, "sub")
	gitIn(t, repo, "checkout", "-q", "-b", "feature")
	if got := gitHead(repo); got != head {
		t.Fatalf("loose ref: %q, want %q", got, head)
	}
	gitIn(t, repo, "pack-refs", "--all")
	if got := gitHead(repo); got != head {
		t.Fatalf("packed ref: %q, want %q", got, head)
	}
	if err := exec.Command("mkdir", sub).Run(); err != nil {
		t.Fatal(err)
	}
	if got := gitHead(sub); got != head {
		t.Fatalf("from a subdirectory: %q, want %q", got, head)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "other", wt)
	if got := gitHead(wt); got != head {
		t.Fatalf("worktree: %q, want %q", got, head)
	}
	gitIn(t, repo, "checkout", "-q", "--detach")
	if got := gitHead(repo); got != head {
		t.Fatalf("detached: %q, want %q", got, head)
	}
	if got := gitHead(t.TempDir()); got != "" {
		t.Fatalf("outside a repository: %q", got)
	}
}

// trendRuns is successful runs, newest first, one a day starting from
// day0, taking took[i] at a commit whose short form is commits[i] padded
// to ten digits.
func trendRuns(took []time.Duration, commits []int) []*pastRun {
	day0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.Local)
	var runs []*pastRun
	for i, d := range took {
		created := day0.Add(time.Duration(i) * 24 * time.Hour)
		runs = append([]*pastRun{{id: fmt.Sprint(1000 + i), created: created, finished: created.Add(d), attempts: 1, ended: true,
			record: &JobImpatience{Commit: fmt.Sprintf("%010d%030d", commits[i], 0)}}}, runs...)
	}
	return runs
}

// "It used to take 15 seconds to run all the tests. Now it's taking 5
// minutes." Each run looks like its neighbours; the earliest runs do not.
func TestATrendComparesWithTheEarliestRunsAndNamesTheJump(t *testing.T) {
	cfg := defaultImpatienceConfig()
	var took []time.Duration
	var commits []int
	for i := 0; i < 8; i++ { // 15 s, then a jump at commit 9 to ~1 min, then a creep
		took = append(took, 15*time.Second)
		commits = append(commits, i+1)
	}
	for i := 0; i < 16; i++ {
		took = append(took, time.Minute+time.Duration(i)*15*time.Second)
		commits = append(commits, i+9)
	}
	runs := trendRuns(took, commits)
	f := findTrend(cfg, runs)
	if f == nil {
		t.Fatal("no trend found from 15 s to ~5 min")
	}
	if f.early != 15*time.Second || f.recent < 4*time.Minute || f.best.took() != 15*time.Second {
		t.Fatalf("trend %+v; want early 15s, recent ~4.5m, best 15s", f)
	}
	if f.before.id != "1007" || f.after.id != "1008" {
		t.Fatalf("jump between jobs %s and %s; want 1007 and 1008", f.before.id, f.after.id)
	}
	d := f.describe(cfg.TrendRuns)
	for _, want := range []string{"~15s in its first 5 runs (from Nov 1", "fastest 15s", "in its last 5", "between job 1007 at 0000000008, 15s and job 1008 at 0000000009, 1m",
		"bisect `git log 0000000008..0000000009`"} {
		if !strings.Contains(d, want) {
			t.Errorf("describe lacks %q:\n%s", want, d)
		}
	}

	// A steady step, a short history, or growth of seconds is no trend.
	steady := make([]time.Duration, 24)
	for i := range steady {
		steady[i] = 5 * time.Minute
	}
	if f := findTrend(cfg, trendRuns(steady, commits)); f != nil {
		t.Fatalf("a steady 5-minute step trended: %+v", f)
	}
	if f := findTrend(cfg, runs[:2*cfg.TrendRuns-1]); f != nil {
		t.Fatalf("a trend from %d runs: %+v", 2*cfg.TrendRuns-1, f)
	}
	small := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second,
		9 * time.Second, 9 * time.Second, 9 * time.Second, 9 * time.Second, 9 * time.Second}
	if f := findTrend(cfg, trendRuns(small, commits)); f != nil {
		t.Fatalf("growth of seconds trended: %+v", f)
	}
}

func TestAJumpWithoutACodeChangeSaysSo(t *testing.T) {
	cfg := defaultImpatienceConfig()
	took := []time.Duration{}
	for i := 0; i < 5; i++ {
		took = append(took, 15*time.Second)
	}
	for i := 0; i < 5; i++ {
		took = append(took, 5*time.Minute)
	}
	same := make([]int, 10)
	f := findTrend(cfg, trendRuns(took, same))
	if f == nil || !strings.Contains(f.describe(cfg.TrendRuns), "the same commit, so the code did not change") {
		t.Fatalf("trend %+v", f)
	}
}
