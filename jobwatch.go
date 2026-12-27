// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// The job watch (cv -watch-jobs): where every detached job stands, said
// again whenever it changes. It is what cv-jobfacts publishes
// (docs/design/job-facts.md).
//
// It is a level, not a stream of events. Each look reads what the registry
// and the ledger say now and derives every job's state from that, by the
// same rule the status commands use (jobStandingIn). Nothing is inferred
// from the order ids were handed out in, or from a directory appearing: a
// job that was resumed, a job that appeared late and a job whose record was
// removed are all just what the next look finds.
//
// What it says of a job is an ending only with proof of whose ending it is:
// the job's uid, which the ledger wrote when it gave out the id and the
// record must repeat, and the attempt, which is the ledger's count of the
// job's launches and which the result must name. Anything short of that is
// said as what it is (unstarted, interrupted, unreadable) and never as done,
// failed or cancelled.
//
// It only reads. It opens the ledger read-only, so it creates nothing and
// migrates nothing; it sends no notice, starts no job that was never
// launched and holds nobody's place. A watcher that changed what it watched
// would make the answer depend on who was looking.

// A JobFact is where one job stands. It says nothing of what the job runs:
// no command, directory, environment or log.
type JobFact struct {
	ID int64 `json:"id"`
	// UID names this job and no other, for as long as it exists and after:
	// the ledger's own, for a job whose id the ledger reserved. Two jobs
	// under one id (a registry that was replaced) have different uids. It
	// is empty only for a job that is unreadable.
	UID string `json:"uid"`
	// Attempt is which launch of the job the state is true of: the count of
	// its launches in the ledger. done, failed and cancelled are how that
	// launch ended, and are never said of another.
	Attempt int `json:"attempt"`
	// State is running, done, failed, cancelled or interrupted, as the
	// status commands say; or unstarted (it has a record and no launch) or
	// unreadable (its record or its result is there and cannot be
	// believed: Why says what).
	State    JobState `json:"state"`
	ExitCode int      `json:"exit_code"`
	Label    string   `json:"label,omitempty"`
	Created  int64    `json:"created"`            // ms since 1970
	Finished int64    `json:"finished,omitempty"` // ms since 1970, 0 unless done or failed
	Why      string   `json:"why,omitempty"`
}

// A JobGone is a job the ledger knows of that the registry no longer has
// (cv -clean-jobs removed it, or it never got a record): its id, the uid
// the ledger reserved the id with ("" for an id from before ids were
// reserved), and how many times it was launched. It is what lets a reader
// that saw the job end tell whether that was the job's last launch.
type JobGone struct {
	ID      int64  `json:"id"`
	UID     string `json:"uid,omitempty"`
	Attempt int    `json:"attempt"`
}

// A JobSighting is one line of the watch. At is when the look began, in ms
// since 1970: every fact in it, or in the last sighting that had Jobs, was
// true at some moment after At. Jobs is every job cv has, by id; it is
// absent when nothing has changed since it was last sent. Gone is the
// newest jobGoneKept jobs the ledger knows and the registry does not have,
// by id, absent likewise. Error says why this look could not be made, and
// then the line says nothing of the jobs.
type JobSighting struct {
	At    int64      `json:"at"`
	Jobs  *[]JobFact `json:"jobs,omitempty"`
	Gone  *[]JobGone `json:"gone,omitempty"`
	Error string     `json:"error,omitempty"`
}

const (
	// How often the watch looks.
	jobWatchEvery = 500 * time.Millisecond
	// How often a look derives every job again from nothing, instead of
	// trusting what it derived before for the jobs that have ended. It
	// bounds how long a change that neither the ledger nor the registry
	// shows can go unseen: a result edited by hand.
	jobWatchAfresh = 10 * time.Minute
	// A listing of the registry is trusted while the registry's
	// modification time stands, unless it was taken within this long of
	// that time: a job added in the same tick of the file system's clock
	// would not move it.
	jobListSettle = 2 * time.Second
	// How many of the jobs the registry no longer has are said (Gone): the
	// newest. cv-jobfacts keeps the endings of that many.
	jobGoneKept = 5000
)

// JobUID is the uid of a job from before the ledger reserved ids: its id
// and its creation time, which is written once and kept through every
// resume. A job whose id was reserved has the ledger's uid instead.
func JobUID(id string, created time.Time) string {
	return id + "-" + strconv.FormatInt(created.UnixNano(), 36)
}

// isEnding is a state a launch stays in.
func isEnding(s JobState) bool { return s == JobDone || s == JobFailed || s == JobCancelled }

// A listedJob is a directory of the registry with a job's id for a name.
type listedJob struct {
	id   uint64
	info os.FileInfo
}

// A keptFact is an ending the watch derived, and the directory it was
// derived from.
type keptFact struct {
	fact JobFact
	dir  os.FileInfo
}

// jobWatcher makes the looks.
//
// It remembers the endings it derived, and nothing else: a job that is
// running, unstarted, interrupted or unreadable is derived again at every
// look. An ending is the ending of one launch of one job, so what it
// remembers stands until the job is launched again, which the ledger shows
// (a lease above the last one seen), or its directory is replaced, which
// the registry shows (it is listed again, and the directory is not the one
// the ending was read from).
//
// All of it is forgotten when the ledger or the registry is not the one it
// was read from: the file or directory at the path is another (it was
// replaced, or removed and made again). The watcher keeps both open, so a
// new one cannot be given the old one's place in the file system.
type jobWatcher struct {
	home       string
	ledgerPath string

	ledger     *Ledger
	ledgerInfo os.FileInfo // the file the connection reads
	homeDir    *os.File    // the registry, held open so that it stays itself
	homeInfo   os.FileInfo

	kept         map[uint64]keptFact
	lastLease    int64
	launches     map[uint64]int    // every job's launches, up to lastLease
	reserved     map[uint64]string // every reserved id's uid, up to lastReserved
	lastReserved uint64
	counted      bool // launches and reserved have been read in full

	listed    []listedJob
	listedMod time.Time
	listedAt  time.Time
	haveList  bool
}

func (w *jobWatcher) close() {
	w.forget()
	if w.ledger != nil {
		w.ledger.Close()
		w.ledger, w.ledgerInfo = nil, nil
	}
	if w.homeDir != nil {
		w.homeDir.Close()
		w.homeDir, w.homeInfo = nil, nil
	}
}

// forget drops everything derived from the ledger and the registry.
func (w *jobWatcher) forget() {
	w.kept, w.launches, w.reserved = nil, nil, nil
	w.lastLease, w.lastReserved, w.counted = 0, 0, false
	w.listed, w.haveList = nil, false
}

// same reports whether the registry and the ledger at their paths are the
// ones this watcher has open, opening each if it has none. When either is
// another, everything derived is forgotten and both are opened again.
// noLedger and noHome say that one is not there, which is not an error.
func (w *jobWatcher) same() (noHome, noLedger bool, err error) {
	hfi, err := os.Stat(w.home)
	switch {
	case errors.Is(err, os.ErrNotExist):
		noHome = true
	case err != nil:
		return false, false, fmt.Errorf("reading the job registry: %w", err)
	case !hfi.IsDir():
		return false, false, fmt.Errorf("reading the job registry: %s is not a directory", w.home)
	}
	lfi, err := os.Stat(w.ledgerPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		noLedger = true
	case err != nil:
		return false, false, fmt.Errorf("ledger: %w", err)
	}
	if w.homeDir != nil && (noHome || !os.SameFile(w.homeInfo, hfi)) ||
		w.ledger != nil && (noLedger || !os.SameFile(w.ledgerInfo, lfi)) {
		w.close()
	}
	if w.homeDir == nil && !noHome {
		dir, err := os.Open(w.home)
		if err != nil {
			return false, false, fmt.Errorf("reading the job registry: %w", err)
		}
		info, err := dir.Stat()
		if err != nil {
			dir.Close()
			return false, false, fmt.Errorf("reading the job registry: %w", err)
		}
		w.homeDir, w.homeInfo = dir, info
		w.forget()
	}
	if w.ledger == nil && !noLedger {
		ledger, err := OpenLedgerReadOnly(w.ledgerPath)
		if err != nil {
			return false, false, err
		}
		// The connection is open on whatever was at the path when it was
		// made. That is the file found above only if it is still there.
		after, err := os.Stat(w.ledgerPath)
		if err != nil || !os.SameFile(lfi, after) {
			ledger.Close()
			return false, false, errors.New("ledger: it was replaced while it was being opened")
		}
		w.ledger, w.ledgerInfo = ledger, lfi
		w.forget()
	}
	return noHome, noLedger, nil
}

// list returns the directories of the registry that have an id for a name,
// lowest first.
//
// again is false when the listing is the one the last look had: the
// registry has not changed since, so no directory in it was added, removed
// or replaced.
func (w *jobWatcher) list(now time.Time, afresh bool) (jobs []listedJob, again bool, err error) {
	fi, err := w.homeDir.Stat()
	if err != nil {
		return nil, false, err
	}
	mod := fi.ModTime()
	if !afresh && w.haveList && mod.Equal(w.listedMod) && w.listedAt.Sub(mod) > jobListSettle {
		return w.listed, false, nil
	}
	// Read through the handle: the directory this watcher has open, not
	// whatever is at the path now.
	if _, err := w.homeDir.Seek(0, io.SeekStart); err != nil {
		return nil, false, err
	}
	entries, err := w.homeDir.ReadDir(-1)
	if err != nil {
		return nil, false, err
	}
	jobs = make([]listedJob, 0, len(entries))
	for _, e := range entries {
		n, err := strconv.ParseUint(e.Name(), 10, 63)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != e.Name() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // removed since it was listed
		}
		if err != nil {
			return nil, false, err
		}
		if info.IsDir() {
			jobs = append(jobs, listedJob{n, info})
		}
	}
	slices.SortFunc(jobs, func(a, b listedJob) int { return cmp.Compare(a.id, b.id) })
	w.listed, w.listedMod, w.listedAt, w.haveList = jobs, mod, now, true
	return jobs, true, nil
}

// look returns every job cv has, by id, and the newest of those it no
// longer has. afresh derives each from nothing. An error means the registry
// or the ledger could not be read, and says nothing of the jobs: a job is
// never left out because of one.
func (w *jobWatcher) look(now time.Time, afresh bool) ([]JobFact, []JobGone, error) {
	noHome, noLedger, err := w.same()
	if err != nil {
		return nil, nil, err
	}
	var listed []listedJob
	relisted := false
	if !noHome {
		if listed, relisted, err = w.list(now, afresh); err != nil {
			return nil, nil, fmt.Errorf("reading the job registry: %w", err)
		}
	}
	if noLedger {
		if len(listed) > 0 {
			// Job directories and no ledger: nothing says which launch any
			// of them is in, or whether they are this registry's at all.
			return nil, nil, fmt.Errorf("ledger: %s: %w, and the registry has %d job directories", w.ledgerPath, errNoLedger, len(listed))
		}
		return []JobFact{}, []JobGone{}, nil
	}
	if afresh {
		w.kept, w.launches, w.reserved = nil, nil, nil
		w.lastLease, w.lastReserved, w.counted = 0, 0, false
	}
	// The newest lease is read first: a launch made while this look is
	// under way is then newer than what the look remembers, and the next
	// look derives that job again. The registry was listed before that, so
	// the id of every directory listed is already reserved.
	since := w.lastLease
	if !w.counted {
		// Nothing is remembered, so which jobs were launched since is not
		// wanted: every job is derived.
		since = -1
	}
	sight, err := w.ledger.jobLeaseSight(since)
	if err != nil {
		return nil, nil, err
	}
	if w.launches == nil {
		w.launches, w.reserved = map[uint64]int{}, map[uint64]string{}
	}
	if !w.counted || sight.top > since {
		counts := map[uint64]int{}
		if err := w.ledger.jobLaunchCounts(max(since, 0), sight.top, counts); err != nil {
			return nil, nil, err
		}
		for id, n := range counts {
			w.launches[id] += n
		}
	}
	if err := w.ledger.jobReservationsAfter(w.lastReserved, w.reserved); err != nil {
		return nil, nil, err
	}
	for id := range w.reserved {
		w.lastReserved = max(w.lastReserved, id)
	}
	kept := make(map[uint64]keptFact, len(w.kept))
	out := make([]JobFact, 0, len(listed))
	has := make(map[uint64]bool, len(listed))
	for _, l := range listed {
		k, known := w.kept[l.id]
		if known && !sight.live[l.id] && !sight.launched[l.id] && w.launches[l.id] == k.fact.Attempt &&
			(!relisted || os.SameFile(k.dir, l.info) && k.dir.ModTime().Equal(l.info.ModTime())) {
			kept[l.id] = k
			out = append(out, k.fact)
			has[l.id] = true
			continue
		}
		path := filepath.Join(w.home, strconv.FormatUint(l.id, 10))
		before, statErr := os.Stat(path)
		fact, is, err := w.derive(l.id)
		if err != nil {
			return nil, nil, err
		}
		if !is {
			// A directory whose record is not written yet, or one that
			// lost the race for its submission: not a job. It is looked
			// at again every time, so it is one as soon as it is.
			continue
		}
		if isEnding(fact.State) && statErr == nil {
			// Remembered only if the directory stood still while it was
			// read: the ending is then this directory's, as it is now.
			if after, err := os.Stat(path); err == nil && os.SameFile(before, after) && before.ModTime().Equal(after.ModTime()) {
				kept[l.id] = keptFact{fact, after}
			}
		}
		out = append(out, fact)
		has[l.id] = true
	}
	w.kept, w.lastLease, w.counted = kept, sight.top, true

	// Every id the ledger knows and no job has.
	var ids []uint64
	for id := range w.reserved {
		if !has[id] {
			ids = append(ids, id)
		}
	}
	for id := range w.launches {
		if _, reserved := w.reserved[id]; !reserved && !has[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > jobGoneKept {
		ids = ids[len(ids)-jobGoneKept:]
	}
	gone := make([]JobGone, 0, len(ids))
	for _, id := range ids {
		gone = append(gone, JobGone{ID: int64(id), UID: w.reserved[id], Attempt: w.launches[id]})
	}
	return out, gone, nil
}

// derive reads one job. is false means the directory holds no job (yet).
func (w *jobWatcher) derive(id uint64) (fact JobFact, is bool, err error) {
	name := strconv.FormatUint(id, 10)
	dir := filepath.Join(w.home, name)
	fact.ID = int64(id)
	unreadable := func(why string) (JobFact, bool, error) {
		// It says nothing of which job is here, so it carries no uid: the
		// ledger's uid for the id names the job the ledger gave it to,
		// which this directory may not be.
		fact.UID, fact.State, fact.Why = "", jobUnreadable, why
		fact.ExitCode, fact.Finished = 0, 0
		return fact, true, nil
	}
	// Only what a fact needs: the record also holds the job's whole
	// environment.
	var job struct {
		ID         string    `json:"id"`
		UID        string    `json:"uid"`
		Created    time.Time `json:"created"`
		Submission string    `json:"submission"`
		Label      string    `json:"label"`
	}
	record, err := os.ReadFile(filepath.Join(dir, "job.json"))
	if errors.Is(err, os.ErrNotExist) {
		return JobFact{}, false, nil
	}
	if err != nil {
		// A record that is there and cannot be read is not a job that is
		// gone: the look fails, and says nothing of any job.
		return JobFact{}, false, fmt.Errorf("reading job %s: %w", name, err)
	}
	if json.Unmarshal(record, &job) != nil {
		return unreadable("its record is not JSON")
	}
	fact.Label = job.Label
	if !job.Created.IsZero() {
		fact.Created = job.Created.UnixMilli()
	}
	if job.ID != name {
		return unreadable(fmt.Sprintf("its record names job %.20q", job.ID))
	}
	// Whose job this is. The ledger wrote a uid when it gave out the id;
	// the record of the job it gave it to says the same one.
	switch reserved, known := w.reserved[id]; {
	case known && job.UID != reserved:
		return unreadable("its record is not that of the job the ledger gave this id to")
	case !known && job.UID != "":
		return unreadable("the ledger has no record of giving out its id")
	case !known && job.Created.IsZero():
		return unreadable("its record does not say when it was created")
	case known:
		fact.UID = reserved
	default:
		fact.UID = JobUID(job.ID, job.Created)
	}
	if job.Submission != "" {
		owner, err := w.ledger.submissionOwnerRead(job.Submission)
		if err != nil {
			return JobFact{}, false, err
		}
		if owner != job.ID {
			return JobFact{}, false, nil
		}
	}
	stand, err := jobStandingIn(w.ledger, dir, job.ID)
	if err != nil {
		return JobFact{}, false, err
	}
	fact.Attempt, fact.State = stand.Attempt, stand.State
	switch {
	case stand.State == jobUnreadable:
		uid := fact.UID
		fact, is, err = unreadable(stand.Why)
		// Which job it is is known; what cannot be read is how it stands.
		fact.UID = uid
		return fact, is, err
	case isEnding(stand.State) && stand.Attempt < 1:
		uid := fact.UID
		fact, is, err = unreadable("it has an ending and the ledger has no launch of it")
		fact.UID = uid
		return fact, is, err
	case stand.State == JobDone || stand.State == JobFailed:
		fact.ExitCode = stand.Result.ExitCode
		fact.Finished = stand.Result.Finished.UnixMilli()
	}
	return fact, true, nil
}

// WatchJobs writes a JobSighting to out as a line of JSON at every look,
// until ctx ends or out can no longer be written. The first line, and every
// line after a change, carries every job.
func WatchJobs(ctx context.Context, out io.Writer) error {
	return watchJobs(ctx, out, jobWatchEvery, jobWatchAfresh)
}

func watchJobs(ctx context.Context, out io.Writer, every, afreshEvery time.Duration) error {
	home, err := JobsHome()
	if err != nil {
		return err
	}
	ledgerPath, err := LedgerFile()
	if err != nil {
		return err
	}
	w := &jobWatcher{home: home, ledgerPath: ledgerPath}
	defer w.close()
	enc := json.NewEncoder(out)
	var (
		sent       []JobFact
		sentGone   []JobGone
		everSent   bool
		lastAfresh time.Time
	)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		now := time.Now()
		afresh := lastAfresh.IsZero() || now.Sub(lastAfresh) >= afreshEvery
		line := JobSighting{At: now.UnixMilli()}
		facts, gone, err := w.look(now, afresh)
		switch {
		case err != nil:
			line.Error = err.Error()
			// Whatever was wrong, the next look opens the ledger and the
			// registry again and derives every job from nothing, and its
			// line carries them all: a reader that could not be told of
			// this look is told everything by the next.
			w.close()
			everSent = false
		default:
			if !everSent || !slices.Equal(facts, sent) {
				line.Jobs = &facts
			}
			if !everSent || !slices.Equal(gone, sentGone) {
				line.Gone = &gone
			}
		}
		if err == nil && afresh {
			lastAfresh = now
		}
		if err := enc.Encode(line); err != nil {
			return err
		}
		if err == nil {
			sent, sentGone, everSent = facts, gone, true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
