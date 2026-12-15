// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Trends (🎯T43): "it used to take 15 seconds to run all the tests; now
// it takes 5 minutes". A step whose typical time has crept up over weeks
// can look normal against its recent neighbours, so the trend compares the
// newest runs with the earliest and the best, which a slow creep cannot
// redefine. Each job records the commit its directory was at when it
// started, so a trend names where the time jumped, for bisecting.

package cv

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// gitHead returns the commit dir's repository is at, read from its files
// (HEAD, refs, packed-refs) without running git, or "" when dir is not in
// a repository or the commit cannot be read.
func gitHead(dir string) string {
	gitDir := ""
	for d := dir; ; d = filepath.Dir(d) {
		dotGit := filepath.Join(d, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				gitDir = dotGit
			} else if data, err := os.ReadFile(dotGit); err == nil {
				// A worktree: "gitdir: <path>".
				if p, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: "); ok {
					if !filepath.IsAbs(p) {
						p = filepath.Join(d, p)
					}
					gitDir = p
				}
			}
			break
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
	if gitDir == "" {
		return ""
	}
	// A worktree keeps its HEAD here and its refs in the common directory.
	commonDir := gitDir
	if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		p := strings.TrimSpace(string(data))
		if !filepath.IsAbs(p) {
			p = filepath.Join(gitDir, p)
		}
		commonDir = p
	}
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	ref, isRef := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: ")
	if !isRef {
		return validCommit(ref)
	}
	for _, d := range []string{gitDir, commonDir} {
		if data, err := os.ReadFile(filepath.Join(d, filepath.FromSlash(ref))); err == nil {
			return validCommit(strings.TrimSpace(string(data)))
		}
	}
	packed, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(packed), "\n") {
		if hash, name, ok := strings.Cut(line, " "); ok && name == ref {
			return validCommit(hash)
		}
	}
	return ""
}

func validCommit(s string) string {
	if len(s) < 40 || strings.Trim(s, "0123456789abcdef") != "" {
		return ""
	}
	return s
}

func shortCommit(c string) string {
	if len(c) > 10 {
		return c[:10]
	}
	return c
}

// trendFinding is a step that has grown: its newest runs against its
// earliest and its best.
type trendFinding struct {
	early, recent time.Duration // medians of the first and last TrendRuns successful runs
	earlyFrom     time.Time     // when the first of them ran
	best          *pastRun      // the fastest successful run cv has
	anchor        *pastRun      // the earliest run, which anchors the nudge
	ratio         float64       // recent over early
	// The biggest step: the last run before it and the first after it.
	before, after *pastRun
}

// level says how many times over the trend has tripled since it was
// first found, so it is told again only when it has grown that much more.
func (f *trendFinding) level(cfg impatienceConfig) int {
	return int(math.Log(f.ratio) / math.Log(cfg.TrendRatio))
}

// findTrend reports a step whose newest TrendRuns successful runs take at
// least TrendRatio times, and TrendMargin more than, its first TrendRuns.
// runs is newest first. The biggest step is where splitting the runs in
// two leaves each side closest to its own median, in log time.
func findTrend(cfg impatienceConfig, runs []*pastRun) *trendFinding {
	var ok []*pastRun // oldest first
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].succeeded() {
			ok = append(ok, runs[i])
		}
	}
	k := cfg.TrendRuns
	if len(ok) < 2*k {
		return nil
	}
	took := func(rs []*pastRun) []time.Duration {
		out := make([]time.Duration, len(rs))
		for i, r := range rs {
			out[i] = r.took()
		}
		return out
	}
	f := &trendFinding{early: medianDuration(took(ok[:k])), recent: medianDuration(took(ok[len(ok)-k:])), earlyFrom: ok[0].created, anchor: ok[0]}
	if f.early <= 0 || float64(f.recent) < cfg.TrendRatio*float64(f.early) || f.recent-f.early < cfg.TrendMargin {
		return nil
	}
	f.ratio = float64(f.recent) / float64(f.early)
	f.best = ok[0]
	for _, r := range ok {
		if r.took() < f.best.took() {
			f.best = r
		}
	}
	logs := make([]float64, len(ok))
	for i, r := range ok {
		logs[i] = math.Log(r.took().Seconds())
	}
	cost := func(xs []float64) float64 {
		s := slices.Clone(xs)
		slices.Sort(s)
		m := s[len(s)/2]
		var c float64
		for _, x := range xs {
			c += math.Abs(x - m)
		}
		return c
	}
	bestSplit, bestCost := 0, math.Inf(1)
	for s := 1; s < len(ok); s++ {
		if c := cost(logs[:s]) + cost(logs[s:]); c < bestCost {
			bestSplit, bestCost = s, c
		}
	}
	f.before, f.after = ok[bestSplit-1], ok[bestSplit]
	return f
}

// commitOf is the commit a run recorded, or "".
func commitOf(r *pastRun) string {
	if r.record == nil {
		return ""
	}
	return r.record.Commit
}

// describe says how the step grew, with the numbers, and where.
func (f *trendFinding) describe(k int) string {
	s := fmt.Sprintf("it took ~%s in its first %d runs (from %s; fastest %s, job %s) and ~%s in its last %d, %s as long",
		FormatDuration(f.early), k, f.earlyFrom.Local().Format("Jan 2"), FormatDuration(f.best.took()), f.best.id,
		FormatDuration(f.recent), k, times(f.ratio))
	run := func(r *pastRun) string {
		if c := commitOf(r); c != "" {
			return fmt.Sprintf("job %s at %s, %s", r.id, shortCommit(c), FormatDuration(r.took()))
		}
		return fmt.Sprintf("job %s, %s", r.id, FormatDuration(r.took()))
	}
	s += fmt.Sprintf(". The biggest step came between %s and %s", run(f.before), run(f.after))
	switch b, a := commitOf(f.before), commitOf(f.after); {
	case b != "" && a != "" && b == a:
		s += ": the same commit, so the code did not change; look at the data, the environment or the machine"
	case b != "" && a != "":
		s += fmt.Sprintf(": bisect `git log %s..%s`", shortCommit(b), shortCommit(a))
	}
	return s
}

func (w *jobWatch) trendText(f *trendFinding, floor *Floor) string {
	ask := "Declare a floor from what the work needs, and commit it."
	if floor != nil {
		ask = fmt.Sprintf("Its floor is %s: a step that was once this fast is strong evidence the floor can come down too.", FormatDuration(floor.Min))
	}
	return fmt.Sprintf("cv: job %s (%s) has grown: %s. Something doesn't feel right. %s\n"+
		"Find what changed before running it again. %s\n%s",
		w.id, w.what(), f.describe(w.cfg.TrendRuns), ask, usualSuspects, nudgeFooter)
}
