// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Impatience (🎯T43): a detached job that takes far longer than its work
// needs, or a long job used as the inner loop of a fix, tells the agent that
// started it while it is still running, so the agent looks for the cause
// instead of climbing a slow hill without noticing the time.
//
// What a run is measured against is a floor, never a forecast. A floor,
// `[floor: 30s "why"]` on a cvfile rule, is the least the work needs: the
// data it moves, the CPU work, the states it explores, the waits it makes
// on purpose. A nudge reports the waste ratio, the run's time over its
// floor, so a step that reliably runs at 40× its floor is nudged however
// predictable it is. Checking a run against its owner's prediction would
// only test the prediction.
//
// The agent whose run is measured cannot move its own floor to quiet a
// nudge. A floor counts only as committed: cv uses the lower of the working
// cvfile's floor and the one at git HEAD, so a floor moves down freely and
// up only by a deliberate commit, visible as a diff with its reason. There
// is no command-line floor. A floor that earlier runs beat is not a floor,
// and cv says so.
//
// History never says what is acceptable. It only spots a run slower than
// its own usual, and a nudge about that still says the usual is no
// standard.
//
// Six conditions nudge, each once:
//
//   - waste: the job has run more than waste_ratio × its floor;
//   - step: an inner cvfile step has run more than waste_ratio × its floor;
//   - nofloor: the job has run long with no committed floor (once per
//     command, directory and thread);
//   - slower: the job has run past the top of its usual range;
//   - floorhigh: earlier runs of the command finished below its floor;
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
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Floor is the least a step needs, declared on its cvfile rule with why.
type Floor struct {
	Min    time.Duration `json:"min" jsonschema:"the least the work needs, in nanoseconds"`
	Reason string        `json:"reason" jsonschema:"why the work needs that long: data moved, CPU work, states, deliberate waits"`
	Rule   string        `json:"rule" jsonschema:"the rule it is declared on, as written"`
	File   string        `json:"file,omitempty" jsonschema:"the cvfile it is declared in"`
	// Note says how the floor that counts differs from the working
	// cvfile's.
	Note     string `json:"note,omitempty" jsonschema:"how the committed floor differs from the working cvfile's"`
	Embedded bool   `json:"-"` // declared in cv's own standard library
}

// ParseFloor reads `<duration> "<reason>"`, the value of [floor:]. The
// reason is required: a floor is an argument about the work, and whoever
// reviews it needs the argument.
func ParseFloor(value string) (*Floor, error) {
	value = strings.TrimSpace(value)
	durText, reason, _ := strings.Cut(value, " ")
	d, err := time.ParseDuration(durText)
	if err != nil || d <= 0 {
		return nil, fmt.Errorf("want the least the work needs and why, such as 30s \"replays 3 fixtures, no network\"")
	}
	reason = unquote(strings.TrimSpace(reason))
	if reason == "" {
		return nil, fmt.Errorf("needs a reason after the duration: %s \"what makes the work need this long\"", durText)
	}
	return &Floor{Min: d, Reason: reason}, nil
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
		HistoryWindow: 14 * 24 * time.Hour,
		SlowerMargin:  2 * time.Minute,
		LoopRuns:      3,
		LoopWindow:    3 * time.Hour,
		LoopIteration: 10 * time.Minute,
		CheckEvery:    15 * time.Second,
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
		default:
			err = fmt.Errorf("%s:%d: unknown key %q; using the defaults", path, n, key)
		}
		if err != nil {
			return cfg, err
		}
	}
	return read, sc.Err()
}

// JobImpatience is what a job's impatience left on its record.
type JobImpatience struct {
	Floor *Floor `json:"floor,omitempty" jsonschema:"the committed floor the job is measured against"`
	// NoFloor says why the job has none.
	NoFloor string     `json:"no_floor,omitempty" jsonschema:"why the job has no floor"`
	Usual   *Usual     `json:"usual,omitempty" jsonschema:"what earlier runs took; spots a slower run, never says what is acceptable"`
	Nudges  []JobNudge `json:"nudges,omitempty" jsonschema:"what cv told the job's thread, or could not"`
}

// JobNudge is one nudge.
type JobNudge struct {
	Kind      string    `json:"kind" jsonschema:"waste, step, nofloor, slower, floorhigh or loop"`
	At        time.Time `json:"at"`
	Thread    string    `json:"thread,omitempty" jsonschema:"the T3 thread it was sent to"`
	Delivered bool      `json:"delivered"`
	Error     string    `json:"error,omitempty" jsonschema:"why it was not delivered"`
	Text      string    `json:"text"`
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
	nudgeLoop      = "loop"

	impatienceRecord = "impatience.json"
	// A claim is a file in the job directory that anchors the condition:
	// its creation is the one send.
	nudgeClaimPrefix = "nudged-"
)

// usualSuspects is what a nudge offers as places to start looking.
const usualSuspects = "Usual suspects: wall-clock waits (sleeps, timeouts, polling: use a fake clock); serial work that could run in parallel; " +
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
// the working cvfile's and the one at git HEAD. It reads each file at HEAD
// once.
type committedFloors struct {
	files map[string]*headFile
}

type headFile struct {
	floors map[string]string // rule as written → [floor:] value
	err    error
}

// effective returns the floor that counts, or nil and why none does.
func (c *committedFloors) effective(f *Floor) (*Floor, string) {
	if f.Embedded {
		return f, ""
	}
	if f.File == "" {
		return nil, fmt.Sprintf("the floor on `%s` cannot be checked against git: its cvfile is unknown", f.Rule)
	}
	if c.files == nil {
		c.files = map[string]*headFile{}
	}
	hf := c.files[f.File]
	if hf == nil {
		hf = readHeadFloors(f.File)
		c.files[f.File] = hf
	}
	if hf.err != nil {
		return nil, fmt.Sprintf("the floor on `%s` (%s) is not committed: %v; a floor counts once committed", f.Rule, FormatDuration(f.Min), hf.err)
	}
	raw, ok := hf.floors[f.Rule]
	if !ok {
		return nil, fmt.Sprintf("the floor on `%s` (%s) is not committed in %s; a floor counts once committed", f.Rule, FormatDuration(f.Min), filepath.Base(f.File))
	}
	head, err := ParseFloor(raw)
	if err != nil {
		return nil, fmt.Sprintf("the committed floor on `%s` does not parse: %v", f.Rule, err)
	}
	out := *f
	switch {
	case head.Min < f.Min:
		out.Min, out.Reason = head.Min, head.Reason
		out.Note = fmt.Sprintf("the working cvfile raises it to %s, which counts once committed", FormatDuration(f.Min))
	case head.Min > f.Min:
		out.Note = fmt.Sprintf("lowered from %s at HEAD", FormatDuration(head.Min))
	}
	return &out, ""
}

// readHeadFloors reads the [floor:] values in path as committed at HEAD.
func readHeadFloors(path string) *headFile {
	out, err := exec.Command("git", "-C", filepath.Dir(path), "show", "HEAD:./"+filepath.Base(path)).Output()
	if err != nil {
		return &headFile{err: fmt.Errorf("%s is not in git at HEAD", filepath.Base(path))}
	}
	ast, err := Parse(bytes.NewReader(out))
	if err != nil {
		return &headFile{err: fmt.Errorf("%s at HEAD does not parse: %w", filepath.Base(path), err)}
	}
	hf := &headFile{floors: map[string]string{}}
	var walk func([]Node)
	walk = func(nodes []Node) {
		for _, n := range nodes {
			switch n := n.(type) {
			case Rule:
				if n.Floor != "" {
					hf.floors[strings.Join(n.Targets, " ")] = n.Floor
				}
			case Conditional:
				for _, b := range n.Branches {
					walk(b.Body)
				}
			case Loop:
				walk(n.Body)
			}
		}
	}
	walk(ast.Stmts)
	return hf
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
		r := &pastRun{id: j.ID, dir: dir, owner: jobOwner(j.Origin), created: j.Created, attempts: j.Attempts}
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

	mu         sync.Mutex
	hist       *watchHistory // read once, at the first look
	floor      *Floor        // the job's committed floor, from the first look
	goals      []string      // the targets a cvfile job builds; nil for a command
	goalFloors []*Floor      // their floors in the working cvfile
	steps      map[string]*runningStep
	record     JobImpatience
	stop       chan struct{}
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
		steps: map[string]*runningStep{}, stop: make(chan struct{})}
	if j.Attempts > 1 {
		w.start = time.Now()
	}
	if prev := readJobImpatience(dir); prev != nil {
		w.record = *prev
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
	// The job's end does not wait for a nudge being sent.
	return func() { close(w.stop) }
}

// jobT3Target returns the T3 thread a job's end-of-job notice goes to.
func (l *Ledger) jobT3Target(jobID string) (cliPath, thread string) {
	_ = l.db.QueryRow(`SELECT cli_path, target FROM job_notify WHERE job_id = ? AND kind = ?`, jobID, NotifyT3).Scan(&cliPath, &thread)
	return cliPath, thread
}

// DeclareJobGoals records the targets a cvfile job builds. Their steps are
// the job itself, so they are judged as the job, and their floors together
// are the job's.
func DeclareJobGoals(g *Graph, goals []string) {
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
	w.mu.Lock()
	w.goals, w.goalFloors = slices.Clone(goals), floors
	w.mu.Unlock()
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
	w.steps[target] = &runningStep{started: w.now(), floor: floor}
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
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
	if !wait(w.cfg.FirstLook - w.now().Sub(w.start)) {
		return
	}
	w.firstLook()
	for {
		w.check()
		if !wait(w.cfg.CheckEvery) {
			return
		}
	}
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
		return nil, "a command has no floor; run it from a cvfile rule with a committed [floor:]"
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
	w.hist, w.floor = h, floor
	w.record.Floor, w.record.Usual, w.record.NoFloor = floor, h.usual, why
	w.mu.Unlock()
	w.save()

	owner := jobOwner(w.job.Origin)
	if f := findLoop(w.cfg, owner, w.job.Created, h.runs, h.usual); f != nil {
		w.nudge(nudgeLoop+"-"+shortHash(owner), f.anchor.dir, w.loopText(f))
	}
	if floor != nil {
		if oldest, fastest := beatenBy(h.runs, floor.Min); oldest != nil {
			w.nudge(nudgeFloorHigh+"-"+shortHash(owner+"\x00"+floor.Min.String()), oldest.dir, w.floorHighText(floor, fastest))
		}
	}
}

func (w *jobWatch) check() {
	now := w.now()
	ratio := w.cfg.WasteRatio
	w.mu.Lock()
	floor := w.floor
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
		if s.floor != nil && !slices.Contains(w.goals, t) && now.Sub(s.started) > time.Duration(float64(s.floor.Min)*ratio) {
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
			w.nudge(condition, w.dir, w.stepText(s.target, s.ran, eff))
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
	if dueWaste && ran > wasteAt {
		w.nudge(nudgeWaste, w.dir, w.wasteText(ran, queued, floor, usual))
	} else if dueSlower && ran > usual.SlowAt {
		w.nudge(nudgeSlower, w.dir, w.slowerText(ran, floor, usual))
	}
	if dueNoFloor && ran > w.cfg.NoFloorAfter {
		w.nudge(nudgeNoFloor, noFloorAnchor, w.noFloorText(ran, usual))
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
func (w *jobWatch) nudge(condition, anchorDir, text string) {
	f, err := os.OpenFile(filepath.Join(anchorDir, nudgeClaimPrefix+condition), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return // claimed already, or the anchor is gone
	}
	fmt.Fprintf(f, "job %s\n", w.id)
	f.Close()

	kind, _, _ := strings.Cut(condition, "-")
	n := JobNudge{Kind: kind, At: w.now(), Text: text}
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
	rec := w.record
	w.mu.Unlock()
	_ = writeJSONFile(filepath.Join(w.dir, impatienceRecord), &rec)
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

func times(ratio float64) string {
	if ratio >= 10 {
		return fmt.Sprintf("%.0f×", ratio)
	}
	return fmt.Sprintf("%.1f×", ratio)
}

func (w *jobWatch) wasteText(ran, queued time.Duration, floor *Floor, usual *Usual) string {
	q := ""
	if queued >= time.Minute {
		q = fmt.Sprintf(", not counting %s queued for a slot", FormatDuration(queued))
	}
	predictable := ""
	if usual != nil {
		predictable = fmt.Sprintf(" It usually takes %s, %s its floor: predictable is not fast.", usual.describe(), times(float64(usual.Median)/float64(floor.Min)))
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s%s, %s %s. Something doesn't feel right.%s%s\n"+
		"Find where the time goes before running it again. %s\n%s",
		w.id, w.what(), FormatDuration(ran), q, times(float64(ran)/float64(floor.Min)), floor.describe(), predictable, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) slowerText(ran time.Duration, floor *Floor, usual *Usual) string {
	standard := " Its usual is no standard either: no floor is committed, so nothing says even that is acceptable."
	if floor != nil {
		standard = fmt.Sprintf(" Its usual is no standard either: it is %s %s.", times(float64(usual.Median)/float64(floor.Min)), floor.describe())
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s, slower than its usual %s.%s Something doesn't feel right.%s\n"+
		"Find the cause before running it again. %s\n%s",
		w.id, w.what(), FormatDuration(ran), usual.describe(), standard, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) noFloorText(ran time.Duration, usual *Usual) string {
	w.mu.Lock()
	why := w.record.NoFloor
	w.mu.Unlock()
	past := ""
	if usual != nil {
		past = fmt.Sprintf(" It has usually taken %s; that only says it has been slow, not how fast it could be.", usual.describe())
	}
	return fmt.Sprintf("cv: job %s (%s) has run %s with no floor to measure it against (%s), so nobody can tell how much of that is waste.%s%s\n"+
		"What is the least this work needs: the data it moves, the CPU work, the states it explores, the waits it makes on purpose? "+
		"Declare that on its cvfile rule and commit it: `[floor: 30s \"why\"]`. A floor is not a forecast of this run. If it could take far less, find the cause. %s\n%s",
		w.id, w.what(), FormatDuration(ran), why, past, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) floorHighText(floor *Floor, fastest *pastRun) string {
	return fmt.Sprintf("cv: job %s (%s) is measured against %s, but job %s ran the same command here in %s. "+
		"A floor a run beats is not a floor. Lower it to the least the work needs, with the reason, and commit it.\n%s",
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
	return fmt.Sprintf("cv: job %s is run %d of %s in %s (earlier: %s%s). Each run costs about %s (%s), "+
		"but one turn of a fix-and-check loop should cost about %s.%s Something doesn't feel right.\n"+
		"Find what makes each turn slow before running it again. %s Put a fast check that catches this fault first, and run the full gate once, at the end.\n%s",
		w.id, len(f.runs)+1, w.what(), FormatDuration(f.span), strings.Join(ts, ", "), who, FormatDuration(f.cost), f.costOf,
		FormatDuration(w.cfg.LoopIteration), floor, usualSuspects, nudgeFooter)
}

func (w *jobWatch) stepText(target string, ran time.Duration, floor *Floor) string {
	return fmt.Sprintf("cv: job %s (%s): step `%s` has run %s, %s %s. Something doesn't feel right.\n"+
		"Find where the time goes before running it again. %s\n%s",
		w.id, w.what(), target, FormatDuration(ran), times(float64(ran)/float64(floor.Min)), floor.describe(), usualSuspects, nudgeFooter)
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
