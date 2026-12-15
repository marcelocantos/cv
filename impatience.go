// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Impatience (🎯T43): a detached job that takes longer than it should, or a
// long job used as the inner loop of a fix, tells the agent that started it
// while it is still running, so the agent looks for the cause instead of
// climbing a slow hill without noticing the time.
//
// Impatience is relative to an expectation, never to a fixed time. A job's
// expectation is, in order:
//
//   - declared: `[expect: 6m "why"]` on the rule the job builds, or
//     `cv -d -expect '6m why'`. It carries its reason, and it always wins,
//     because history alone blesses a step that has always been slow;
//   - learned: the median and spread of the same command's earlier
//     successful runs in the same directory, once there are enough of them.
//
// Four conditions nudge, each once:
//
//   - overdue: the job has run past its expectation's overdue point;
//   - unstated: the job has run long with no declared expectation, so cv
//     asks what it should take (once per command, directory and thread);
//   - loop: the same long command is run again and again in one
//     directory, when one turn of a fix should cost minutes. The runs
//     count whichever thread started them, because successive workers on
//     one fix inherit its loop; each thread is told once per burst;
//   - step: an inner cvfile step has run past its own [expect:].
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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Expectation is how long something should take, and where that comes from.
type Expectation struct {
	Expected time.Duration `json:"expected" jsonschema:"how long it should take, in nanoseconds"`
	// OverdueAt is the run time past which cv calls it overdue: a quarter
	// over when declared, the top of the usual range when learned.
	OverdueAt time.Duration `json:"overdue_at" jsonschema:"run time past which cv calls it overdue, in nanoseconds"`
	Declared  bool          `json:"declared" jsonschema:"true when declared ([expect:] or -expect), false when learned from history"`
	Reason    string        `json:"reason,omitempty" jsonschema:"the declarer's reason for the time"`
	Source    string        `json:"source" jsonschema:"where the expectation comes from, in words"`
}

// ParseExpectation reads `<duration> "<reason>"` (the value of [expect:])
// or `<duration> <reason>` (cv -d -expect). The reason is required: a time
// with no reason cannot be judged by whoever reads it later.
func ParseExpectation(value string) (*Expectation, error) {
	value = strings.TrimSpace(value)
	durText, reason, _ := strings.Cut(value, " ")
	d, err := time.ParseDuration(durText)
	if err != nil || d <= 0 {
		return nil, fmt.Errorf("want a duration and a reason, such as 6m \"TLC liveness over 240k states\"")
	}
	reason = unquote(strings.TrimSpace(reason))
	if reason == "" {
		return nil, fmt.Errorf("needs a reason after the duration: %s \"why it takes this long\"", durText)
	}
	return declaredExpectation(d, reason, ""), nil
}

// declaredExpectation is overdue a quarter past its time: someone who
// expects six minutes is not yet impatient at six minutes and a second.
func declaredExpectation(d time.Duration, reason, source string) *Expectation {
	return &Expectation{Expected: d, OverdueAt: d + d/4, Declared: true, Reason: reason, Source: source}
}

// impatienceConfig is impatience.yaml, beside pools.yaml.
type impatienceConfig struct {
	Enabled bool
	// FirstLook: a job that ends sooner is never judged, and costs nothing.
	FirstLook time.Duration
	// Unstated: how long a job with no declared expectation runs before
	// cv asks what it should take.
	Unstated time.Duration
	// MinHistory successful runs make a learned expectation, from at most
	// HistoryRuns of the newest within HistoryWindow.
	MinHistory    int
	HistoryRuns   int
	HistoryWindow time.Duration
	// OverdueMargin is the least a learned overdue point lies above the
	// median, so a short command is not called overdue for seconds.
	OverdueMargin time.Duration
	// LoopRuns runs of one command from one thread within LoopWindow,
	// each costing more than LoopIteration, make a loop.
	LoopRuns      int
	LoopWindow    time.Duration
	LoopIteration time.Duration
	// CheckEvery is how often a running job looks at itself.
	CheckEvery time.Duration
}

const impatienceFileName = "impatience.yaml"

// jobExpectEnv carries cv -d -expect to the job in its environment, not its
// arguments, so a job that an older cvd runs ignores it instead of failing
// on an unknown flag.
const jobExpectEnv = "CV_JOB_EXPECT"

// WithJobExpectation returns env carrying the job's declared expectation
// (cv -d -expect), replacing any it inherited.
func WithJobExpectation(env []string, expect string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, jobExpectEnv+"=") })
	if expect != "" {
		out = append(out, jobExpectEnv+"="+expect)
	}
	return out
}

func defaultImpatienceConfig() impatienceConfig {
	return impatienceConfig{
		Enabled:       true,
		FirstLook:     time.Minute,
		Unstated:      10 * time.Minute,
		MinHistory:    3,
		HistoryRuns:   20,
		HistoryWindow: 14 * 24 * time.Hour,
		OverdueMargin: 2 * time.Minute,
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
		case key == "first_look":
			err = dur(&read.FirstLook)
		case key == "unstated_after":
			err = dur(&read.Unstated)
		case key == "min_history":
			err = count(&read.MinHistory)
		case key == "history_runs":
			err = count(&read.HistoryRuns)
		case key == "history_window":
			err = dur(&read.HistoryWindow)
		case key == "overdue_margin":
			err = dur(&read.OverdueMargin)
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
	Expectation *Expectation `json:"expectation,omitempty" jsonschema:"the job's expectation, once it has run long enough to be judged"`
	// NoExpectation says why the job has none.
	NoExpectation string     `json:"no_expectation,omitempty" jsonschema:"why the job has no expectation"`
	Nudges        []JobNudge `json:"nudges,omitempty" jsonschema:"what cv told the job's thread, or could not"`
}

// JobNudge is one nudge.
type JobNudge struct {
	Kind      string    `json:"kind" jsonschema:"overdue, unstated, loop or step"`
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

const (
	nudgeOverdue  = "overdue"
	nudgeUnstated = "unstated"
	nudgeLoop     = "loop"
	nudgeStep     = "step"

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

// pastRun is one earlier job, as history needs it.
type pastRun struct {
	id       string
	dir      string // the job's directory under JobsHome
	workDir  string
	command  []string
	owner    string
	created  time.Time
	finished time.Time
	exitCode int
	attempts int
	ended    bool // done or failed (it wrote a result)
	queued   time.Duration
}

func (r *pastRun) took() time.Duration { return r.finished.Sub(r.created) - r.queued }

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
		r := &pastRun{id: j.ID, dir: dir, workDir: j.Dir, command: command, owner: jobOwner(j.Origin), created: j.Created, attempts: j.Attempts}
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

// learnedExpectation is the expectation history gives: the median of the
// newest successful single-attempt runs, overdue past the top of their
// usual range. It is nil, with the reason, when there are too few.
func learnedExpectation(cfg impatienceConfig, runs []*pastRun) (*Expectation, string) {
	var took []time.Duration
	for _, r := range runs {
		if r.ended && r.exitCode == 0 && r.attempts == 1 && r.took() > 0 {
			took = append(took, r.took())
			if len(took) == cfg.HistoryRuns {
				break
			}
		}
	}
	if len(took) < cfg.MinHistory {
		return nil, fmt.Sprintf("%d earlier successful run(s) of this command here; cv learns an expectation from %d", len(took), cfg.MinHistory)
	}
	med := medianDuration(took)
	var dev []time.Duration
	for _, t := range took {
		dev = append(dev, (t - med).Abs())
	}
	// 1.4826 × the median absolute deviation estimates the spread of a
	// normal distribution while ignoring outliers.
	spread := time.Duration(1.4826 * float64(medianDuration(dev)))
	margin := max(3*spread, med/2, cfg.OverdueMargin)
	lo, hi := slices.Min(took), slices.Max(took)
	return &Expectation{
		Expected:  med,
		OverdueAt: med + margin,
		Source:    fmt.Sprintf("learned from %d successful runs of this command here, %s–%s", len(took), FormatDuration(lo), FormatDuration(hi)),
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
func findLoop(cfg impatienceConfig, owner string, created time.Time, runs []*pastRun, learned *Expectation) *loopFinding {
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
	if learned != nil {
		f.cost, f.costOf = learned.Expected, "its usual time, "+learned.Source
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

	mu       sync.Mutex
	hist     *watchHistory // read once, at the first look
	declared *Expectation
	goals    map[string]bool
	steps    map[string]*runningStep
	record   JobImpatience
	stop     chan struct{}
}

type runningStep struct {
	started time.Time
	expect  *Expectation
}

var (
	watchMu      sync.Mutex
	currentWatch *jobWatch
)

// startJobWatch starts the watch of the detached job in dir and returns the
// function that stops it.
func startJobWatch(id, dir string) func() {
	// Read before anything runs, and not passed on: a job a recipe starts
	// declares its own.
	expect := os.Getenv(jobExpectEnv)
	os.Unsetenv(jobExpectEnv)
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
	if e, err := ParseExpectation(expect); err == nil {
		e.Source = "declared by -expect"
		w.declared = e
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

// DeclareJobGoals records the targets the job builds. Their steps are the
// job itself, so they are judged as the job, and when every goal declares
// an [expect:], together they are the job's declared expectation, unless
// cv -d -expect declared one.
func DeclareJobGoals(g *Graph, goals []string) {
	watchMu.Lock()
	w := currentWatch
	watchMu.Unlock()
	if w == nil {
		return
	}
	var sum time.Duration
	var reasons, sources []string
	all := len(goals) > 0
	for _, t := range goals {
		r, err := g.Resolve(t)
		if err != nil || r.expect == nil {
			all = false
			continue
		}
		sum += r.expect.Expected
		reasons = append(reasons, r.expect.Reason)
		sources = append(sources, r.expect.Source)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.goals = map[string]bool{}
	for _, t := range goals {
		w.goals[t] = true
	}
	if w.declared == nil && all {
		w.declared = declaredExpectation(sum, strings.Join(reasons, "; "), strings.Join(sources, "; "))
	}
}

// trackJobStep records that the recipe for target has started, and returns
// the function that records its end.
func trackJobStep(target string, expect *Expectation) func() {
	watchMu.Lock()
	w := currentWatch
	watchMu.Unlock()
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	w.steps[target] = &runningStep{started: w.now(), expect: expect}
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

// history and the conditions it settles, read once at the first look.
type watchHistory struct {
	runs    []*pastRun
	learned *Expectation
	why     string // why there is no learned expectation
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
	h.learned, h.why = learnedExpectation(w.cfg, runs)
	return h
}

func (w *jobWatch) firstLook() {
	h := w.readHistory()
	w.mu.Lock()
	w.hist = h
	exp := w.expectation()
	w.record.Expectation = exp
	if exp == nil {
		w.record.NoExpectation = "none declared, and " + h.why
	}
	w.mu.Unlock()
	w.save()

	owner := jobOwner(w.job.Origin)
	if f := findLoop(w.cfg, owner, w.job.Created, h.runs, h.learned); f != nil {
		w.nudge(nudgeLoop+"-"+shortHash(owner), f.anchor.dir, w.loopText(f))
	}
}

// expectation is the job's: declared, else learned. Callers hold w.mu.
func (w *jobWatch) expectation() *Expectation {
	if w.declared != nil {
		return w.declared
	}
	if w.hist != nil {
		return w.hist.learned
	}
	return nil
}

func (w *jobWatch) check() {
	now := w.now()
	w.mu.Lock()
	exp := w.expectation()
	declared := w.declared != nil
	type overStep struct {
		target string
		ran    time.Duration
		expect *Expectation
	}
	var over []overStep
	for t, s := range w.steps {
		if s.expect != nil && !w.goals[t] && now.Sub(s.started) > s.expect.OverdueAt {
			over = append(over, overStep{t, now.Sub(s.started), s.expect})
		}
	}
	w.mu.Unlock()

	for _, s := range over {
		w.nudge(nudgeStep+"-"+shortHash(s.target), w.dir, w.stepText(s.target, s.ran, s.expect))
	}

	elapsed := now.Sub(w.start)
	dueOverdue := exp != nil && elapsed > exp.OverdueAt && !w.claimed(w.dir, nudgeOverdue)
	unstatedAnchor := w.unstatedAnchor()
	dueUnstated := !declared && elapsed > w.cfg.Unstated && !w.claimed(unstatedAnchor, nudgeUnstated)
	if !dueOverdue && !dueUnstated {
		return
	}
	// Time spent queued for a slot is not the job taking long.
	queued, waiting := w.queued()
	if waiting {
		return
	}
	ran := elapsed - queued
	if dueOverdue && ran > exp.OverdueAt {
		w.nudge(nudgeOverdue, w.dir, w.overdueText(ran, queued, exp))
	}
	if dueUnstated && ran > w.cfg.Unstated {
		w.nudge(nudgeUnstated, unstatedAnchor, w.unstatedText(ran))
	}
}

// unstatedAnchor is where the unstated nudge is claimed: it is asked once
// per command, directory and thread, so it is anchored on the oldest such
// run cv still has, or this job when there is none.
func (w *jobWatch) unstatedAnchor() string {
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

// DescribeExpectation says what an expectation is and where it comes from.
func DescribeExpectation(e *Expectation) string {
	if e.Declared {
		return fmt.Sprintf("%s (%s: %q)", FormatDuration(e.Expected), e.Source, e.Reason)
	}
	return fmt.Sprintf("about %s (%s)", FormatDuration(e.Expected), e.Source)
}

func (w *jobWatch) overdueText(ran, queued time.Duration, e *Expectation) string {
	q := ""
	if queued >= time.Minute {
		q = fmt.Sprintf(", not counting %s queued for a slot", FormatDuration(queued))
	}
	limit := fmt.Sprintf("; cv calls it overdue past %s", FormatDuration(e.OverdueAt))
	return fmt.Sprintf("cv: job %s (%s) has run %s%s. It should take %s%s. Something doesn't feel right.%s\n"+
		"Find the cause before running it again. %s\n%s",
		w.id, w.what(), FormatDuration(ran), q, DescribeExpectation(e), limit, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) unstatedText(ran time.Duration) string {
	past := ""
	w.mu.Lock()
	if w.hist != nil && w.hist.learned != nil {
		past = fmt.Sprintf(" Before, it took %s; history only says it has been slow, not that it should be.", DescribeExpectation(w.hist.learned))
	}
	w.mu.Unlock()
	return fmt.Sprintf("cv: job %s (%s) has run %s, and no expectation is stated for it, so nobody can tell whether that is right.%s%s\n"+
		"What should it take? If it needs this long, say why: `[expect: 6m \"why\"]` on the rule, or `cv -d -expect '6m why'`. If it should not, find the cause. %s\n%s",
		w.id, w.what(), FormatDuration(ran), past, w.nowRunning(), usualSuspects, nudgeFooter)
}

func (w *jobWatch) loopText(f *loopFinding) string {
	var times []string
	for i := len(f.runs) - 1; i >= 0; i-- {
		r := f.runs[i]
		outcome := "ok"
		if r.exitCode != 0 {
			outcome = "failed"
		}
		times = append(times, fmt.Sprintf("%s %s", FormatDuration(r.took()), outcome))
	}
	declared := ""
	w.mu.Lock()
	if w.declared != nil {
		declared = fmt.Sprintf(" Stated expectation for one run: %s.", DescribeExpectation(w.declared))
	}
	w.mu.Unlock()
	who := ""
	if f.others > 0 {
		who = fmt.Sprintf("; %d of them from other threads", f.others)
	}
	return fmt.Sprintf("cv: job %s is run %d of %s in %s (earlier: %s%s). Each run costs about %s (%s), "+
		"but one turn of a fix-and-check loop should cost about %s (cv's loop expectation). Something doesn't feel right.%s\n"+
		"Find what makes each turn slow before running it again. %s Put a fast check that catches this fault first, and run the full gate once, at the end.\n%s",
		w.id, len(f.runs)+1, w.what(), FormatDuration(f.span), strings.Join(times, ", "), who, FormatDuration(f.cost), f.costOf,
		FormatDuration(w.cfg.LoopIteration), declared, usualSuspects, nudgeFooter)
}

func (w *jobWatch) stepText(target string, ran time.Duration, e *Expectation) string {
	return fmt.Sprintf("cv: job %s (%s): step `%s` has run %s, past its %s. Something doesn't feel right.\n"+
		"Find the cause before running it again, or correct the [expect:] if it is wrong. %s\n%s",
		w.id, w.what(), target, FormatDuration(ran), DescribeExpectation(e), usualSuspects, nudgeFooter)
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
