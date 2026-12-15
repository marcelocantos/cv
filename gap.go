// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// A whole job and an inner recipe measure different work even when they
// share a floor. Target also distinguishes instances of a pattern rule.
type floorScope struct {
	File, Rule, Target string
	Step               bool
	Aggregate          bool
}

type floorRun struct {
	Floor     Floor         `json:"floor"`
	Target    string        `json:"target"`
	Step      bool          `json:"step,omitempty"`
	Aggregate bool          `json:"aggregate,omitempty"`
	Actual    time.Duration `json:"actual" jsonschema:"elapsed time excluding queue time, in nanoseconds"`
	Limit     time.Duration `json:"limit" jsonschema:"time above which cv nudges, in nanoseconds"`
}

func (w *jobWatch) floorRun(target string, step bool, actual time.Duration, floor *Floor) floorRun {
	return floorRun{Floor: *floor, Target: target, Step: step, Actual: actual, Limit: time.Duration(float64(floor.Min) * w.cfg.WasteRatio)}
}

func (r floorRun) scope() floorScope {
	return floorScope{baselineIdentity(r.Floor.File), r.Floor.Rule, r.Target, r.Step, r.Aggregate}
}

func baselineIdentity(path string) string {
	path = absPath(path)
	if path != "" {
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			return filepath.Join(dir, filepath.Base(path))
		}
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
	if s.Aggregate {
		key += "\x00aggregate"
	}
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
	measuredAt       time.Time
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
	now := time.Now()
	for _, st := range jobs {
		if st.Impatience == nil {
			continue
		}
		observe := func(run floorRun, at time.Time) {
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
				gap.job, gap.run, gap.measuredAt = st.ID, run, at
				b, loaded := baselines[key.File]
				if !loaded {
					// A draft or unreadable acceptance leaves the gap open.
					b, _ = baselineAt(key.File, "HEAD")
					baselines[key.File] = b
				}
				changes, field := key.acceptances(b)
				if !at.IsZero() && gap.accepted(changes, field, now) {
					delete(open, key)
				} else {
					open[key] = gap
				}
			} else if st.State == JobDone {
				delete(open, key)
			}
		}
		ended := st.State == JobDone || st.State == JobFailed
		if st.State == JobRunning || ended {
			for _, n := range st.Impatience.Nudges {
				if n.Run == nil {
					continue
				}
				if !ended {
					observe(*n.Run, n.At)
				} else if !slices.ContainsFunc(st.Impatience.FloorRuns, func(run floorRun) bool {
					return run.scope() == n.Run.scope()
				}) {
					// The nudge proves an overrun. Without the final
					// measurement it cannot close the finished case.
					observe(*n.Run, time.Time{})
				}
			}
		}
		if ended {
			for _, run := range st.Impatience.FloorRuns {
				key := run.scope()
				at := st.Finished
				for _, n := range st.Impatience.Nudges {
					// An earlier acceptance still counts if the final
					// measurement exactly repeats what the owner saw.
					if n.Run != nil && n.Run.Floor.Min == run.Floor.Min && n.Run.Actual == run.Actual &&
						n.Run.scope() == key && !n.At.IsZero() && n.At.Before(at) {
						at = n.At
					}
				}
				observe(run, at)
			}
		}
		for _, n := range st.Impatience.Nudges {
			if n.Run == nil {
				continue
			}
			key := n.Run.scope()
			if _, already := open[key]; already {
				continue
			}
			var answer gapAnswer
			if readJSONFile(key.answerPath(filepath.Join(home, st.ID)), &answer) != nil {
				continue
			}
			open[key] = activeGap{answeredJob: st.ID, answer: answer}
		}
	}
	for key, gap := range open {
		if gap.job == "" {
			delete(open, key)
		}
	}
	return open
}

func (s floorScope) acceptances(b *Baseline) ([]BaselineChange, string) {
	if s.Aggregate {
		field := acceptedGap + ":" + s.Rule
		if b != nil {
			return b.Changes, field
		}
		return nil, field
	}
	if r := b.rule(s.Rule); r != nil {
		return r.Changes, acceptedGap
	}
	return nil, acceptedGap
}

func (g activeGap) accepted(changes []BaselineChange, field string, now time.Time) bool {
	from, to := g.run.Floor.Min.String(), g.run.Actual.String()
	earliest := g.answer.At
	if g.measuredAt.After(earliest) {
		earliest = g.measuredAt
	}
	for _, c := range changes {
		if c.Field != field || c.Target != g.run.Target || c.Step != g.run.Step || c.Job != g.job ||
			c.From != from || c.To != to {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, c.At); err == nil && !at.Before(earliest) && !at.After(now) {
			return true
		}
	}
	return false
}

func (g activeGap) acceptance(field string, at time.Time, reason string) BaselineChange {
	return BaselineChange{
		At: at.UTC().Format(time.RFC3339Nano), Field: field, Reason: reason,
		From: g.run.Floor.Min.String(), To: g.run.Actual.String(),
		Target: g.run.Target, Step: g.run.Step, Job: g.job,
	}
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
	if b == nil {
		return fmt.Errorf("no baseline at %s", file)
	}
	jobs, err := listJobs(false)
	if err != nil {
		return err
	}
	var gaps []activeGap
	for key, gap := range activeGaps(jobs) {
		if key.File == file && key.Rule == rule {
			gaps = append(gaps, gap)
		}
	}
	if len(gaps) == 0 {
		return fmt.Errorf("rule %q has no gap awaiting attention", rule)
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i].run.Target < gaps[j].run.Target })
	now := time.Now()
	var forRule, aggregate []BaselineChange
	for _, gap := range gaps {
		run := gap.run
		if gap.measuredAt.IsZero() {
			return fmt.Errorf("job %s has no final measurement to accept", gap.job)
		}
		prior, field := run.scope().acceptances(b)
		if gap.accepted(prior, field, now) {
			continue
		}
		change := gap.acceptance(field, now, reason)
		if run.Aggregate {
			aggregate = append(aggregate, change)
		} else {
			forRule = append(forRule, change)
		}
	}
	if len(forRule) > 0 {
		r := b.rule(rule)
		if r == nil {
			return fmt.Errorf("rule %q is missing from %s", rule, file)
		}
		r.Changes = append(r.Changes, forRule...)
	}
	if len(forRule)+len(aggregate) == 0 {
		return nil // the current working copy already records this acceptance
	}
	b.Changes = append(b.Changes, aggregate...)
	return writeBaseline(file, b)
}
