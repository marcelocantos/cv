// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Admission: every detached job reserves CPU cores from one machine-wide
// budget before any of its work starts (🎯T32).
//
// Pools and [needs:] are opt-in, and a machine whose jobs mostly opt out
// is limited by nothing. Admission is not opt-in. A detached job's own
// process, before it runs a recipe or a command, joins the ledger's
// "sys:cores" queue with an estimate of the cores it will use, and starts
// its work when the estimates of the jobs already running plus its own
// fit the budget. Until then the job is queued: it has started nothing,
// so no timeout of its own is running.
//
// The estimate is, in order: what the job declares (-needs cpu=N, or
// [needs: cpu=N] on a rule it will run); what cv measured the last times
// the same work ran; a default. cv measures a job when it ends: the CPU
// time of every process the job started and waited for, over the time the
// job ran.
//
// As everywhere in the ledger there is no scheduler process. Each queued
// job polls, and admission is one write transaction, so of two jobs that
// both see the last cores free exactly one takes them.

package cv

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	coresPoolName     = "sys:cores"
	admissionFileName = "admission.yaml"

	// What a job with no declaration and no history is taken to cost: a
	// quarter of a 16-core machine. With unknownJobsAtOnce it bounds what
	// a wrong guess can cost to half the machine, and one run later the
	// job is known.
	defaultJobCores = 4.0
	// How many jobs admitted on the default may run at once.
	unknownJobsAtOnce = 2
	// What a running job that holds no reservation counts as: a job that
	// a cv older than admission started, or one that has not yet reached
	// the queue.
	uncountedJobCores = 1.0
	// No job is free: a job that only waits still holds this much.
	minJobCores = 0.1

	// An estimate from history is the highest of this many latest runs:
	// a run starved by a loaded machine measures low, so the mean would
	// under-estimate exactly when it matters.
	costHistoryRuns = 10
	// A run shorter than this is costed as if it ran this long, so a
	// burst of a few milliseconds is not read as many cores.
	minCostedRun = time.Second

	// Nothing waits for ever. When no job has been admitted for this long
	// the head of the queue is admitted although it does not fit, so one
	// long-running job cannot hold the queue for hours; and a job with no
	// history that has waited this long is no longer held by the limit on
	// such jobs. The budget can then be exceeded by one job per interval.
	admissionStallAfter = 10 * time.Minute

	// How often a queued job looks again. Slower than a pool waiter:
	// dozens of jobs may queue at once, and each visit is a transaction.
	admissionPollInterval = time.Second
	// How long a queued job goes on a reading of the settings file or of
	// loadmon before reading again.
	admissionRefresh = 5 * time.Second
	// How many of the latest reservations are searched for the last
	// admission.
	recentAdmissions = 64
	// How many job ids a reason names before it counts the rest.
	reasonNamesJobs = 6
	// A queued job says why in its log when it first waits, and again at
	// most this often when the reason has changed.
	queueNoticeInterval = time.Minute
	// How often a cv -wait looks at whether its job is queued.
	queueWatchInterval = 2 * time.Second

	gitKeyTimeout = 5 * time.Second
	coreEpsilon   = 1e-9
	// A reservation is not a slot in a counted pool, so a holder whose
	// lease lapsed in a stall always gets it back.
	unboundedPool = math.MaxInt32
)

// Where a job's estimate came from.
const (
	EstimateDeclared = "declared" // -needs cpu=N, or [needs: cpu=N] on a rule
	EstimateHistory  = "history"  // measured on earlier runs
	EstimateDefault  = "default"  // nothing known
	EstimateParent   = "parent"   // started inside a running job, on whose reservation it draws
)

// AdmissionSettings is the machine's admission budget.
type AdmissionSettings struct {
	// Cores is how many cores' worth of estimates may run at once.
	Cores float64
	// DefaultCores is the estimate of a job with no declaration and no
	// history.
	DefaultCores float64
	// UnknownJobs is how many jobs admitted on DefaultCores may run at
	// once.
	UnknownJobs int
}

func defaultAdmissionSettings() *AdmissionSettings {
	return &AdmissionSettings{
		Cores:        float64(max(1, runtime.NumCPU())),
		DefaultCores: defaultJobCores,
		UnknownJobs:  unknownJobsAtOnce,
	}
}

// AdmissionFile returns the machine-wide admission settings file,
// admission.yaml beside the pools file (PoolsFile).
func AdmissionFile() (string, error) {
	pools, err := PoolsFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(pools), admissionFileName), nil
}

// LoadAdmissionSettings reads the admission file. A missing file, or a
// missing line, means the default: the budget is the machine's logical
// core count, with no over-commit. The file is a flat mapping, one per
// line:
//
//	cores: 16          # the budget
//	default_cores: 4   # a job with no history
//	unknown_jobs: 2    # how many of those run at once
//
// On an error the defaults are returned with it, so a caller can say so
// and carry on.
func LoadAdmissionSettings() (*AdmissionSettings, error) {
	s := defaultAdmissionSettings()
	path, err := AdmissionFile()
	if err != nil {
		return s, err
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()

	read := *s
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" || line == "---" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		num, convErr := strconv.ParseFloat(value, 64)
		if !ok || convErr != nil || math.IsNaN(num) || math.IsInf(num, 0) || num <= 0 {
			return s, fmt.Errorf("%s:%d: want `name: number` with a number above 0, got %q", path, n, sc.Text())
		}
		switch name {
		case "cores":
			read.Cores = num
		case "default_cores":
			read.DefaultCores = num
		case "unknown_jobs":
			if num != math.Trunc(num) {
				return s, fmt.Errorf("%s:%d: unknown_jobs is a whole number, got %q", path, n, value)
			}
			read.UnknownJobs = int(num)
		default:
			return s, fmt.Errorf("%s:%d: unknown setting %q: want cores, default_cores or unknown_jobs", path, n, name)
		}
	}
	if err := sc.Err(); err != nil {
		return s, fmt.Errorf("reading %s: %w", path, err)
	}
	return &read, nil
}

// coreGrant is what a job's "sys:cores" lease carries in the ledger's
// capacity column: its estimate while it waits, with why it waits, and
// its reservation once admitted.
type coreGrant struct {
	Cores  float64 `json:"cores"`
	Source string  `json:"source"`
	Basis  string  `json:"basis,omitempty"` // what the estimate rests on, in words
	// While waiting: why, and how many jobs are ahead.
	Reason string `json:"reason,omitempty"`
	Ahead  int    `json:"ahead,omitempty"`
	// Once admitted: when, on the ledger's clock, and whether it was
	// admitted although it did not fit (admissionStallAfter).
	AdmittedUpMS int64 `json:"admitted_up_ms,omitempty"`
	Forced       bool  `json:"forced,omitempty"`
}

func parseCoreGrant(text string) coreGrant {
	var g coreGrant
	_ = json.Unmarshal([]byte(text), &g) // a row with no grant reserves nothing
	return g
}

func (g coreGrant) text() string {
	b, err := json.Marshal(g)
	if err != nil {
		return ""
	}
	return string(b)
}

// formatCores prints a number of cores to one decimal place, without a
// trailing ".0".
func formatCores(c float64) string {
	return strconv.FormatFloat(math.Round(c*10)/10, 'f', -1, 64)
}

// coresText is formatCores with its unit: "1 core", "2.5 cores".
func coresText(c float64) string {
	if n := formatCores(c); n == "1" {
		return "1 core"
	} else {
		return n + " cores"
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// nameJobs lists job ids for a reason: "jobs 12, 15", "job 12", or the
// first few and a count.
func nameJobs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	shown, rest := ids, 0
	if len(ids) > reasonNamesJobs {
		shown, rest = ids[:reasonNamesJobs], len(ids)-reasonNamesJobs
	}
	out := "jobs " + strings.Join(shown, ", ")
	if len(ids) == 1 {
		out = "job " + ids[0]
	}
	if rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out
}

// tryAdmitCores is a queued job's visit. In one transaction it adds up
// what the running jobs have reserved and admits waiter id if it is first
// in the queue and its estimate fits what is left, or nothing else is
// running, or the queue has stalled (admissionStallAfter). brake, when not
// empty, is a reason the machine should take no new work at all. estimate,
// when not nil, replaces the estimate the waiter queued with: the same
// work may have run, and been measured, while it waited. It returns the
// waiter's grant as the ledger now has it: with the reason it waits, or
// with its admission.
func (l *Ledger) tryAdmitCores(id int64, s *AdmissionSettings, brake string, estimate *coreGrant) (Standing, coreGrant, error) {
	var standing Standing
	var grant coreGrant
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()

		var state, jobID, capText string
		var queuedUp, expires int64
		err := tx.QueryRow(`SELECT state, job_id, capacity, queued_up_ms, expires_up_ms FROM lease WHERE id = ? AND `+leaseCounts,
			id, boot, now).Scan(&state, &jobID, &capText, &queuedUp, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			standing = StandingLapsed
			return nil
		}
		if err != nil {
			return err
		}
		grant = parseCoreGrant(capText)
		if state == leaseHolding {
			standing = StandingHolding
			return nil
		}
		stored := grant
		if estimate != nil {
			grant.Cores, grant.Source, grant.Basis = estimate.Cores, estimate.Source, estimate.Basis
		}

		// What is reserved: the running jobs' grants.
		var used float64
		var usedBy, unknownJobs []string
		rows, err := tx.Query(`SELECT job_id, capacity FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts+` ORDER BY id`,
			coresPoolName, leaseHolding, boot, now)
		if err != nil {
			return err
		}
		for rows.Next() {
			var holder, text string
			if err := rows.Scan(&holder, &text); err != nil {
				rows.Close()
				return err
			}
			g := parseCoreGrant(text)
			used += g.Cores
			if g.Cores > 0 {
				usedBy = append(usedBy, holder)
			}
			if g.Source == EstimateDefault {
				unknownJobs = append(unknownJobs, holder)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Running jobs with no lease in this queue at all: started by a cv
		// from before admission, or not yet arrived here. Each counts for
		// a fixed share, since nothing says what it reserved.
		var uncounted int
		if err := tx.QueryRow(`
			SELECT COUNT(DISTINCT job_id) FROM lease
			WHERE pool >= 'job:' AND pool < 'job;' AND state = ? AND `+leaseCounts+` AND job_id <> '' AND job_id <> ?
			  AND job_id NOT IN (SELECT job_id FROM lease WHERE pool = ? AND `+leaseCounts+`)`,
			leaseHolding, boot, now, jobID, coresPoolName, boot, now).Scan(&uncounted); err != nil {
			return err
		}
		used += float64(uncounted) * uncountedJobCores

		// The queue, in admission order, with each waiter's estimate.
		queue, err := queueOrder(tx, coresPoolName, boot, now)
		if err != nil {
			return err
		}
		type waiter struct {
			grant    coreGrant
			queuedUp int64
		}
		waiters := map[int64]waiter{}
		rows, err = tx.Query(`SELECT id, capacity, queued_up_ms FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts,
			coresPoolName, leaseWaiting, boot, now)
		if err != nil {
			return err
		}
		for rows.Next() {
			var wid, up int64
			var text string
			if err := rows.Scan(&wid, &text, &up); err != nil {
				rows.Close()
				return err
			}
			waiters[wid] = waiter{parseCoreGrant(text), up}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// A job with no history is held while enough of them are running,
		// for at most admissionStallAfter. A waiter held only by that does
		// not hold up the jobs behind it: they are not what the limit is
		// about.
		stallMS := admissionStallAfter.Milliseconds()
		heldAsUnknown := func(w waiter) bool {
			return w.grant.Source == EstimateDefault && len(unknownJobs) >= s.UnknownJobs && now-w.queuedUp < stallMS
		}
		ahead, first := 0, true
		for _, wid := range queue {
			if wid == id {
				break
			}
			ahead++
			if !heldAsUnknown(waiters[wid]) {
				first = false
			}
		}
		unknownHeld := heldAsUnknown(waiter{grant, queuedUp})

		need := min(grant.Cores, s.Cores)
		fits := used <= coreEpsilon || used+need <= s.Cores+coreEpsilon

		// The last admission in this boot: a queue that has admitted
		// nothing since, for long enough, has stalled.
		lastAdmit := queuedUp
		rows, err = tx.Query(`SELECT capacity FROM lease WHERE pool = ? AND state = ? AND boot_id = ? ORDER BY id DESC LIMIT ?`,
			coresPoolName, leaseHolding, boot, recentAdmissions)
		if err != nil {
			return err
		}
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				rows.Close()
				return err
			}
			lastAdmit = max(lastAdmit, parseCoreGrant(text).AdmittedUpMS)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		stalled := now-lastAdmit >= stallMS

		// A job inside a running job draws on that job's reservation: it
		// waits for nothing, or the pair could wait on each other.
		inside := grant.Source == EstimateParent
		if inside || (first && !unknownHeld && ((fits && brake == "") || stalled)) {
			grant.Reason, grant.Ahead = "", 0
			grant.AdmittedUpMS = now
			grant.Forced = !inside && (!fits || brake != "")
			_, err := tx.Exec(`UPDATE lease SET state = ?, admitted_at = ?, expires_up_ms = ?, capacity = ? WHERE id = ?`,
				leaseHolding, l.wallText(), now+leaseTTL.Milliseconds(), grant.text(), id)
			standing = StandingHolding
			return err
		}

		// Why it waits, for the job's log and for whoever asks about it.
		var why string
		switch {
		case !fits:
			why = fmt.Sprintf("waiting for %s; %s of %s in use", coresText(need), formatCores(used), formatCores(s.Cores))
			if by := nameJobs(usedBy); by != "" {
				why += " by " + by
			}
			if uncounted > 0 {
				why += fmt.Sprintf(" (%s without a reservation counted at %s each)", plural(uncounted, "running job", "running jobs"), coresText(uncountedJobCores))
			}
		case brake != "":
			why = "waiting: " + brake
		case unknownHeld:
			why = fmt.Sprintf("waiting for a job with no history to end: %s running (%s) is the most at once, and this job has no history either",
				plural(len(unknownJobs), "such job", "such jobs"), nameJobs(unknownJobs))
		default:
			why = fmt.Sprintf("waiting for %s behind the jobs ahead of it", coresText(need))
		}
		if ahead > 0 {
			why += "; " + plural(ahead, "job", "jobs") + " ahead"
		}
		grant.Reason, grant.Ahead = why, ahead

		standing = StandingWaiting
		renew := expires-now <= (leaseTTL - leaseRenewAfter).Milliseconds()
		if grant != stored || renew {
			if renew {
				expires = now + leaseTTL.Milliseconds()
			}
			_, err = tx.Exec(`UPDATE lease SET capacity = ?, expires_up_ms = ? WHERE id = ?`, grant.text(), expires, id)
		}
		return err
	})
	if err != nil {
		return 0, coreGrant{}, fmt.Errorf("ledger: admission lease %d: %w", id, err)
	}
	return standing, grant, nil
}

// acquireCoresArgs describes a job's wait for its cores.
type acquireCoresArgs struct {
	LeaseRequest
	Grant    coreGrant                 // the estimate: cores, source and basis
	Settings func() *AdmissionSettings // the budget, as of now
	Brake    func() string             // a reason to admit nothing now, or ""
	Estimate func() *coreGrant         // a fresh estimate when there is one to be had, else nil
	Enqueued func(id int64)            // called with each lease id the wait takes
	Leaving  func() bool               // true once the process is ending: the wait must take no new place
	Waiting  func(reason string)       // called while it waits, with the current reason
}

// acquireCores waits in the "sys:cores" queue until the job is admitted,
// and returns its reservation, held, with the grant it was admitted on.
func (l *Ledger) acquireCores(args *acquireCoresArgs) (*Lease, coreGrant, error) {
	req := args.LeaseRequest
	req.Pool = coresPoolName
	req.Grant = args.Grant.text()
	id, err := l.enqueuePatiently(&req)
	if err != nil {
		return nil, coreGrant{}, err
	}
	args.Enqueued(id)
	for {
		if args.Leaving() {
			select {} // the process is being stopped, and its place is being given up
		}
		standing, grant, err := l.tryAdmitCores(id, args.Settings(), args.Brake(), args.Estimate())
		if isBusy(err) {
			l.sleep(l.jittered(admissionPollInterval))
			continue
		}
		if err != nil {
			return nil, coreGrant{}, err
		}
		switch standing {
		case StandingHolding:
			lease := &Lease{
				ledger: l,
				id:     id,
				size:   unboundedPool,
				lost:   make(chan struct{}),
				stop:   make(chan struct{}),
				kept:   make(chan struct{}),
			}
			go lease.keep(l.clock.Uptime() + leaseTTL)
			return lease, grant, nil
		case StandingLapsed:
			if args.Leaving() {
				continue // it was ended on purpose; a new place would hold the queue up
			}
			if err := l.End(id); err != nil && !isBusy(err) {
				return nil, coreGrant{}, err
			}
			if id, err = l.enqueuePatiently(&req); err != nil {
				return nil, coreGrant{}, err
			}
			args.Enqueued(id)
			continue
		}
		args.Waiting(grant.Reason)
		l.sleep(l.jittered(admissionPollInterval))
	}
}

// JobAdmission is a job's standing with the machine's core budget: what
// it was estimated to cost and why, and, while it is queued, what it is
// waiting for.
type JobAdmission struct {
	Queued bool    `json:"queued"`           // waiting for cores; nothing of the job has started
	Cores  float64 `json:"cores"`            // the estimate it waits with, or was admitted on
	Source string  `json:"source"`           // declared, history, default or parent
	Basis  string  `json:"basis,omitempty"`  // what the estimate rests on
	Reason string  `json:"reason,omitempty"` // while queued: what it is waiting for
	Ahead  int     `json:"ahead,omitempty"`  // while queued: jobs ahead of it
	// WaitedMS is how long it has been queued, or was before it started.
	WaitedMS int64 `json:"waited_ms,omitempty"`
	// Forced marks a job admitted although it did not fit, because the
	// queue had admitted nothing for too long.
	Forced bool `json:"forced,omitempty"`
}

// Estimate describes the estimate for people: "2.4 cores (history:
// highest of 3 runs of this command)".
func (a *JobAdmission) Estimate() string {
	out := coresText(a.Cores) + " (" + a.Source
	if a.Basis != "" {
		out += ": " + a.Basis
	}
	return out + ")"
}

// JobAdmission returns job id's latest standing with the core budget, or
// nil if the job never reached the queue: it ended first, or a cv from
// before admission ran it.
func (l *Ledger) JobAdmission(jobID string) (*JobAdmission, error) {
	var adm *JobAdmission
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		adm = nil
		var state, text, boot string
		var queuedUp int64
		var open bool
		err := tx.QueryRow(`SELECT state, capacity, boot_id, queued_up_ms, ended_at IS NULL FROM lease
			WHERE pool = ? AND job_id = ? ORDER BY id DESC LIMIT 1`, coresPoolName, jobID).Scan(&state, &text, &boot, &queuedUp, &open)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		g := parseCoreGrant(text)
		adm = &JobAdmission{Cores: g.Cores, Source: g.Source, Basis: g.Basis, Forced: g.Forced}
		switch {
		case state == leaseWaiting && open:
			adm.Queued = true
			adm.Reason, adm.Ahead = g.Reason, g.Ahead
			if boot == l.clock.BootID() {
				adm.WaitedMS = max(0, l.uptimeMS()-queuedUp)
			}
		case state == leaseHolding && g.AdmittedUpMS > 0:
			adm.WaitedMS = max(0, g.AdmittedUpMS-queuedUp)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: admission of job %s: %w", jobID, err)
	}
	return adm, nil
}

// jobKey says which earlier runs were the same work as a job.
type jobKey struct {
	// Repo is the job's repository and the directory in it the job runs
	// from, the same for every worktree of the repository; outside a
	// repository, the directory itself.
	Repo string
	// Command is the cvfile targets, or the ad-hoc command line.
	Command string
	Label   string
}

// jobKeyOf works out job's key. It asks git where the job's directory
// sits in its repository, so two worktrees of one repository share their
// history.
func jobKeyOf(job *Job) jobKey {
	a := parseJobArgs(job.Args)
	dir := job.Dir
	if a.Dir != "" {
		if filepath.IsAbs(a.Dir) {
			dir = a.Dir
		} else {
			dir = filepath.Join(dir, a.Dir)
		}
	}
	dir = filepath.Clean(dir)

	command := strings.Join(a.Command, " ")
	if a.File != "" && a.File != "cvfile" {
		command = "-f " + a.File + " " + command
	}
	key := jobKey{Repo: dir, Command: command, Label: job.Label}

	ctx, cancel := context.WithTimeout(context.Background(), gitKeyTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-prefix").Output()
	if err != nil {
		return key // not in a repository, or no git: the directory stands
	}
	common, prefix, _ := strings.Cut(strings.TrimRight(string(out), "\n"), "\n")
	if common == "" {
		return key
	}
	repo := filepath.Clean(common)
	if filepath.Base(repo) == ".git" {
		repo = filepath.Dir(repo)
	}
	key.Repo = filepath.Join(repo, prefix)
	return key
}

// runCores is the cores one recorded run used: its CPU time over the time
// it ran.
func runCores(cpuMS, runMS int64) float64 {
	return float64(cpuMS) / float64(max(runMS, minCostedRun.Milliseconds()))
}

// costRuns returns the cores of the latest runs matching where, newest
// first.
func (l *Ledger) costRuns(where string, args ...any) ([]float64, error) {
	rows, err := l.db.Query(`SELECT cpu_ms, run_ms FROM job_cost WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, costHistoryRuns)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []float64
	for rows.Next() {
		var cpu, run int64
		if err := rows.Scan(&cpu, &run); err != nil {
			return nil, err
		}
		out = append(out, runCores(cpu, run))
	}
	return out, rows.Err()
}

// estimateJob says what the job with key is expected to cost. declared is
// the cores it declared, or 0. An estimate from history is the highest of
// the latest runs of the same command from the same place in the same
// repository; failing that, of runs with the same label there; failing
// that, the median of the repository's latest runs, as a prior for a
// command not seen before. An estimate is never under minJobCores, and
// one from history is never over the budget.
func (l *Ledger) estimateJob(key jobKey, declared float64, s *AdmissionSettings) (coreGrant, error) {
	if declared > 0 {
		return coreGrant{Cores: declared, Source: EstimateDeclared}, nil
	}
	fromHistory := func(cores float64, basis string) coreGrant {
		cores = math.Ceil(cores*10-coreEpsilon) / 10
		return coreGrant{Cores: min(max(cores, minJobCores), s.Cores), Source: EstimateHistory, Basis: basis}
	}
	runs, err := l.costRuns(`repo = ? AND command = ?`, key.Repo, key.Command)
	if err != nil {
		return coreGrant{}, fmt.Errorf("ledger: reading job costs: %w", err)
	}
	if len(runs) > 0 {
		return fromHistory(maxOf(runs), "highest of "+plural(len(runs), "run", "runs")+" of this command"), nil
	}
	if key.Label != "" {
		if runs, err = l.costRuns(`repo = ? AND label = ?`, key.Repo, key.Label); err != nil {
			return coreGrant{}, fmt.Errorf("ledger: reading job costs: %w", err)
		}
		if len(runs) > 0 {
			return fromHistory(maxOf(runs), "highest of "+plural(len(runs), "run", "runs")+" with this label"), nil
		}
	}
	if runs, err = l.costRuns(`repo = ?`, key.Repo); err != nil {
		return coreGrant{}, fmt.Errorf("ledger: reading job costs: %w", err)
	}
	if len(runs) > 0 {
		sort.Float64s(runs)
		return fromHistory(runs[len(runs)/2], "median of "+plural(len(runs), "run", "runs")+" here; this command has not run before"), nil
	}
	return coreGrant{Cores: s.DefaultCores, Source: EstimateDefault, Basis: "no earlier run to go on"}, nil
}

func maxOf(xs []float64) float64 {
	m := xs[0]
	for _, x := range xs[1:] {
		m = max(m, x)
	}
	return m
}

// jobCost is one run's measured cost.
type jobCost struct {
	JobID    string
	Key      jobKey
	Run      time.Duration // from admission to the end
	CPU      time.Duration // of every process the job started and waited for
	ExitCode int
}

// RecordJobCost keeps what a run cost, for the next run's estimate.
func (l *Ledger) recordJobCost(c *jobCost) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO job_cost (job_id, repo, command, label, run_ms, cpu_ms, exit_code, ended_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			c.JobID, c.Key.Repo, c.Key.Command, c.Key.Label, c.Run.Milliseconds(), c.CPU.Milliseconds(), c.ExitCode, l.wallText())
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: recording the cost of job %s: %w", c.JobID, err)
	}
	return nil
}

// thisJob is the detached job this process is, once EnterJob has run: its
// record, its ledger connection, and its place in the core budget.
var thisJob struct {
	mu     sync.Mutex
	job    *Job
	ledger *Ledger
	key    jobKey

	leaseID  int64  // the "sys:cores" lease, waiting or held
	leaving  bool   // the process is being stopped
	lease    *Lease // once admitted
	admitted time.Time
	cpuThen  time.Duration // child CPU time at admission
}

// AdmitJobArgs is what a detached job's process knows about its own work
// when it asks to start.
type AdmitJobArgs struct {
	// Declared is what the job declares it needs: -needs on an ad-hoc
	// command, or the largest [needs:] among the rules it will run. Only
	// its CPU part is used.
	Declared CapacityNeeds
	Priority int // -priority: its standing in the queue
}

// AdmitJob is called by a detached job's process before it runs anything.
// It waits until the machine's core budget has room for the job, saying
// in the job's log why it waits. In a process that is not a detached job
// it does nothing. It never fails the job: if the ledger cannot be used,
// it says so and lets the job run.
func AdmitJob(args *AdmitJobArgs) {
	thisJob.mu.Lock()
	job, ledger := thisJob.job, thisJob.ledger
	done := thisJob.leaseID != 0
	thisJob.mu.Unlock()
	if job == nil || ledger == nil || done {
		return
	}
	if err := admitJob(job, ledger, args); err != nil {
		fmt.Fprintf(os.Stderr, "cv: job %s runs without a reservation of cores: %v\n", job.ID, err)
	}
}

func admitJob(job *Job, ledger *Ledger, args *AdmitJobArgs) error {
	settings, err := LoadAdmissionSettings()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cv: %v; using the default admission settings\n", err)
	}
	key := jobKeyOf(job)

	declared := args.Declared.CPUCores
	if declared <= 0 && args.Declared.CPUPct > 0 {
		declared = settings.Cores * args.Declared.CPUPct / 100
	}
	var grant coreGrant
	parent := ""
	if job.Origin != nil {
		parent = job.Origin.ParentJob
	}
	if parent != "" && parent != job.ID {
		if running, err := jobIsRunningWithLedger(ledger, parent); err == nil && running {
			// Its parent is waiting on it, or running beside it, inside
			// a reservation already made. Queueing it behind its parent
			// could wait for ever.
			grant = coreGrant{Source: EstimateParent, Basis: "runs inside job " + parent + ", on its reservation"}
		}
	}
	if grant.Source == "" {
		if grant, err = ledger.estimateJob(key, declared, settings); err != nil {
			return err
		}
		if grant.Source == EstimateDeclared {
			grant.Basis = "needs cpu=" + formatCores(declared)
		}
	}

	// The settings and loadmon are read again every few seconds of a
	// wait, so a change of budget reaches the jobs already queued.
	settingsAt := time.Now()
	source := NewLoadmonSource()
	var brake string
	var brakeAt time.Time
	saidUnavailable := false
	estimatedAt := time.Now()
	queued := time.Now()
	var said string
	var saidAt time.Time

	lease, granted, err := ledger.acquireCores(&acquireCoresArgs{
		LeaseRequest: LeaseRequest{
			Priority: args.Priority,
			Owner:    fmt.Sprintf("job %s in %s", job.ID, job.Dir),
			JobID:    job.ID,
		},
		Grant: grant,
		Settings: func() *AdmissionSettings {
			if time.Since(settingsAt) >= admissionRefresh {
				settingsAt = time.Now()
				if s, err := LoadAdmissionSettings(); err == nil {
					settings = s
				}
			}
			return settings
		},
		Brake: func() string {
			if !brakeAt.IsZero() && time.Since(brakeAt) < admissionRefresh {
				return brake
			}
			brakeAt = time.Now()
			reading, _ := source.Read()
			if !reading.Available && !saidUnavailable {
				saidUnavailable = true
				fmt.Fprintf(os.Stderr, "%s%s; admitting job %s on the core budget alone\n", loadmonAbsentNote, source.Endpoint(), job.ID)
			}
			brake = reading.Brake
			return brake
		},
		Estimate: func() *coreGrant {
			// A burst of the same new work queues before any of it has
			// been measured. As the first runs end, the rest take their
			// measured cost in place of the default.
			if grant.Source != EstimateDefault && grant.Source != EstimateHistory {
				return nil
			}
			if time.Since(estimatedAt) < admissionRefresh {
				return nil
			}
			estimatedAt = time.Now()
			fresh, err := ledger.estimateJob(key, 0, settings)
			if err != nil {
				return nil
			}
			return &fresh
		},
		Enqueued: func(id int64) {
			thisJob.mu.Lock()
			thisJob.leaseID = id
			thisJob.mu.Unlock()
		},
		Leaving: func() bool {
			thisJob.mu.Lock()
			defer thisJob.mu.Unlock()
			return thisJob.leaving
		},
		Waiting: func(reason string) {
			if reason == said || (said != "" && time.Since(saidAt) < queueNoticeInterval) {
				return
			}
			said, saidAt = reason, time.Now()
			fmt.Fprintf(os.Stderr, "%s%s queued: %s\n", queuedNotePrefix, job.ID, reason)
		},
	})
	if err != nil {
		return err
	}
	if said != "" {
		how := ""
		if granted.Forced {
			how = fmt.Sprintf(", although it does not fit: nothing had been admitted for %s", admissionStallAfter)
		}
		fmt.Fprintf(os.Stderr, "%s%s admitted after %s on %s (%s)%s\n", queuedNotePrefix, job.ID,
			time.Since(queued).Round(time.Second), coresText(granted.Cores), granted.Source, how)
	}
	cpu, _ := childCPUTime()
	thisJob.mu.Lock()
	thisJob.key = key
	thisJob.lease = lease
	thisJob.admitted = time.Now()
	thisJob.cpuThen = cpu
	thisJob.mu.Unlock()
	return nil
}

// The lines admission writes to a job's log start with these.
const (
	queuedNotePrefix  = "cv: job "
	loadmonAbsentNote = "cv: loadmon unavailable at "
)

// leaveAdmission ends the job's place in the core budget as the job's
// process ends, and with record set keeps what the run cost.
func leaveAdmission(exitCode int, record bool) {
	thisJob.mu.Lock()
	thisJob.leaving = true
	job, ledger, lease, leaseID := thisJob.job, thisJob.ledger, thisJob.lease, thisJob.leaseID
	key, admitted, cpuThen := thisJob.key, thisJob.admitted, thisJob.cpuThen
	thisJob.mu.Unlock()
	if ledger == nil || leaseID == 0 {
		return
	}
	if lease == nil {
		_ = ledger.End(leaseID) // still queued: it leaves the queue
		return
	}
	if cpu, ok := childCPUTime(); ok && record {
		_ = ledger.recordJobCost(&jobCost{
			JobID:    job.ID,
			Key:      key,
			Run:      time.Since(admitted),
			CPU:      cpu - cpuThen,
			ExitCode: exitCode,
		})
	}
	_ = lease.Release()
}

// WatchJobQueue reports, until stop is called, on job id's wait for
// cores: queued is called with the reason when the job is first seen
// queued, and again, at most once a minute, when the reason has changed;
// admitted is called once if the job then starts, with how long it was
// queued. A cv -wait uses it to say why nothing is happening yet.
func WatchJobQueue(id string, queued func(reason string), admitted func(waited time.Duration)) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ledger, err := OpenLedger("")
		if err != nil {
			return
		}
		defer ledger.Close()
		var said string
		var saidAt time.Time
		for {
			adm, err := ledger.JobAdmission(id)
			switch {
			case err != nil || adm == nil:
			case adm.Queued:
				if running, err := jobIsRunningWithLedger(ledger, id); err != nil || !running {
					break // its process has gone; the wait is about to end
				}
				if adm.Reason != "" && adm.Reason != said && (said == "" || time.Since(saidAt) >= queueNoticeInterval) {
					said, saidAt = adm.Reason, time.Now()
					queued(adm.Reason)
				}
			default:
				if said != "" {
					admitted(time.Duration(adm.WaitedMS) * time.Millisecond)
				}
				return
			}
			select {
			case <-done:
				return
			case <-time.After(queueWatchInterval):
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}
