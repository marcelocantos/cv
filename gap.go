// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A whole job and an inner recipe measure different work even when they
// share a floor. Target also distinguishes instances of a pattern rule.
type floorScope struct {
	File, Rule, Target string
	Step               bool
}

type floorRun struct {
	Floor  Floor         `json:"floor"`
	Target string        `json:"target"`
	Step   bool          `json:"step,omitempty"`
	Actual time.Duration `json:"actual" jsonschema:"elapsed time excluding queue time, in nanoseconds"`
	Limit  time.Duration `json:"limit" jsonschema:"time above which cv nudges, in nanoseconds"`
}

func (w *jobWatch) floorRun(target string, step bool, actual time.Duration, floor *Floor) floorRun {
	return floorRun{Floor: *floor, Target: target, Step: step, Actual: actual, Limit: time.Duration(float64(floor.Min) * w.cfg.WasteRatio)}
}

func (r floorRun) scope() floorScope {
	return floorScope{baselineIdentity(r.Floor.File), r.Floor.Rule, r.Target, r.Step}
}

func baselineIdentity(path string) string {
	path = absPath(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

const acceptedGap = "accepted-gap"

type gapAnswer struct {
	At   time.Time `json:"at"`
	Note string    `json:"note"`
	Run  floorRun  `json:"run"`
}

func (s floorScope) answerPath(dir string) string {
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%t", s.File, s.Rule, s.Target, s.Step)
	return filepath.Join(dir, "no-cause-"+shortHash(key)+".json")
}

// RecordNoCause answers a particular floor nudge, so the numbers come from
// the job's own observation. The answer stays with the original job.
func RecordNoCause(id, target, note string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", errors.New("-note must say what you checked")
	}
	dir, err := jobDir(id)
	if err != nil {
		return "", err
	}
	var run *floorRun
	for _, n := range JobNudges(id) {
		if n.Run == nil || (target != "" && n.Run.Target != target) {
			continue
		}
		if run != nil {
			return "", fmt.Errorf("job %s has several floor nudges. Give the target after -note", id)
		}
		run = n.Run
	}
	if run == nil {
		return "", fmt.Errorf("job %s has no matching floor nudge recorded", id)
	}
	path := run.scope().answerPath(dir)
	answer := gapAnswer{At: time.Now(), Note: note, Run: *run}
	tmp, err := os.CreateTemp(dir, ".no-cause-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	writeErr := json.NewEncoder(tmp).Encode(&answer)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return "", err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("job %s already has an answer for %q", id, run.Target)
		}
		return "", err
	}
	return fmt.Sprintf("job %s / %s: no cause found (%s actual, %s floor, %s): %s",
		id, run.Target, FormatDuration(run.Actual), FormatDuration(run.Floor.Min), times(run.ratio()), note), nil
}

func (r floorRun) ratio() float64 { return float64(r.Actual) / float64(r.Floor.Min) }

type activeGap struct {
	job, answeredJob string
	answer           gapAnswer
	run              floorRun
}

// activeGaps projects one open episode per measured rule and target from
// the jobs in submission order. Only a run submitted after the answer
// can confirm or resolve it. An unsuccessful short run proves nothing.
func activeGaps(jobs []*JobStatus) map[floorScope]activeGap {
	open := map[floorScope]activeGap{}
	home, err := JobsHome()
	if err != nil {
		return open
	}
	baselines := map[string]*Baseline{}
	for _, st := range jobs {
		if st.Impatience == nil {
			continue
		}
		observe := func(run floorRun) {
			// A resumed job keeps its original nudge and answer. Its
			// partial run cannot confirm or clear another job's gap.
			if st.Attempts > 1 {
				return
			}
			key := run.scope()
			gap, found := open[key]
			if !found || !st.Created.After(gap.answer.At) {
				return
			}
			if run.Actual > run.Limit {
				gap.job, gap.run = st.ID, run
				open[key] = gap
			} else if st.State == JobDone {
				delete(open, key)
			}
		}
		if st.State == JobDone || st.State == JobFailed {
			for _, run := range st.Impatience.FloorRuns {
				observe(run)
			}
		}
		for _, n := range st.Impatience.Nudges {
			if n.Run == nil {
				continue
			}
			if st.State == JobRunning {
				observe(*n.Run)
			}
			key := n.Run.scope()
			if _, already := open[key]; already {
				continue
			}
			var answer gapAnswer
			if readJSONFile(key.answerPath(filepath.Join(home, st.ID)), &answer) != nil {
				continue
			}
			b, loaded := baselines[key.File]
			if !loaded {
				b, _ = loadBaselineFile(key.File)
				baselines[key.File] = b
			}
			if !acceptedAfter(b.rule(key.Rule), answer.At) {
				open[key] = activeGap{answeredJob: st.ID, answer: answer}
			}
		}
	}
	for key, gap := range open {
		if gap.job == "" {
			delete(open, key)
		}
	}
	return open
}

func acceptedAfter(rule *BaselineRule, answered time.Time) bool {
	if rule != nil {
		for _, c := range rule.Changes {
			if c.Field == acceptedGap {
				if at, err := time.Parse(time.RFC3339Nano, c.At); err == nil && !at.Before(answered) {
					return true
				}
			}
		}
	}
	return false
}

// AcceptGap logs the measured time and the owner's reason in the
// baseline. The floor still describes the least the work needs.
func AcceptGap(cvfile, rule, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return errors.New("accepting a gap requires -reason")
	}
	file := baselineIdentity(cvfile + BaselineSuffix)
	b, err := LoadBaseline(cvfile)
	if err != nil {
		return err
	}
	r := b.rule(rule)
	if r == nil {
		return fmt.Errorf("no baseline rule %q in %s", rule, file)
	}
	jobs, err := listJobs(false)
	if err != nil {
		return err
	}
	var runs []floorRun
	for key, gap := range activeGaps(jobs) {
		if key.File == file && key.Rule == rule {
			runs = append(runs, gap.run)
		}
	}
	if len(runs) == 0 {
		return fmt.Errorf("rule %q has no gap awaiting attention", rule)
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].Target < runs[j].Target })
	at := time.Now().UTC().Format(time.RFC3339Nano)
	for _, run := range runs {
		r.Changes = append(r.Changes, BaselineChange{
			At: at, Field: acceptedGap, From: run.Floor.Min.String(), To: run.Actual.String(), Reason: reason,
		})
	}
	return writeBaseline(file, b)
}
