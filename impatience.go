// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Impatience (🎯T43): a detached job that takes far longer than its work
// needs, or a long job used as the inner loop of a fix, tells the agent that
// started it while it is still running, so the agent looks for the cause
// instead of climbing a slow hill without noticing the time.
//
// What a run is measured against is a floor, never a forecast. A floor,
// declared for a rule in the cvfile's committed baseline (baseline.go), is
// the least the work needs: the
// data it moves, the CPU work, the states it explores, the waits it makes
// on purpose, laid out across the machine's cores, so the critical path,
// not the sum of the steps. A nudge reports the waste ratio, the run's
// time over its floor, so a step that reliably runs at 40× its floor is
// nudged however predictable it is. Checking a run against its owner's
// prediction would only test the prediction. A nudge also says how many
// of the cores the run kept busy: a long run with low CPU use points at
// waiting or serial work.
//
// The agent whose run is measured cannot move its own floor to quiet a
// nudge. A floor counts only as committed: cv uses the lower of the working
// baseline's floor and the one at git HEAD, so a floor moves down freely
// and up only by a deliberate commit, visible as a diff with its reason.
// There is no command-line floor. A floor that earlier runs beat is not a
// floor, and cv says so. The baseline's committed typical and best times,
// with the work volume they measured, catch a rule whose time per unit of
// work or whose total time has risen.
//
// History never says what is acceptable. It spots a run slower than its
// own usual, and a nudge about that still says the usual is no standard;
// and it watches the trend against the earliest and best runs (trend.go).
//
// No floor is final on its say-so. Every rechallenge_runs runs or
// rechallenge_days days a standing floor is challenged again, briefly:
// can the work itself shrink? It stops only when cv's own measurement
// proves the floor: recent runs within 1.5× it with most cores busy.
//
// Nine conditions nudge, each once:
//
//   - waste: the job has run more than waste_ratio × its floor;
//   - step: an inner cvfile step has run more than waste_ratio × its floor;
//   - nofloor: the job has run long with no committed floor (once per
//     command, directory and thread);
//   - slower: the job has run past the top of its usual range;
//   - floorhigh: earlier runs of the command finished below its floor;
//   - review: a floor has stood for rechallenge_runs runs or
//     rechallenge_days days without a measurement proving it;
//   - trend: the newest runs take several times the earliest, with where
//     the time jumped;
//   - baseline: recent runs are slower than the committed baseline, per
//     unit of work or in total;
//   - loop: the same long command is run again and again in one
//     directory, when one turn of a fix should cost minutes. The runs
//     count whichever thread started them, because successive workers on
//     one fix inherit its loop; each thread is told once per burst.
//
// The job's own cv process watches itself: it knows which steps are
// running, and needs no daemon. A nudge goes to the T3 thread its end-of-job
// notice goes to, and is recorded on the job (impatience.json), where
// cv -status ID and the MCP interface show it. A nudge never stops, slows or
// reorders anything. Each is claimed once with an exclusive file, so a
// resumed attempt or a concurrent run of the same burst does not send it
// again.

package cv

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// errNoCPUReading: this platform gives cv no process CPU times.
var errNoCPUReading = errors.New("cv cannot read process CPU time on this platform")

// Floor is the least a step needs, declared in its cvfile's baseline with
// why.
type Floor struct {
	Min    time.Duration `json:"min" jsonschema:"the least the work needs, in nanoseconds"`
	Reason string        `json:"reason" jsonschema:"why the work needs that long: data moved, CPU work, states, deliberate waits"`
	Rule   string        `json:"rule" jsonschema:"the rule it is declared for, as written"`
	File   string        `json:"file,omitempty" jsonschema:"the baseline it is declared in"`
	// Note says how the floor that counts differs from the working
	// cvfile's.
	Note string `json:"note,omitempty" jsonschema:"how the committed floor differs from the working baseline's"`
}

func (f *Floor) describe() string {
	s := fmt.Sprintf("its floor of %s (on `%s`: %q", FormatDuration(f.Min), f.Rule, f.Reason)
	if f.Note != "" {
		s += "; " + f.Note
	}
	return s + ")"
}

// Usual is what history says a command usually takes here. It spots a
// run slower than usual; it never says what is acceptable.
type Usual struct {
	Median  time.Duration `json:"median" jsonschema:"median of the earlier successful runs, in nanoseconds"`
	SlowAt  time.Duration `json:"slow_at" jsonschema:"run time past which a run is slower than usual, in nanoseconds"`
	Runs    int           `json:"runs"`
	Fastest time.Duration `json:"fastest"`
	Slowest time.Duration `json:"slowest"`
}

func (u *Usual) describe() string {
	return fmt.Sprintf("about %s (median of %d successful runs here, %s–%s)", FormatDuration(u.Median), u.Runs, FormatDuration(u.Fastest), FormatDuration(u.Slowest))
}

// impatienceConfig is impatience.yaml, beside pools.yaml.
type impatienceConfig struct {
	Enabled bool
	// FirstLook: a job that ends sooner is never judged, and costs nothing.
	FirstLook time.Duration
	// WasteRatio: a run longer than this many times its floor is nudged.
	WasteRatio float64
	// NoFloorAfter: how long a job with no committed floor runs before cv
	// asks for one.
	NoFloorAfter time.Duration
	// MinHistory successful runs make a usual time, from at most
	// HistoryRuns of the newest within HistoryWindow.
	MinHistory    int
	HistoryRuns   int
	HistoryWindow time.Duration
	// SlowerMargin is the least the slower-than-usual point lies above
	// the median, so a short command is not called slower for seconds.
	SlowerMargin time.Duration
	// LoopRuns runs of one command within LoopWindow, each costing more
	// than LoopIteration, make a loop.
	LoopRuns      int
	LoopWindow    time.Duration
	LoopIteration time.Duration
	// A standing floor is challenged again every RechallengeRuns runs or
	// RechallengeDays, unless cv has measured it: the last ProofRuns
	// successful runs within ProofRatio × the floor with at least
	// ProofBusy of the cores busy.
	RechallengeRuns int
	RechallengeDays time.Duration
	ProofRuns       int
	ProofRatio      float64
	ProofBusy       float64
	// A trend is the newest TrendRuns successful runs taking TrendRatio
	// times, and TrendMargin more than, the first TrendRuns.
	TrendRuns   int
	TrendRatio  float64
	TrendMargin time.Duration
	// Recent runs drift from the committed baseline when their time per
	// unit of work or their total time reaches DriftRatio times the
	// baseline's typical, and DriftMargin more; volume growth of
	// VolumeGrowth times asks whether the new work earns its time.
	DriftRatio   float64
	DriftMargin  time.Duration
	VolumeGrowth float64
	// CheckEvery is how often a running job looks at itself.
	CheckEvery time.Duration
}

const impatienceFileName = "impatience.yaml"

func defaultImpatienceConfig() impatienceConfig {
	return impatienceConfig{
		Enabled:       true,
		FirstLook:     time.Minute,
		WasteRatio:    3,
		NoFloorAfter:  10 * time.Minute,
		MinHistory:    3,
		HistoryRuns:   20,
		HistoryWindow: 60 * 24 * time.Hour,
		SlowerMargin:  2 * time.Minute,
		LoopRuns:      3,
		LoopWindow:    3 * time.Hour,
		LoopIteration: 10 * time.Minute,

		RechallengeRuns: 20,
		RechallengeDays: 7 * 24 * time.Hour,
		ProofRuns:       3,
		ProofRatio:      1.5,
		ProofBusy:       0.75,

		TrendRuns:   5,
		TrendRatio:  3,
		TrendMargin: time.Minute,

		DriftRatio:   1.5,
		DriftMargin:  30 * time.Second,
		VolumeGrowth: 2,

		CheckEvery: 15 * time.Second,
	}
}

// loadImpatienceConfig reads impatience.yaml: `key: value` lines, durations
// in Go syntax (10m, 3h). A missing file gives the defaults; a bad line
// gives the defaults and an error saying which line.
func loadImpatienceConfig() (impatienceConfig, error) {
	cfg := defaultImpatienceConfig()
	pools, err := PoolsFile()
	if err != nil {
		return cfg, err
	}
	path := filepath.Join(filepath.Dir(pools), impatienceFileName)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	read := cfg
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" || line == "---" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		bad := func(want string) error {
			return fmt.Errorf("%s:%d: %s wants %s, got %q; using the defaults", path, n, key, want, value)
		}
		dur := func(dst *time.Duration) error {
			d, err := time.ParseDuration(value)
			if err != nil || d <= 0 {
				return bad("a duration such as 10m")
			}
			*dst = d
			return nil
		}
		count := func(dst *int) error {
			v, err := strconv.Atoi(value)
			if err != nil || v < 1 {
				return bad("a whole number of at least 1")
			}
			*dst = v
			return nil
		}
		switch {
		case !ok:
			err = fmt.Errorf("%s:%d: want `key: value`, got %q; using the defaults", path, n, line)
		case key == "enabled":
			switch value {
			case "true":
				read.Enabled = true
			case "false":
				read.Enabled = false
			default:
				err = bad("true or false")
			}
		case key == "waste_ratio":
			if v, perr := strconv.ParseFloat(value, 64); perr != nil || v <= 1 {
				err = bad("a number above 1")
			} else {
				read.WasteRatio = v
			}
		case key == "first_look":
			err = dur(&read.FirstLook)
		case key == "no_floor_after":
			err = dur(&read.NoFloorAfter)
		case key == "min_history":
			err = count(&read.MinHistory)
		case key == "history_runs":
			err = count(&read.HistoryRuns)
		case key == "history_window":
			err = dur(&read.HistoryWindow)
		case key == "slower_margin":
			err = dur(&read.SlowerMargin)
		case key == "loop_runs":
			err = count(&read.LoopRuns)
		case key == "loop_window":
			err = dur(&read.LoopWindow)
		case key == "loop_iteration":
			err = dur(&read.LoopIteration)
		case key == "check_every":
			err = dur(&read.CheckEvery)
		case key == "trend_runs":
			err = count(&read.TrendRuns)
		case key == "trend_ratio":
			if v, perr := strconv.ParseFloat(value, 64); perr != nil || v <= 1 {
				err = bad("a number above 1")
			} else {
				read.TrendRatio = v
			}
		case key == "trend_margin":
			err = dur(&read.TrendMargin)
		case key == "drift_ratio":
			if v, perr := strconv.ParseFloat(value, 64); perr != nil || v <= 1 {
				err = bad("a number above 1")
			} else {
				read.DriftRatio = v
			}
		case key == "drift_margin":
			err = dur(&read.DriftMargin)
		case key == "rechallenge_runs":
			err = count(&read.RechallengeRuns)
		case key == "rechallenge_days":
			if v, perr := strconv.ParseFloat(value, 64); perr != nil || v <= 0 {
				err = bad("a number of days")
			} else {
				read.RechallengeDays = time.Duration(v * float64(24*time.Hour))
			}
		default:
			err = fmt.Errorf("%s:%d: unknown key %q; using the defaults", path, n, key)
		}
		if err != nil {
			return cfg, err
		}
	}
	return read, sc.Err()
}

// RunUse is what a run used of the machine.
type RunUse struct {
	Wall  time.Duration `json:"wall" jsonschema:"the run's time, in nanoseconds"`
	CPU   time.Duration `json:"cpu" jsonschema:"CPU time used by the job and every process below it, in nanoseconds"`
	Cores int           `json:"cores" jsonschema:"the machine's cores"`
	Load  float64       `json:"load,omitempty" jsonschema:"the machine's one-minute load average when it was measured"`
}

// Busy is the share of the machine's cores the run kept busy.
func (u *RunUse) Busy() float64 {
	if u == nil || u.Wall <= 0 || u.Cores <= 0 {
		return 0
	}
	return float64(u.CPU) / float64(u.Wall) / float64(u.Cores)
}

func (u *RunUse) describe() string {
	load := ""
	if u.Load > float64(u.Cores) {
		load = fmt.Sprintf("; the machine's load was %.0f, so it may also have been starved", u.Load)
	}
	s := fmt.Sprintf("kept %.1f of %d cores busy%s", float64(u.CPU)/float64(u.Wall), u.Cores, load)
	if u.Busy() < 0.25 {
		s += ". A long run with most cores idle points at waiting or serial work"
	}
	return s
}

// JobImpatience is what a job's impatience left on its record.
type JobImpatience struct {
	// Commit is the commit the job's directory was at when it started.
	Commit string `json:"commit,omitempty" jsonschema:"the git commit the job's directory was at when it started"`
	// Volume is the units of work the rule's baseline volume command
	// counted when the job started.
	Volume      int64  `json:"volume,omitempty" jsonschema:"units of work counted when the job started, by its baseline's volume command"`
	VolumeError string `json:"volume_error,omitempty" jsonschema:"why the volume could not be counted"`
	Floor       *Floor `json:"floor,omitempty" jsonschema:"the committed floor the job is measured against"`
	// Proven says how cv's own measurement proves the floor, when it does.
	Proven string  `json:"proven,omitempty" jsonschema:"how cv's measurement of recent runs proves the floor, when it does"`
	Use    *RunUse `json:"use,omitempty" jsonschema:"what the run used of the machine, recorded when it ends"`
	// NoFloor says why the job has none.
	NoFloor   string     `json:"no_floor,omitempty" jsonschema:"why the job has no floor"`
	Usual     *Usual     `json:"usual,omitempty" jsonschema:"what earlier runs took; spots a slower run, never says what is acceptable"`
	Nudges    []JobNudge `json:"nudges,omitempty" jsonschema:"what cv told the job's thread, or could not"`
	FloorRuns []floorRun `json:"floor_runs,omitempty"`
}

// JobNudge is one nudge.
type JobNudge struct {
	Kind      string    `json:"kind" jsonschema:"waste, step, nofloor, slower, floorhigh, review, trend, baseline or loop"`
	At        time.Time `json:"at"`
	Thread    string    `json:"thread,omitempty" jsonschema:"the T3 thread it was sent to"`
	Delivered bool      `json:"delivered"`
	Error     string    `json:"error,omitempty" jsonschema:"why it was not delivered"`
	Text      string    `json:"text"`
	Run       *floorRun `json:"run,omitempty"`
}

// Undelivered reports whether a nudge reached no thread.
func (ji *JobImpatience) Undelivered() bool {
	return ji != nil && slices.ContainsFunc(ji.Nudges, func(n JobNudge) bool { return !n.Delivered })
}

// JobWasteRatio is an ended job's time over its floor, or 0 when it has no
// floor or no end.
func JobWasteRatio(st *JobStatus) float64 {
	if st.Impatience == nil || st.Impatience.Floor == nil || st.Finished.IsZero() {
		return 0
	}
	return float64(st.Finished.Sub(st.Created)) / float64(st.Impatience.Floor.Min)
}

const (
	nudgeWaste     = "waste"
	nudgeStep      = "step"
	nudgeNoFloor   = "nofloor"
	nudgeSlower    = "slower"
	nudgeFloorHigh = "floorhigh"
	nudgeReview    = "review"
	nudgeTrend     = "trend"
	nudgeBaseline  = "baseline"
	nudgeLoop      = "loop"

	impatienceRecord = "impatience.json"
	// A claim is a file in the job directory that anchors the condition:
	// its creation is the one send.
	nudgeClaimPrefix = "nudged-"
)

// usualSuspects is what a nudge offers as places to start looking.
const usualSuspects = "Usual suspects: wall-clock waits (sleeps, timeouts, polling: use a fake clock); " +
	"serial work that could run in parallel, including the less obvious kind (tests run one after another because they share a database can each use their own customer id, tenant or database and run at once); " +
	"rebuilding or re-provisioning from scratch; combinatorial blow-up (a TLC state space: split it into disjoint machines that interact over a few transitions); " +
	"unchanged work re-run instead of cached; the slow full gate used as the inner loop."

const nudgeFooter = "cv has not stopped or slowed anything, and will not repeat this."

// JobNudges returns the nudges job id has recorded so far.
func JobNudges(id string) []JobNudge {
	dir, err := jobDir(id)
	if err != nil {
		return nil
	}
	if ji := readJobImpatience(dir); ji != nil {
		return ji.Nudges
	}
	return nil
}

// readJobImpatience reads a job's record, or nil.
func readJobImpatience(dir string) *JobImpatience {
	var ji JobImpatience
	if readJSONFile(filepath.Join(dir, impatienceRecord), &ji) != nil {
		return nil
	}
	return &ji
}

// committedFloors finds the floor that counts for a rule: the lower of
// the working baseline's and the one at git HEAD. It reads each baseline at
// HEAD once.
type committedFloors struct {
	files map[string]*headFile
}

type headFile struct {
	floors map[string]*Floor
	err    error
}

// effective returns the floor that counts, or nil and why none does.
func (c *committedFloors) effective(f *Floor) (*Floor, string) {
	if c.files == nil {
		c.files = map[string]*headFile{}
	}
	hf := c.files[f.File]
	if hf == nil {
		hf = &headFile{}
		switch b, err := baselineAt(f.File, "HEAD"); {
		case err != nil:
			hf.err = fmt.Errorf("%s at HEAD does not parse: %w", filepath.Base(f.File), err)
		case b == nil:
			hf.err = fmt.Errorf("%s is not in git at HEAD", filepath.Base(f.File))
		default:
			hf.floors = b.floors(f.File)
		}
		c.files[f.File] = hf
	}
	if hf.err != nil {
		return nil, fmt.Sprintf("the floor on `%s` (%s) is not committed: %v; a floor counts once committed", f.Rule, FormatDuration(f.Min), hf.err)
	}
	head := hf.floors[f.Rule]
	if head == nil {
		return nil, fmt.Sprintf("the floor on `%s` (%s) is not committed in %s; a floor counts once committed", f.Rule, FormatDuration(f.Min), filepath.Base(f.File))
	}
	out := *f
	switch {
	case head.Min < f.Min:
		out.Min, out.Reason = head.Min, head.Reason
		out.Note = fmt.Sprintf("the working baseline raises it to %s, which counts once committed", FormatDuration(f.Min))
	case head.Min > f.Min:
		out.Note = fmt.Sprintf("lowered from %s at HEAD", FormatDuration(head.Min))
	}
	return &out, ""
}

// pastRun is one earlier job, as history needs it.
type pastRun struct {
	id       string
	dir      string // the job's directory under JobsHome
	owner    string
	created  time.Time
	finished time.Time
	exitCode int
	attempts int
	ended    bool // done or failed (it wrote a result)
	queued   time.Duration
	record   *JobImpatience
}

func (r *pastRun) took() time.Duration { return r.finished.Sub(r.created) - r.queued }

func (r *pastRun) succeeded() bool {
	return r.ended && r.exitCode == 0 && r.attempts == 1 && r.took() > 0
}

// jobOwner names who started a job, for "the same thread".
func jobOwner(o *JobOrigin) string {
	switch {
	case o == nil:
		return ""
	case o.T3Thread != "":
		return "t3:" + o.T3Thread
	case o.CodexThread != "":
		return "codex:" + o.CodexThread
	case o.ClaudeSession != "":
		return "claude:" + o.ClaudeSession
	}
	return ""
}

// readHistory returns the jobs before job id that ran command in workDir,
// newest first, going back as far as since. A directory not touched since
// then is skipped unread.
func readHistory(home, id, workDir string, command []string, since time.Time) []*pastRun {
	cur, err := strconv.ParseUint(id, 10, 63)
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	var ids []uint64
	for _, e := range entries {
		if n, err := strconv.ParseUint(e.Name(), 10, 63); err == nil && n < cur {
			ids = append(ids, n)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	// Most jobs ran elsewhere: skip them before decoding.
	quotedDir, _ := json.Marshal(workDir)
	var out []*pastRun
	for _, n := range ids {
		dir := filepath.Join(home, strconv.FormatUint(n, 10))
		if info, err := os.Stat(dir); err != nil || info.ModTime().Before(since) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "job.json"))
		if err != nil || !bytes.Contains(raw, quotedDir) {
			continue
		}
		var j Job
		if json.Unmarshal(raw, &j) != nil || j.Dir != workDir {
			continue
		}
		if _, _, cmd := describeArgs(j.Args); !slices.Equal(cmd, command) {
			continue
		}
		if j.Origin == nil {
			j.Origin = jobOriginFromEnv(j.Env)
		}
		r := &pastRun{id: j.ID, dir: dir, owner: jobOwner(j.Origin), created: j.Created, attempts: j.Attempts, record: readJobImpatience(dir)}
		var res jobResult
		if !fileExists(filepath.Join(dir, "cancelled")) && readJSONFile(filepath.Join(dir, "result"), &res) == nil {
			r.ended, r.exitCode, r.finished = true, res.ExitCode, res.Finished
		}
		out = append(out, r)
	}
	return out
}

// queuedFor returns how long each job spent waiting for pool slots or
// capacity: the union of its leases' waits, so parallel waits count once.
// A wait still open runs to now.
func (l *Ledger) queuedFor(ids []string, now time.Time) map[string]time.Duration {
	out := map[string]time.Duration{}
	if len(ids) == 0 {
		return out
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := l.db.Query(`SELECT job_id, queued_at, COALESCE(admitted_at, ''), COALESCE(ended_at, '')
		FROM lease WHERE pool NOT LIKE 'job:%' AND job_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	type span struct{ from, to time.Time }
	spans := map[string][]span{}
	for rows.Next() {
		var id, queued, admitted, ended string
		if rows.Scan(&id, &queued, &admitted, &ended) != nil {
			continue
		}
		from, err := time.Parse(time.RFC3339Nano, queued)
		if err != nil {
			continue
		}
		to := now
		if t, err := time.Parse(time.RFC3339Nano, admitted); err == nil {
			to = t
		} else if t, err := time.Parse(time.RFC3339Nano, ended); err == nil {
			to = t // gave up waiting
		}
		if to.After(from) {
			spans[id] = append(spans[id], span{from, to})
		}
	}
	for id, ss := range spans {
		sort.Slice(ss, func(i, j int) bool { return ss[i].from.Before(ss[j].from) })
		var total time.Duration
		cur := ss[0]
		for _, s := range ss[1:] {
			if s.from.After(cur.to) {
				total += cur.to.Sub(cur.from)
				cur = s
			} else if s.to.After(cur.to) {
				cur.to = s.to
			}
		}
		out[id] = total + cur.to.Sub(cur.from)
	}
	return out
}

// usualTime is what history says the command takes: the median of the
// newest successful single-attempt runs, slower than usual past the top
// of their usual range. It is nil, with the reason, when there are too
// few.
func usualTime(cfg impatienceConfig, runs []*pastRun) (*Usual, string) {
	var took []time.Duration
	for _, r := range runs {
		if r.succeeded() {
			took = append(took, r.took())
			if len(took) == cfg.HistoryRuns {
				break
			}
		}
	}
	if len(took) < cfg.MinHistory {
		return nil, fmt.Sprintf("%d earlier successful run(s) of this command here; cv needs %d to know its usual time", len(took), cfg.MinHistory)
	}
	med := medianDuration(took)
	var dev []time.Duration
	for _, t := range took {
		dev = append(dev, (t - med).Abs())
	}
	// 1.4826 × the median absolute deviation estimates the spread of a
	// normal distribution while ignoring outliers.
	spread := time.Duration(1.4826 * float64(medianDuration(dev)))
	return &Usual{
		Median:  med,
		SlowAt:  med + max(3*spread, med/2, cfg.SlowerMargin),
		Runs:    len(took),
		Fastest: slices.Min(took),
		Slowest: slices.Max(took),
	}, ""
}

func medianDuration(ds []time.Duration) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// loopFinding is a loop: the runs of this burst inside the window, and the
// job whose directory anchors the burst's nudges, one per thread.
type loopFinding struct {
	runs   []*pastRun // within the window, newest first
	others int        // how many of them other threads started
	cost   time.Duration
	costOf string
	anchor *pastRun
	span   time.Duration
}

// findLoop reports a loop when this job is at least the LoopRuns-th run of
// its command within LoopWindow, from any thread, and a run costs more
// than one iteration should. Cancelled runs do not count. The anchor is the
// first run of the burst: runs back from this one while each gap is within
// the window.
func findLoop(cfg impatienceConfig, owner string, created time.Time, runs []*pastRun, usual *Usual) *loopFinding {
	var ended []*pastRun
	for _, r := range runs {
		if r.ended {
			ended = append(ended, r)
		}
	}
	var in []*pastRun
	for _, r := range ended {
		if created.Sub(r.created) <= cfg.LoopWindow {
			in = append(in, r)
		}
	}
	if len(in)+1 < cfg.LoopRuns {
		return nil
	}
	f := &loopFinding{runs: in}
	for _, r := range in {
		if r.owner != owner {
			f.others++
		}
	}
	if usual != nil {
		f.cost, f.costOf = usual.Median, "its usual time, "+usual.describe()
	} else {
		var took []time.Duration
		for _, r := range in {
			took = append(took, r.took())
		}
		f.cost, f.costOf = medianDuration(took), "the median of these runs"
	}
	if f.cost <= cfg.LoopIteration {
		return nil
	}
	f.anchor = in[0]
	prev := created
	for _, r := range ended {
		if prev.Sub(r.created) > cfg.LoopWindow {
			break
		}
		f.anchor, prev = r, r.created
	}
	f.span = created.Sub(in[len(in)-1].created)
	return f
}

// beatenBy returns the earlier successful runs that finished below floor:
// the oldest, which anchors the nudge, and the fastest.
func beatenBy(runs []*pastRun, floor time.Duration) (oldest, fastest *pastRun) {
	for _, r := range runs {
		if r.succeeded() && r.took() < floor {
			oldest = r
			if fastest == nil || r.took() < fastest.took() {
				fastest = r
			}
		}
	}
	return oldest, fastest
}

// jobWatch is a running job watching itself.
type jobWatch struct {
	id, dir string
	job     Job
	start   time.Time // when this attempt's clock starts
	cfg     impatienceConfig

	now  func() time.Time
	send func(cliPath, thread, text string) error
	// queued returns how long the job has waited for slots so far, and
	// whether it is waiting now with nothing running.
	queued func() (time.Duration, bool)
	target func() (cliPath, thread string)

	commits committedFloors // used by the watching goroutine only
	sending sync.WaitGroup  // nudges being sent, and the volume being counted

	mu         sync.Mutex
	looked     bool          // the first look has been taken
	trend      *trendFinding // found at the first look
	hist       *watchHistory // read once, at the first look
	floor      *Floor        // the job's committed floor, from the first look
	goals      []string      // the targets a cvfile job builds; nil for a command
	goalFloors []*Floor      // their floors in the working baseline
	baseline   *BaselineRule // the committed-to-be baseline of a job's one goal
	baseFile   string        // the baseline's path
	steps      map[string]*runningStep
	stepRuns   []floorRun // completed inner recipes with a floor
	record     JobImpatience
	stop       chan struct{}
	// goalsKnown is closed once a cvfile job has declared its goals; a
	// command job (cv -d -- cmd) has none to declare.
	goalsKnown chan struct{}
	declare    sync.Once
}

type runningStep struct {
	started time.Time
	floor   *Floor
}

var (
	watchMu      sync.Mutex
	currentWatch *jobWatch
)

// startJobWatch starts the watch of the detached job in dir and returns the
// function that stops it.
func startJobWatch(id, dir string) func() {
	cfg, cfgErr := loadImpatienceConfig()
	if cfgErr != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\n", cfgErr)
	}
	if !cfg.Enabled {
		return func() {}
	}
	var j Job
	if readJSONFile(filepath.Join(dir, "job.json"), &j) != nil {
		return func() {}
	}
	if j.Origin == nil {
		j.Origin = jobOriginFromEnv(j.Env)
	}
	w := &jobWatch{id: id, dir: dir, job: j, start: j.Created, cfg: cfg, now: time.Now,
		steps: map[string]*runningStep{}, stop: make(chan struct{}), goalsKnown: make(chan struct{})}
	if slices.Contains(j.Args, "--") {
		close(w.goalsKnown)
	}
	if j.Attempts > 1 {
		w.start = time.Now()
	}
	if prev := readJobImpatience(dir); prev != nil {
		w.record = *prev
	}
	// Read from the repository's files before the job's work starts, so a
	// later trend can say which commits a jump came between.
	if w.record.Commit == "" {
		if w.record.Commit = gitHead(j.Dir); w.record.Commit != "" {
			w.save()
		}
	}
	w.send = func(cliPath, thread, text string) error {
		_, err := sendT3Text(cliPath, thread, text)
		return err
	}
	w.queued = func() (time.Duration, bool) {
		l, err := OpenLedger("")
		if err != nil {
			return 0, false
		}
		defer l.Close()
		q := l.queuedFor([]string{id}, w.now())[id]
		leases, _ := l.JobLeases()
		waiting := false
		for _, s := range leases[id] {
			waiting = waiting || s.State == leaseWaiting
		}
		return q, waiting && w.runningSteps() == 0
	}
	w.target = func() (string, string) {
		l, err := OpenLedger("")
		if err != nil {
			return "", ""
		}
		defer l.Close()
		return l.jobT3Target(id)
	}
	watchMu.Lock()
	currentWatch = w
	watchMu.Unlock()
	go w.run()
	return w.finish
}

// nudgeSendGrace bounds how long a job's end waits for a nudge it is
// sending or a volume it is counting.
const nudgeSendGrace = 5 * time.Second

// finish stops the watch and records what the run used of the machine.
// Every process the job started has been reaped by now, so the job's own
// CPU reading counts them all. A fast run with a floor still records
// timing so it can resolve a reported gap.
func (w *jobWatch) finish() {
	finished := w.now()
	close(w.stop)
	sent := make(chan struct{})
	go func() { w.sending.Wait(); close(sent) }()
	select {
	case <-sent:
	case <-time.After(nudgeSendGrace):
	}
	w.mu.Lock()
	looked, raw, root, steps := w.looked, w.singleGoalFloor(), "", slices.Clone(w.stepRuns)
	if raw != nil {
		root = w.goals[0]
	}
	w.mu.Unlock()
	if !looked && raw == nil && len(steps) == 0 {
		return
	}

	// A fast run can resolve a gap even if it ended before the first look.
	// Use a local cache because the watcher may still be sending a nudge.
	var commits committedFloors
	var runs []floorRun
	for _, run := range steps {
		if floor, _ := commits.effective(&run.Floor); floor != nil {
			runs = append(runs, w.floorRun(run.Target, true, run.Actual, floor))
		}
	}
	if raw != nil {
		if floor, _ := commits.effective(raw); floor != nil {
			queued, _ := w.queued()
			run := w.floorRun(root, false, finished.Sub(w.start)-queued, floor)
			runs = append(runs, run)
		}
	}
	var use *RunUse
	if looked {
		use = w.use(0)
	}
	w.mu.Lock()
	w.record.FloorRuns = runs
	if looked {
		w.record.Use = use
	}
	w.mu.Unlock()
	w.save()
}

// singleGoalFloor returns the rule behind a job's own floor. Hold w.mu.
func (w *jobWatch) singleGoalFloor() *Floor {
	if len(w.goalFloors) == 1 {
		return w.goalFloors[0]
	}
	return nil
}

// use measures what the run has used of the machine so far, not counting
// queued time; nil when this platform cannot say.
func (w *jobWatch) use(queued time.Duration) *RunUse {
	cpu, err := treeCPU(os.Getpid())
	wall := w.now().Sub(w.start) - queued
	if err != nil || wall <= 0 {
		return nil
	}
	u := &RunUse{Wall: wall, CPU: cpu, Cores: runtime.NumCPU()}
	u.Load, _ = loadAverage()
	return u
}

// jobT3Target returns the T3 thread a job's end-of-job notice goes to.
func (l *Ledger) jobT3Target(jobID string) (cliPath, thread string) {
	_ = l.db.QueryRow(`SELECT cli_path, target FROM job_notify WHERE job_id = ? AND kind = ?`, jobID, NotifyT3).Scan(&cliPath, &thread)
	return cliPath, thread
}

// DeclareJobGoals records the targets a cvfile job builds and the cvfile's
// baseline b, at path. Their steps are the job itself, so they are judged
// as the job, and their floors together are the job's. A job building one
// rule with a volume in the baseline counts its units of work now.
func DeclareJobGoals(g *Graph, goals []string, b *Baseline, path string) {
	watchMu.Lock()
	w := currentWatch
	watchMu.Unlock()
	if w == nil {
		return
	}
	floors := make([]*Floor, len(goals))
	for i, t := range goals {
		if r, err := g.Resolve(t); err == nil {
			floors[i] = r.floor
		}
	}
	defer w.declare.Do(func() { close(w.goalsKnown) })
	w.mu.Lock()
	w.goals, w.goalFloors = slices.Clone(goals), floors
	if len(goals) == 1 {
		w.baseline, w.baseFile = b.rule(goals[0]), path
	}
	spec := (*VolumeSpec)(nil)
	if w.baseline != nil {
		spec = w.baseline.Volume
	}
	w.mu.Unlock()
	if spec != nil {
		w.sending.Add(1)
		go func() {
			defer w.sending.Done()
			n, err := countVolume(w.job.Dir, spec.Command)
			w.mu.Lock()
			if err != nil {
				w.record.VolumeError = err.Error()
			} else {
				w.record.Volume = n
			}
			w.mu.Unlock()
			w.save()
		}()
	}
}

// trackJobStep records that the recipe for target has started, and returns
// the function that records its end.
func trackJobStep(target string, floor *Floor) func() {
	watchMu.Lock()
	w := currentWatch
	watchMu.Unlock()
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	step := &runningStep{started: w.now(), floor: floor}
	w.steps[target] = step
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		if floor != nil && !slices.Contains(w.goals, target) {
			w.stepRuns = append(w.stepRuns, w.floorRun(target, true, w.now().Sub(step.started), floor))
		}
		delete(w.steps, target)
		w.mu.Unlock()
	}
}

func (w *jobWatch) runningSteps() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.steps)
}

func (w *jobWatch) run() {
	wait := func(d time.Duration) bool {
		select {
		case <-w.stop:
			return false
		case <-time.After(d):
			return true
		}
	}
	// A cvfile job is judged against its goals, which its cv declares once
	// it has read the cvfile: on a loaded machine that can take a while.
	select {
	case <-w.goalsKnown:
	case <-w.stop:
		return
	}
	// A job with a floor is first looked at once it reaches its floor, if
	// that comes before FirstLook: a short step can waste as much, in
	// proportion, as a long one.
	for w.now().Sub(w.start) < min(w.cfg.FirstLook, w.rawFloor()) {
		if !wait(min(time.Second, w.cfg.CheckEvery)) {
			return
		}
	}
	w.firstLook()
	for {
		w.check()
		if !wait(w.cfg.CheckEvery) {
			return
		}
	}
}

// rawFloor is the sum of the job's goals' floors as written, before they
// are checked against git, or FirstLook when a goal has none.
func (w *jobWatch) rawFloor() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.goalFloors) == 0 {
		return w.cfg.FirstLook
	}
	var sum time.Duration
	for _, f := range w.goalFloors {
		if f == nil {
			return w.cfg.FirstLook
		}
		sum += f.Min
	}
	return sum
}

// watchHistory is history and what it settles, read once.
type watchHistory struct {
	runs  []*pastRun
	usual *Usual
	why   string // why there is no usual time
}

func (w *jobWatch) readHistory() *watchHistory {
	home := filepath.Dir(w.dir)
	_, _, cmd := describeArgs(w.job.Args)
	runs := readHistory(home, w.id, w.job.Dir, cmd, w.now().Add(-max(w.cfg.HistoryWindow, w.cfg.LoopWindow)))
	if len(runs) > 0 {
		if l, err := OpenLedger(""); err == nil {
			ids := make([]string, len(runs))
			for i, r := range runs {
				ids[i] = r.id
			}
			q := l.queuedFor(ids, w.now())
			l.Close()
			for _, r := range runs {
				r.queued = q[r.id]
			}
		}
	}
	h := &watchHistory{runs: runs}
	h.usual, h.why = usualTime(w.cfg, runs)
	return h
}

// jobFloor is the job's committed floor: the sum of its goals' floors when
// each has one that counts, else nil and why.
func (w *jobWatch) jobFloor() (*Floor, string) {
	w.mu.Lock()
	goals, floors := w.goals, w.goalFloors
	w.mu.Unlock()
	if goals == nil {
		return nil, "a command has no floor; run it as a cvfile rule with a floor in the cvfile's baseline"
	}
	sum := &Floor{}
	var reasons, rules, notes []string
	for i, f := range floors {
		if f == nil {
			return nil, fmt.Sprintf("no floor is declared on `%s`", goals[i])
		}
		eff, why := w.commits.effective(f)
		if eff == nil {
			return nil, why
		}
		sum.Min += eff.Min
		reasons, rules = append(reasons, eff.Reason), append(rules, eff.Rule)
		if eff.Note != "" {
			notes = append(notes, eff.Note)
		}
		sum.File = eff.File
	}
	sum.Reason, sum.Rule, sum.Note = strings.Join(reasons, "; "), strings.Join(rules, ", "), strings.Join(notes, "; ")
	return sum, ""
}

func (w *jobWatch) firstLook() {
	h := w.readHistory()
	floor, why := w.jobFloor()
	w.mu.Lock()
	w.looked, w.hist, w.floor = true, h, floor
	w.record.Floor, w.record.Usual, w.record.NoFloor = floor, h.usual, why
	w.mu.Unlock()
	w.save()

	owner := jobOwner(w.job.Origin)
	if f := findLoop(w.cfg, owner, w.job.Created, h.runs, h.usual); f != nil {
		w.nudge(nudgeLoop+"-"+shortHash(owner), f.anchor.dir, w.loopText(f), nil)
	}
	w.mu.Lock()
	base, baseFile, volume := w.baseline, w.baseFile, w.record.Volume
	w.mu.Unlock()
	if d := driftFrom(w.cfg, base, baseFile, h.runs, volume); d != nil {
		anchor := w.dir
		if len(h.runs) > 0 {
			anchor = h.runs[len(h.runs)-1].dir
		}
		w.nudge(fmt.Sprintf("%s-%s-%d", nudgeBaseline, shortHash(owner+"\x00"+d.base.Time+"\x00"+d.base.At), d.level(w.cfg)), anchor, w.baselineText(d), nil)
	}
	if t := findTrend(w.cfg, h.runs); t != nil {
		w.mu.Lock()
		w.trend = t
		w.mu.Unlock()
		w.nudge(fmt.Sprintf("%s-%s-%d", nudgeTrend, shortHash(owner), t.level(w.cfg)), t.anchor.dir, w.trendText(t, floor), nil)
	}
	if floor != nil {
		if oldest, fastest := beatenBy(h.runs, floor.Min); oldest != nil {
			w.nudge(nudgeFloorHigh+"-"+shortHash(owner+"\x00"+floor.Min.String()), oldest.dir, w.floorHighText(floor, fastest), nil)
		} else if r := w.reviewFloor(floor, h.runs); r != nil {
			w.nudge(fmt.Sprintf("%s-%s-%d", nudgeReview, shortHash(floor.Rule+"\x00"+floor.Min.String()), r.cycle), r.anchor.dir, w.reviewText(floor, r), nil)
		}
	}
}

// floorReview is a standing floor due to be challenged again.
type floorReview struct {
	runs   int           // runs of the command since the floor took this value
	since  time.Duration // how long ago the first of them started
	cycle  int           // which challenge this is: one per period
	anchor *pastRun      // the first run measured against this floor
	ratio  float64       // median time over the floor, of the runs cv has
	use    *RunUse       // the newest run's use, if recorded
}

// reviewFloor says whether floor is due to be challenged again: it has
// been the floor for RechallengeRuns runs or RechallengeDays, and cv's own
// measurement does not prove it. Proof is the last ProofRuns successful
// runs each within ProofRatio × the floor with ProofBusy of the cores busy;
// it is recorded on the job.
func (w *jobWatch) reviewFloor(floor *Floor, runs []*pastRun) *floorReview {
	var streak []*pastRun // newest first
	for _, r := range runs {
		if r.record != nil && r.record.Floor != nil && r.record.Floor.Rule == floor.Rule && r.record.Floor.Min != floor.Min {
			break
		}
		streak = append(streak, r)
	}
	for len(streak) > 0 {
		r := streak[len(streak)-1]
		if r.record != nil && r.record.Floor != nil && r.record.Floor.Min == floor.Min {
			break
		}
		streak = streak[:len(streak)-1] // before the floor was first seen
	}
	if len(streak) == 0 {
		return nil
	}
	var proof []string
	var ratios []time.Duration
	for _, r := range streak {
		if r.succeeded() {
			ratios = append(ratios, time.Duration(float64(r.took())/float64(floor.Min)*1000))
		}
	}
	for _, r := range streak {
		if !r.succeeded() {
			continue
		}
		if r.record == nil || r.record.Use == nil || float64(r.took()) > w.cfg.ProofRatio*float64(floor.Min) || r.record.Use.Busy() < w.cfg.ProofBusy {
			proof = nil
			break
		}
		proof = append(proof, fmt.Sprintf("job %s at %s, %.0f%% of cores busy", r.id, times(float64(r.took())/float64(floor.Min)), 100*r.record.Use.Busy()))
		if len(proof) == w.cfg.ProofRuns {
			break
		}
	}
	if len(proof) >= w.cfg.ProofRuns {
		w.mu.Lock()
		w.record.Proven = "the last runs sit at the floor with the cores busy: " + strings.Join(proof, "; ")
		w.mu.Unlock()
		w.save()
		return nil
	}
	first := streak[len(streak)-1]
	rv := &floorReview{runs: len(streak) + 1, since: w.now().Sub(first.created), anchor: first}
	rv.cycle = max(rv.runs/w.cfg.RechallengeRuns, int(rv.since/w.cfg.RechallengeDays))
	if rv.cycle < 1 {
		return nil
	}
	if len(ratios) > 0 {
		rv.ratio = float64(medianDuration(ratios)) / 1000
	}
	for _, r := range streak {
		if r.record != nil && r.record.Use != nil {
			rv.use = r.record.Use
			break
		}
	}
	return rv
}

func (w *jobWatch) check() {
	now := w.now()
	ratio := w.cfg.WasteRatio
	w.mu.Lock()
	floor := w.floor
	var root string
	if w.singleGoalFloor() != nil {
		root = w.goals[0]
	}
	var usual *Usual
	if w.hist != nil {
		usual = w.hist.usual
	}
	type stepRun struct {
		target string
		ran    time.Duration
		floor  *Floor
	}
	var stepped []stepRun
	for t, s := range w.steps {
		if s.floor != nil && !slices.Contains(w.goals, t) {
			stepped = append(stepped, stepRun{t, now.Sub(s.started), s.floor})
		}
	}
	w.mu.Unlock()

	for _, s := range stepped {
		condition := nudgeStep + "-" + shortHash(s.target)
		if w.claimed(w.dir, condition) {
			continue
		}
		if eff, _ := w.commits.effective(s.floor); eff != nil && s.ran > time.Duration(float64(eff.Min)*ratio) {
			run := w.floorRun(s.target, true, s.ran, eff)
			w.nudge(condition, w.dir, w.stepText(s.target, s.ran, eff, w.use(0)), &run)
		}
	}

	elapsed := now.Sub(w.start)
	wasteAt := time.Duration(0)
	if floor != nil {
		wasteAt = time.Duration(float64(floor.Min) * ratio)
	}
	dueWaste := floor != nil && elapsed > wasteAt && !w.claimed(w.dir, nudgeWaste)
	dueSlower := usual != nil && elapsed > usual.SlowAt && !w.claimed(w.dir, nudgeSlower) && !w.claimed(w.dir, nudgeWaste)
	noFloorAnchor := w.noFloorAnchor()
	dueNoFloor := floor == nil && elapsed > w.cfg.NoFloorAfter && !w.claimed(noFloorAnchor, nudgeNoFloor)
	if !dueWaste && !dueSlower && !dueNoFloor {
		return
	}
	// Time spent queued for a slot is not the job taking long.
	queued, waiting := w.queued()
	if waiting {
		return
	}
	ran := elapsed - queued
	use := w.use(queued)
	if dueWaste && ran > wasteAt {
		var run *floorRun
		if root != "" {
			r := w.floorRun(root, false, ran, floor)
			run = &r
		}
		w.nudge(nudgeWaste, w.dir, w.wasteText(ran, queued, floor, usual, use), run)
	} else if dueSlower && ran > usual.SlowAt {
		w.nudge(nudgeSlower, w.dir, w.slowerText(ran, floor, usual, use), nil)
	}
	if dueNoFloor && ran > w.cfg.NoFloorAfter {
		w.nudge(nudgeNoFloor, noFloorAnchor, w.noFloorText(ran, usual, use), nil)
	}
}

// noFloorAnchor is where the missing-floor nudge is claimed: it is asked
// once per command, directory and thread, so it is anchored on the oldest
// such run cv still has, or this job when there is none.
func (w *jobWatch) noFloorAnchor() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	anchor := w.dir
	if w.hist != nil {
		owner := jobOwner(w.job.Origin)
		for _, r := range w.hist.runs {
			if r.owner == owner {
				anchor = r.dir
			}
		}
	}
	return anchor
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

func (w *jobWatch) claimed(anchorDir, condition string) bool {
	return fileExists(filepath.Join(anchorDir, nudgeClaimPrefix+condition))
}

// nudge sends text once for condition, anchored in anchorDir, and records
// it on the job. A condition is a kind, then an optional "-" and what
// tells one instance from another.
func (w *jobWatch) nudge(condition, anchorDir, text string, run *floorRun) {
	f, err := os.OpenFile(filepath.Join(anchorDir, nudgeClaimPrefix+condition), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return // claimed already, or the anchor is gone
	}
	fmt.Fprintf(f, "job %s\n", w.id)
	f.Close()

	w.sending.Add(1)
	defer w.sending.Done()
	kind, _, _ := strings.Cut(condition, "-")
	if run != nil {
		text += fmt.Sprintf("\nInvestigated and found no cause? Run cv -no-cause %s -note \"what you checked\" (add the target as an argument if several were nudged).", w.id)
	}
	n := JobNudge{Kind: kind, At: w.now(), Text: text, Run: run}
	cliPath, thread := w.target()
	switch {
	case thread == "":
		n.Error = "no T3 thread to tell: the job was started outside T3 Code, or with -no-notify or -webhook"
	case cliPath == "":
		n.Thread, n.Error = thread, "no t3 command recorded for the thread"
	default:
		n.Thread = thread
		if err := w.send(cliPath, thread, text); err != nil {
			n.Error = err.Error()
		} else {
			n.Delivered = true
		}
	}
	w.mu.Lock()
	w.record.Nudges = append(w.record.Nudges, n)
	w.mu.Unlock()
	w.save()
}

func (w *jobWatch) save() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = writeJSONFile(filepath.Join(w.dir, impatienceRecord), &w.record)
}

func (w *jobWatch) what() string {
	_, _, cmd := describeArgs(w.job.Args)
	run := strings.Join(cmd, " ")
	if !slices.Contains(w.job.Args, "--") {
		run = "cv " + run
	}
	return fmt.Sprintf("`%s` in %s", run, w.job.Dir)
}

func (w *jobWatch) nowRunning() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.steps) == 0 {
		return ""
	}
	now := w.now()
	var parts []string
	for t, s := range w.steps {
		parts = append(parts, fmt.Sprintf("`%s` (%s)", t, FormatDuration(now.Sub(s.started))))
	}
	sort.Strings(parts)
	return " Now running: " + strings.Join(parts, ", ") + "."
}

// useSentence says how much of the machine a run kept busy, or nothing
// when cv could not measure it.
func useSentence(subject string, u *RunUse) string {
	if u == nil {
		return ""
	}
	return fmt.Sprintf(" %s %s.", subject, u.describe())
}

func times(ratio float64) string {
	if ratio >= 10 {
		return fmt.Sprintf("%.0f×", ratio)
	}
	return fmt.Sprintf("%.1f×", ratio)
}

func (w *jobWatch) wasteText(ran, queued time.Duration, floor *Floor, usual *Usual, use *RunUse) string {
	q := ""
	if queued >= time.Minute {
		q = fmt.Sprintf(", not counting %s queued for a slot", FormatDuration(queued))
	}
	predictable := ""
	if usual != nil {
		predictable = fmt.Sprintf(" It usually takes %s, %s its floor: predictable is not fast.", usual.describe(), times(float64(usual.Median)/float64(floor.Min)))
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s%s, %s %s. Something doesn't feel right.%s%s%s\n"+
		"Find where the time goes before running it again. %s\n%s",
		w.id, w.what(), FormatDuration(ran), q, times(float64(ran)/float64(floor.Min)), floor.describe(), useSentence("So far it has", use), predictable, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) slowerText(ran time.Duration, floor *Floor, usual *Usual, use *RunUse) string {
	standard := " Its usual is no standard either: no floor is committed, so nothing says even that is acceptable."
	if floor != nil {
		standard = fmt.Sprintf(" Its usual is no standard either: it is %s %s.", times(float64(usual.Median)/float64(floor.Min)), floor.describe())
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s, slower than its usual %s.%s Something doesn't feel right.%s%s\n"+
		"Find the cause before running it again. %s\n%s",
		w.id, w.what(), FormatDuration(ran), usual.describe(), standard, useSentence("So far it has", use), w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) noFloorText(ran time.Duration, usual *Usual, use *RunUse) string {
	w.mu.Lock()
	why := w.record.NoFloor
	w.mu.Unlock()
	past := ""
	if usual != nil {
		past = fmt.Sprintf(" It has usually taken %s; that only says it has been slow, not how fast it could be.", usual.describe())
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s with no floor to measure it against (%s), so nobody can tell how much of that is waste.%s%s%s\n"+
		"What is the least this work needs: the data it moves, the CPU work, the states it explores, the waits it makes on purpose, laid out across %d cores (the critical path, not the sum of the steps)? "+
		"Declare it for the rule in the cvfile's baseline, <cvfile>.baseline.json (`\"floor\": \"30s\", \"reason\": \"why\"`), and commit it. A floor is not a forecast of this run. If it could take far less, find the cause. %s\n%s",
		w.id, w.what(), FormatDuration(ran), why, useSentence("So far it has", use), past, w.nowRunning(), runtime.NumCPU(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) floorHighText(floor *Floor, fastest *pastRun) string {
	return fmt.Sprintf("cv: job %s (%s) is measured against %s, but job %s ran the same command here in %s. "+
		"A floor a run beats is not a floor. Lower it in the baseline to the least the work needs, with the reason, and commit it.\n%s",
		w.id, w.what(), floor.describe(), fastest.id, FormatDuration(fastest.took()), nudgeFooter)
}

func (w *jobWatch) loopText(f *loopFinding) string {
	var ts []string
	for i := len(f.runs) - 1; i >= 0; i-- {
		r := f.runs[i]
		outcome := "ok"
		if r.exitCode != 0 {
			outcome = "failed"
		}
		ts = append(ts, fmt.Sprintf("%s %s", FormatDuration(r.took()), outcome))
	}
	who := ""
	if f.others > 0 {
		who = fmt.Sprintf("; %d of them from other threads", f.others)
	}
	floor := ""
	w.mu.Lock()
	if w.floor != nil {
		floor = fmt.Sprintf(" That is %s %s.", times(float64(f.cost)/float64(w.floor.Min)), w.floor.describe())
	}
	w.mu.Unlock()
	for _, r := range f.runs {
		if r.record != nil && r.record.Use != nil {
			floor += useSentence(fmt.Sprintf("Job %s", r.id), r.record.Use)
			break
		}
	}
	return fmt.Sprintf("cv: job %s is run %d of %s in %s (earlier: %s%s). Each run costs about %s (%s), "+
		"but one turn of a fix-and-check loop should cost about %s.%s Something doesn't feel right.\n"+
		"Find what makes each turn slow before running it again. %s Put a fast check that catches this fault first, and run the full gate once, at the end.\n%s",
		w.id, len(f.runs)+1, w.what(), FormatDuration(f.span), strings.Join(ts, ", "), who, FormatDuration(f.cost), f.costOf,
		FormatDuration(w.cfg.LoopIteration), floor, usualSuspects, nudgeFooter)
}

func (w *jobWatch) stepText(target string, ran time.Duration, floor *Floor, use *RunUse) string {
	return fmt.Sprintf("cv: job %s (%s): step `%s` has run %s, %s %s. Something doesn't feel right.%s\n"+
		"Find where the time goes before running it again. %s\n%s",
		w.id, w.what(), target, FormatDuration(ran), times(float64(ran)/float64(floor.Min)), floor.describe(), useSentence("So far the job has", use), usualSuspects, nudgeFooter)
}

func (w *jobWatch) reviewText(floor *Floor, r *floorReview) string {
	ran := ""
	if r.ratio > 0 {
		ran = fmt.Sprintf(", and its runs take %s it", times(r.ratio))
	}
	w.mu.Lock()
	if t := w.trend; t != nil {
		ran += fmt.Sprintf("; it was ~%s in its first runs and is ~%s now, and a step that was once fast is strong evidence its floor can come down",
			FormatDuration(t.early), FormatDuration(t.recent))
	}
	w.mu.Unlock()
	return fmt.Sprintf("cv: job %s (%s): %s has stood for %d runs over %s%s.%s I think it can come down. "+
		"Can the work itself shrink: split a model into disjoint machines, give each test its own data so they run at once, cache what has not changed? "+
		"Lower the floor and commit it, or let a measurement prove it: cv accepts a floor once %d runs in a row sit within %s it with %.0f%% of the cores busy.\n%s",
		w.id, w.what(), floor.describe(), r.runs, FormatDuration(r.since), ran, useSentence("The last measured run", r.use),
		w.cfg.ProofRuns, times(w.cfg.ProofRatio), 100*w.cfg.ProofBusy, nudgeFooter)
}

// FormatDuration writes a duration the way a person says it: 45s, 7m30s,
// 12m, 1h05m.
func FormatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
	}
	if d < 10*time.Minute {
		d = d.Round(time.Second)
		if s := d % time.Minute; s != 0 {
			return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int(s/time.Second))
		}
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	d = d.Round(time.Minute)
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
}
