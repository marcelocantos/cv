// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What these tests hold cv to (docs/design/job-facts.md, "Whose ending"):
// an ending is said only of the job and the launch it is the ending of,
// whatever was missed, paused, cleaned, replaced or damaged in between, and
// an id is one job's for good.

// A testWatcher is a watcher over the test's own state home. Each look is
// an hour after the last, so that a listing is trusted until the registry
// changes, as a watch left alone for a while trusts its own.
type testWatcher struct {
	*jobWatcher
	later time.Time
}

func newTestWatcher(t *testing.T) *testWatcher {
	t.Helper()
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := LedgerFile()
	if err != nil {
		t.Fatal(err)
	}
	w := &testWatcher{&jobWatcher{home: home, ledgerPath: ledger}, time.Now()}
	t.Cleanup(w.close)
	return w
}

func (w *testWatcher) sees(t *testing.T) ([]JobFact, []JobGone) {
	t.Helper()
	w.later = w.later.Add(time.Hour)
	facts, gone, err := w.look(w.later, false)
	if err != nil {
		t.Fatal(err)
	}
	return facts, gone
}

// says is the fact the watch has for a job, which must be there.
func (w *testWatcher) says(t *testing.T, id string) JobFact {
	t.Helper()
	facts, _ := w.sees(t)
	f, ok := factOf(facts, id)
	if !ok {
		t.Fatalf("the watch has no job %s; it has %+v", id, facts)
	}
	return f
}

func gated(cv, dir, label string) *StartJobArgs {
	return &StartJobArgs{
		Exe:   cv,
		Dir:   dir,
		Args:  []string{"--", "sh", "-c", "while [ ! -e go ]; do sleep 0.02; done; exit $(cat go)"},
		Env:   os.Environ(),
		Label: label,
	}
}

// Finding 1 of review round 2. A launcher that has its id and has not yet
// made its directory can pause for as long as it likes: the id is its own.
// Before ids were reserved in the ledger, another job that came, ran and
// was cleaned away in that pause had the same id, and the paused launcher's
// job then found "its" launch already made and never ran.
func TestAPausedLauncherKeepsItsID(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	for _, submission := range []bool{false, true} {
		reserved, release := make(chan uint64, 1), make(chan struct{})
		// Only the first launcher pauses; the one that comes in the pause
		// must not wait for it.
		var paused atomic.Bool
		afterJobIDReserved = func(id uint64) {
			if paused.CompareAndSwap(false, true) {
				reserved <- id
				<-release
			}
		}
		type started struct {
			job *Job
			err error
		}
		dirA := t.TempDir()
		done := make(chan started, 1)
		go func() {
			args := gated(cv, dirA, "paused")
			if submission {
				args.Submission = NewSubmissionKey()
			}
			job, err := detachedTestJob(t, args)
			done <- started{job, err}
		}()
		idA := <-reserved
		// A fatal assertion in the intervening launch must also release the paused one.
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
				<-done
				afterJobIDReserved = nil
			}
		})

		// In the pause: another job is submitted, runs, ends and is cleaned.
		dirB := t.TempDir()
		b := gatedJob(t, cv, dirB, "between", submission)
		if st := end(t, cv, dirB, b.ID, 0); st.State != JobDone {
			t.Fatalf("job %s ended %s, want done", b.ID, st.State)
		}
		if err := RemoveJob(b.ID); err != nil {
			t.Fatal(err)
		}

		close(release)
		a := <-done
		afterJobIDReserved = nil
		if a.err != nil {
			t.Fatal(a.err)
		}
		if a.job.ID != strconv.FormatUint(idA, 10) {
			t.Fatalf("the paused launcher reserved id %d and its job is %s", idA, a.job.ID)
		}
		if a.job.ID == b.ID {
			t.Fatalf("two jobs were given id %s: one paused after taking it, the other came and was cleaned in the pause", b.ID)
		}
		if a.job.UID == "" || a.job.UID == b.UID {
			t.Fatalf("the jobs' uids are %q and %q", a.job.UID, b.UID)
		}
		// It ran, as itself: a job taken for the other is never started.
		if st := end(t, cv, dirA, a.job.ID, 7); st.State != JobFailed || st.ExitCode != 7 {
			t.Fatalf("job %s ended %s (exit %d), want its own result: failed, exit 7", a.job.ID, st.State, st.ExitCode)
		}
		for _, id := range []string{a.job.ID, b.ID} {
			if n := launchesOf(t, id); n != 1 {
				t.Fatalf("job %s was launched %d times, want 1", id, n)
			}
		}
	}
}

// Reservations are one transaction each: launchers that reserve at the
// same moment, from separate connections, all get ids of their own, and
// none below an id that a registry older than the ledger already has.
func TestReservedIDsAreDistinctAndAboveEveryIDUsed(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	const launchers, each = 8, 25
	ids := make(chan uint64, launchers*each)
	var wg sync.WaitGroup
	for range launchers {
		wg.Go(func() {
			for range each {
				id, uid, err := reserveJobID(40)
				if err != nil || !strings.HasPrefix(uid, strconv.FormatUint(id, 10)+"-") {
					t.Errorf("reserving: id %d, uid %q, %v", id, uid, err)
					return
				}
				ids <- id
			}
		})
	}
	wg.Wait()
	close(ids)
	seen := map[uint64]bool{}
	for id := range ids {
		if seen[id] || id <= 40 {
			t.Fatalf("id %d was given twice, or is not above 40, the highest id a directory had", id)
		}
		seen[id] = true
	}
	if len(seen) != launchers*each {
		t.Fatalf("%d ids reserved, want %d", len(seen), launchers*each)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.db.Exec(`DELETE FROM job_id`); err == nil {
		t.Fatal("a reservation could be deleted")
	}
	if _, err := l.db.Exec(`UPDATE job_id SET uid = 'x'`); err == nil {
		t.Fatal("a reservation could be changed")
	}
}

// Finding 5. A look that reads a job's files and then finds it launched
// again says the new launch, not the old launch's ending under the new
// launch's number: "attempt 2, failed, exit 1" never happened.
func TestALookThatStraddlesALaunchReadsAgain(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 1)
	w := newTestWatcher(t)
	if f := w.says(t, job.ID); f.State != JobFailed || f.Attempt != 1 || f.ExitCode != 1 {
		t.Fatalf("after attempt 1 failed the watch says %+v", f)
	}
	// The next look is afresh, so that it reads the files; between that
	// and its second question of the ledger, the job is resumed.
	if err := os.Remove(filepath.Join(dir, "go")); err != nil {
		t.Fatal(err)
	}
	var resumed atomic.Bool
	betweenStandingReads = func(id string) {
		if resumed.CompareAndSwap(false, true) {
			if err := ResumeJob(cv, id, false); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { betweenStandingReads = nil }()
	facts, _, err := w.look(w.later.Add(time.Hour), true)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := factOf(facts, job.ID)
	if f.State != JobRunning || f.Attempt != 2 || f.ExitCode != 0 || f.Finished != 0 {
		t.Fatalf("a look that straddled the resume says %+v; attempt 2 is running, and only attempt 1 failed", f)
	}
	betweenStandingReads = nil
	end(t, cv, dir, job.ID, 0)
	if f := w.says(t, job.ID); f.State != JobDone || f.Attempt != 2 {
		t.Fatalf("after attempt 2 passed the watch says %+v", f)
	}
}

// Finding 5, the other half: a result is the ending of the launch that
// wrote it. A launch that was claimed in the ledger and got no further (its
// launcher died before clearing the last launch's files) is not how the
// last one ended.
func TestAResultIsNotALaterLaunchsEnding(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 1)
	var res jobResult
	jd, err := jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := readJSONFile(filepath.Join(jd, "result"), &res); err != nil || res.Attempt != 1 || res.LeaseID == 0 {
		t.Fatalf("the result is %+v (%v), want it to name attempt 1 and its lease", res, err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool(job.ID), Owner: "a launcher that died", Token: newToken(), JobID: job.ID, Attempt: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.End(lease); err != nil {
		t.Fatal(err)
	}
	l.Close()
	f := newTestWatcher(t).says(t, job.ID)
	if f.State != JobInterrupted || f.Attempt != 2 || f.ExitCode != 0 {
		t.Fatalf("with attempt 1's result on disk and attempt 2 claimed, the watch says %+v; attempt 2 has no ending", f)
	}
	st, err := JobStatusOf(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != JobInterrupted {
		t.Fatalf("cv -status says %s (exit %d); attempt 2 has no ending", st.State, st.ExitCode)
	}
}

// Finding 2, in cv: a job the registry no longer has is still said, with
// how many times it was launched, so that whoever saw one of its launches
// end can tell whether that was the last.
func TestACleanedJobIsSaidWithItsLaunches(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 1)
	w := newTestWatcher(t)
	failed := w.says(t, job.ID)
	if _, gone := w.sees(t); len(gone) != 0 {
		t.Fatalf("with every job in the registry the watch says these are gone: %+v", gone)
	}
	if err := os.Remove(filepath.Join(dir, "go")); err != nil {
		t.Fatal(err)
	}
	if err := ResumeJob(cv, job.ID, false); err != nil {
		t.Fatal(err)
	}
	end(t, cv, dir, job.ID, 0)
	if err := RemoveJob(job.ID); err != nil {
		t.Fatal(err)
	}
	facts, gone := w.sees(t)
	if _, ok := factOf(facts, job.ID); ok {
		t.Fatalf("the watch still has job %s, whose record was removed", job.ID)
	}
	want := JobGone{ID: failed.ID, UID: failed.UID, Attempt: 2}
	if !slices.Equal(gone, []JobGone{want}) {
		t.Fatalf("the watch says these are gone: %+v, want %+v", gone, want)
	}
}

// replace moves everything in the state home aside, as a registry that is
// wiped and started again.
func replaceState(t *testing.T, state string) {
	t.Helper()
	old := filepath.Join(state, "old-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "old-") {
			continue
		}
		if err := os.Rename(filepath.Join(state, e.Name()), filepath.Join(old, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// Finding 6, in cv. A registry and ledger that are replaced are another
// registry: what the watch remembered of the old one's jobs says nothing of
// the jobs that now have their ids.
func TestAReplacedRegistryIsReadAgain(t *testing.T) {
	cv := buildCV(t)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := t.TempDir()
	old := gatedJob(t, cv, dir, "old", false)
	end(t, cv, dir, old.ID, 0)
	w := newTestWatcher(t)
	passed := w.says(t, old.ID)
	if passed.State != JobDone {
		t.Fatalf("the watch says %+v", passed)
	}
	if again := w.says(t, old.ID); again != passed {
		t.Fatalf("a second look says %+v", again)
	}

	replaceState(t, state)
	dir = t.TempDir()
	fresh := gatedJob(t, cv, dir, "new", false)
	if fresh.ID != old.ID {
		t.Fatalf("the new registry's first job is %s, want the id the old one's had, %s", fresh.ID, old.ID)
	}
	f := w.says(t, fresh.ID)
	if f.State != JobRunning || f.UID == passed.UID || f.Label != "new" {
		t.Fatalf("after the registry was replaced the watch says %+v; the old registry's job %s was %+v", f, old.ID, passed)
	}
	end(t, cv, dir, fresh.ID, 5)
	if f := w.says(t, fresh.ID); f.State != JobFailed || f.ExitCode != 5 || f.UID == passed.UID {
		t.Fatalf("the watch says %+v of the new job", f)
	}
}

// Finding 6, the two half-replacements. A job directory that is not the
// one the ledger gave the id to, and a job the ledger never heard of, are
// not said to have ended.
func TestAJobTheLedgerDidNotGiveTheIDToHasNoEnding(t *testing.T) {
	cv := buildCV(t)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 0)
	w := newTestWatcher(t)
	passed := w.says(t, job.ID)
	jd, err := jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Another job's directory under the same id: same id, another uid.
	var record map[string]any
	if err := readJSONFile(filepath.Join(jd, "job.json"), &record); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(state, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	record["uid"] = job.ID + "-another"
	if err := writeJSONFile(filepath.Join(other, "job.json"), record); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(other, "result"), &jobResult{ExitCode: 0, Finished: time.Now(), Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(jd, jd+".was"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, jd); err != nil {
		t.Fatal(err)
	}
	if f := w.says(t, job.ID); f.State != jobUnreadable || f.UID != "" || f.Why == "" {
		t.Fatalf("with another job's directory under id %s the watch says %+v; the job it remembered was %+v", job.ID, f, passed)
	}

	// The job's own directory back, and a ledger that never heard of it.
	if err := os.RemoveAll(jd); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(jd+".was", jd); err != nil {
		t.Fatal(err)
	}
	if f := w.says(t, job.ID); f != passed {
		t.Fatalf("with its own directory back the watch says %+v, want %+v", f, passed)
	}
	for _, name := range []string{"ledger.db", "ledger.db-wal", "ledger.db-shm"} {
		if err := os.Rename(filepath.Join(state, name), filepath.Join(state, "was-"+name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if _, _, err := w.look(w.later.Add(time.Hour), false); err == nil {
		t.Fatal("with job directories and no ledger the watch made a look")
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if f := w.says(t, job.ID); f.State != jobUnreadable || f.UID != "" {
		t.Fatalf("under a ledger that never gave out id %s the watch says %+v", job.ID, f)
	}
}

// Finding 7. What is damaged or incomplete is said as that: it is neither
// left out (a job missing from a look is a job cv no longer has), nor an
// ending, nor "interrupted" (which cvd resumes).
func TestWhatCannotBeReadIsNotAVerdict(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	finished := func() (string, string) {
		t.Helper()
		dir := t.TempDir()
		job := gatedJob(t, cv, dir, "", false)
		end(t, cv, dir, job.ID, 0)
		jd, err := jobDir(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return job.ID, jd
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w := newTestWatcher(t)
	for _, damage := range []struct {
		what string
		do   func(id, dir string)
		// status is whether cv -status can still show the job at all.
		status bool
	}{
		{"a result cut short", func(_, dir string) { write(filepath.Join(dir, "result"), `{"exit_code": 0, "fini`) }, true},
		{"an empty result", func(_, dir string) { write(filepath.Join(dir, "result"), `{}`) }, true},
		{"a result with no time", func(_, dir string) { write(filepath.Join(dir, "result"), `{"exit_code": 0}`) }, true},
		{"a cancelled marker that is not one", func(_, dir string) { write(filepath.Join(dir, "cancelled"), `{"attempt": "x"`) }, true},
		{"a record cut short", func(_, dir string) { write(filepath.Join(dir, "job.json"), `{"id": "`) }, false},
		{"a record naming another job", func(id, dir string) {
			var record map[string]any
			if err := readJSONFile(filepath.Join(dir, "job.json"), &record); err != nil {
				t.Fatal(err)
			}
			record["id"] = id + "0"
			if err := writeJSONFile(filepath.Join(dir, "job.json"), record); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		id, dir := finished()
		if f := w.says(t, id); f.State != JobDone || f.Attempt != 1 {
			t.Fatalf("%s: before the damage the watch says %+v", damage.what, f)
		}
		damage.do(id, dir)
		// Afresh, as the watch is every ten minutes: nothing in the
		// ledger or the registry says a file inside a job was changed.
		facts, _, err := w.look(w.later.Add(time.Hour), true)
		if err != nil {
			t.Fatalf("%s: %v", damage.what, err)
		}
		f, ok := factOf(facts, id)
		if !ok {
			t.Fatalf("%s: the job is missing from the look, as if cv no longer had it", damage.what)
		}
		if f.State != jobUnreadable || f.Why == "" || f.ExitCode != 0 || f.Finished != 0 {
			t.Fatalf("%s: the watch says %+v, want unreadable and why", damage.what, f)
		}
		if !damage.status {
			continue
		}
		st, err := JobStatusOf(id)
		if strings.HasPrefix(damage.what, "a record") {
			continue // the status commands read the record as it is
		}
		if err != nil {
			t.Fatalf("%s: cv -status: %v", damage.what, err)
		}
		if st.State == JobDone || st.State == JobFailed || st.State == JobCancelled || st.Note == "" {
			t.Fatalf("%s: cv -status says %s (note %q), which is a verdict", damage.what, st.State, st.Note)
		}
		// And it is not started again with the interrupted jobs: it may
		// have run to its end.
		resumed, err := ResumeInterrupted(cv, false)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(resumed, id) {
			t.Fatalf("%s: the job was resumed as interrupted", damage.what)
		}
	}

	// A job that was claimed and never launched is unstarted, not
	// interrupted: nothing of it ever ran.
	dieAfterClaiming(t, &StartJobArgs{Exe: cv, Dir: t.TempDir(), Args: []string{"--", "true"}, Env: os.Environ(), Submission: NewSubmissionKey()})
	jobs, err := listJobs(false)
	if err != nil {
		t.Fatal(err)
	}
	unstarted := jobs[len(jobs)-1].ID
	if f := w.says(t, unstarted); f.State != jobUnstarted || f.Attempt != 0 || f.UID == "" {
		t.Fatalf("the watch says %+v of a job that was claimed and never launched", f)
	}
}

// Finding 7: a ledger that cannot be asked whether a job's worker is alive
// has not said that it is dead. The job is not "interrupted"; nothing is
// known of it, and the caller is told so.
func TestALedgerThatCannotBeAskedIsNotADeadWorker(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	defer end(t, cv, dir, job.ID, 0)
	jd, err := jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := jobStandingIn(l, jd, job.ID); err != nil || st.State != JobRunning || st.Attempt != 1 {
		t.Fatalf("a running job stands as %+v (%v)", st, err)
	}
	l.db.Close()
	if st, err := jobStandingIn(l, jd, job.ID); err == nil {
		t.Fatalf("with the ledger closed the job stands as %+v, want an error", st)
	}
	if alive, err := jobWorkerAlive(l, job.ID); err == nil {
		t.Fatalf("with the ledger closed the worker is alive=%v, want an error", alive)
	}
	if waitIsOver(l, job.ID, &JobStatus{State: JobInterrupted}) {
		t.Fatal("a wait ended on a worker that could not be asked after")
	}
}

// treeOf is every file under dir with a digest of its contents.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = sum(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sum(data []byte) string {
	h := sha256.Sum256(data)
	return string(h[:])
}

func userVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open(ledgerDriver, "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// firstSighting runs cv -watch-jobs until it has written one line.
func firstSighting(t *testing.T, cv string) JobSighting {
	t.Helper()
	cmd := exec.Command(cv, "-watch-jobs")
	cmd.Env = os.Environ()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	text, err := bufio.NewReader(out).ReadBytes('\n')
	if err != nil {
		t.Fatalf("cv -watch-jobs wrote no line: %v: %s", err, stderr.String())
	}
	var s JobSighting
	if err := json.Unmarshal(text, &s); err != nil {
		t.Fatalf("line %q: %v", text, err)
	}
	return s
}

// Finding 8. The watch only reads. In a state home with nothing in it, it
// makes nothing: no ledger, no registry. Over a ledger, it changes not one
// byte of it. And a ledger at an older schema is reported, not migrated.
func TestTheWatchWritesNothing(t *testing.T) {
	cv := buildCV(t)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	if s := firstSighting(t, cv); s.Error != "" || s.Jobs == nil || len(*s.Jobs) != 0 || s.Gone == nil || len(*s.Gone) != 0 {
		t.Fatalf("in an empty state home the first line is %+v, want no jobs and no error", s)
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("after cv -watch-jobs an empty state home holds %v (%v); the watch made them", entries, err)
	}

	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 0)
	ledger := filepath.Join(state, "ledger.db")
	before := treeOf(t, state)
	s := firstSighting(t, cv)
	if s.Error != "" || s.Jobs == nil || len(*s.Jobs) != 1 || (*s.Jobs)[0].State != JobDone {
		t.Fatalf("the first line is %+v", s)
	}
	after := treeOf(t, state)
	for name, digest := range before {
		// The -shm file is SQLite's lock table, which every reader marks.
		if strings.HasSuffix(name, "-shm") {
			continue
		}
		if after[name] != digest {
			t.Errorf("cv -watch-jobs changed %s", name)
		}
	}
	for name := range after {
		if _, was := before[name]; !was && !strings.HasPrefix(name, "ledger.db-") {
			t.Errorf("cv -watch-jobs made %s", name)
		}
	}

	// An older ledger: the watch says it cannot read it, and leaves it.
	db, err := sql.Open(ledgerDriver, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 9"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s := firstSighting(t, cv); !strings.Contains(s.Error, "schema 9") || s.Jobs != nil {
		t.Fatalf("over a ledger at schema 9 the first line is %+v, want an error that says so and no jobs", s)
	}
	if v := userVersion(t, ledger); v != 9 {
		t.Fatalf("after cv -watch-jobs the ledger is at schema %d; the watch migrated it", v)
	}
}

// Finding 8, where the old watch wrote most: over a registry whose ledger
// is gone it made a new, empty one, and then said every job in the registry
// had ended as its files said. It makes none, and says that it cannot look.
func TestTheWatchDoesNotMakeALedger(t *testing.T) {
	cv := buildCV(t)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	end(t, cv, dir, job.ID, 0)
	for _, name := range []string{"ledger.db", "ledger.db-wal", "ledger.db-shm"} {
		if err := os.Remove(filepath.Join(state, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	s := firstSighting(t, cv)
	if _, err := os.Stat(filepath.Join(state, "ledger.db")); err == nil {
		t.Fatalf("cv -watch-jobs made a ledger, and said %+v", s)
	}
	if s.Error == "" || s.Jobs != nil {
		t.Fatalf("over a registry with no ledger the first line is %+v, want an error and no jobs", s)
	}
}

// A read-only connection refuses a write, whoever asks.
func TestAReadOnlyLedgerRefusesWrites(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	if _, err := OpenLedgerReadOnly(""); err == nil {
		t.Fatal("a ledger that is not there was opened")
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	ro, err := OpenLedgerReadOnly("")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, _, err := ro.ReserveJobID(0); err == nil {
		t.Fatal("a read-only ledger reserved a job id")
	}
	if _, ok, err := ro.jobReservation(1); err != nil || ok {
		t.Fatalf("reading through it: %v, %v", ok, err)
	}
}

// Review round 3, finding 5. A result or a cancelled marker in the
// directory of a job whose id the ledger reserved is an ending only if it
// says whose it is: the job's uid, the attempt and the lease. A marker of
// null, {} or nothing was "cancelled", and a result with only an exit code
// and a time was a verdict; so was one that named another job, whose attempt
// and lease are the same small numbers (finding 1). Each is now unreadable,
// in the watch and in cv -status.
func TestAnEndingThatDoesNotSayWhoseItIsIsNotOne(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// failed is a job that ran and exited 1: its directory, and the result
	// it wrote.
	failed := func() (string, string, jobResult) {
		t.Helper()
		dir := t.TempDir()
		job := gatedJob(t, cv, dir, "", false)
		end(t, cv, dir, job.ID, 1)
		jd, err := jobDir(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		var res jobResult
		if err := readJSONFile(filepath.Join(jd, "result"), &res); err != nil {
			t.Fatal(err)
		}
		if res.UID != job.UID || res.UID == "" || res.Attempt != 1 || res.LeaseID == 0 {
			t.Fatalf("job %s (uid %q) wrote the result %+v, want it to name the job, attempt 1 and its lease", job.ID, job.UID, res)
		}
		return job.ID, jd, res
	}
	passed := func(change func(*jobResult)) func(string, jobResult) {
		return func(dir string, own jobResult) {
			t.Helper()
			res := own
			res.ExitCode = 0
			change(&res)
			if err := writeJSONFile(filepath.Join(dir, "result"), &res); err != nil {
				t.Fatal(err)
			}
		}
	}
	marked := func(change func(*jobMark)) func(string, jobResult) {
		return func(dir string, own jobResult) {
			t.Helper()
			mark := jobMark{UID: own.UID, Attempt: own.Attempt, LeaseID: own.LeaseID}
			change(&mark)
			if err := writeJSONFile(filepath.Join(dir, "cancelled"), &mark); err != nil {
				t.Fatal(err)
			}
		}
	}
	w := newTestWatcher(t)
	for _, c := range []struct {
		what string
		do   func(dir string, own jobResult)
	}{
		{"a cancelled marker of null", func(dir string, _ jobResult) { write(filepath.Join(dir, "cancelled"), "null") }},
		{"a cancelled marker of {}", func(dir string, _ jobResult) { write(filepath.Join(dir, "cancelled"), "{}") }},
		{"an empty cancelled marker", func(dir string, _ jobResult) { write(filepath.Join(dir, "cancelled"), "") }},
		{"a cancelled marker that names no job", marked(func(m *jobMark) { m.UID = "" })},
		{"a cancelled marker that names another job", marked(func(m *jobMark) { m.UID = "1-another" })},
		{"a cancelled marker that names no lease", marked(func(m *jobMark) { m.LeaseID = 0 })},
		{"a result with only an exit code and a time", passed(func(r *jobResult) { r.UID, r.Attempt, r.LeaseID = "", 0, 0 })},
		{"a result that names no job", passed(func(r *jobResult) { r.UID = "" })},
		{"a result that names another job", passed(func(r *jobResult) { r.UID = "1-another" })},
		{"a result that names no launch", passed(func(r *jobResult) { r.Attempt = 0 })},
		{"a result that names no lease", passed(func(r *jobResult) { r.LeaseID = 0 })},
		{"a result that names a launch the ledger does not have", passed(func(r *jobResult) { r.Attempt = 2 })},
	} {
		id, dir, own := failed()
		if f := w.says(t, id); f.State != JobFailed || f.ExitCode != 1 || f.Attempt != 1 {
			t.Fatalf("%s: before it the watch says %+v", c.what, f)
		}
		c.do(dir, own)
		// Afresh: nothing in the ledger or the registry says a file inside
		// a job was changed.
		facts, _, err := w.look(w.later.Add(time.Hour), true)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		f, ok := factOf(facts, id)
		if !ok {
			t.Fatalf("%s: the job is missing from the look", c.what)
		}
		if f.State != jobUnreadable || f.Why == "" || f.ExitCode != 0 || f.Finished != 0 {
			t.Fatalf("%s: the watch says %+v of a job that failed, want unreadable and why", c.what, f)
		}
		st, err := JobStatusOf(id)
		if err != nil {
			t.Fatalf("%s: cv -status: %v", c.what, err)
		}
		if st.State != JobInterrupted || st.Note == "" {
			t.Fatalf("%s: cv -status says %s (exit %d, note %q) of a job that failed, which is a verdict", c.what, st.State, st.ExitCode, st.Note)
		}
		// It may have run to its end: it is not started again with the
		// interrupted jobs.
		if resumed, err := ResumeInterrupted(cv, false); err != nil || slices.Contains(resumed, id) {
			t.Fatalf("%s: resuming the interrupted jobs resumed %v (%v)", c.what, resumed, err)
		}
	}
}

// The other side of the same rule. A job from before ids were reserved has
// no reservation in the ledger and no uid in its record, and the cv that ran
// it wrote a result of an exit code and a time, and an empty file for a
// marker. Those are still how it ended; and nothing that names a job is.
func TestAJobFromBeforeIDsWereReservedKeepsItsEnding(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	// old makes job id as a cv from before reservations left it: a record
	// with no uid, one launch in the ledger, and no reservation.
	old := func(id string) string {
		t.Helper()
		l, err := OpenLedger("")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool(id), Owner: "an older cv", Token: newToken(), JobID: id, Attempt: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := l.End(lease); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(dir, "job.json"), map[string]any{
			"id": id, "dir": state, "args": []string{"--", "true"}, "env": []string{}, "created": created, "attempts": 1, "lease_id": lease}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	bare := `{"exit_code": 3, "finished": "2026-12-01T00:00:00Z"}`
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	failed, cancelled, named, null := old("1"), old("2"), old("3"), old("4")
	write(filepath.Join(failed, "result"), bare)
	write(filepath.Join(cancelled, "cancelled"), "")
	write(filepath.Join(named, "result"), `{"exit_code": 0, "finished": "2026-12-01T00:00:00Z", "uid": "3-someone", "attempt": 1}`)
	write(filepath.Join(null, "cancelled"), "null")

	w := newTestWatcher(t)
	facts, gone := w.sees(t)
	if len(gone) != 0 {
		t.Fatalf("the watch says these are gone: %+v", gone)
	}
	for id, want := range map[string]JobState{"1": JobFailed, "2": JobCancelled, "3": jobUnreadable, "4": jobUnreadable} {
		f, ok := factOf(facts, id)
		if !ok || f.State != want || f.Attempt != 1 || f.UID != JobUID(id, created) {
			t.Fatalf("of job %s from before ids were reserved the watch says %+v (%v), want %s, attempt 1, uid %s", id, f, ok, want, JobUID(id, created))
		}
		if want == JobFailed && f.ExitCode != 3 {
			t.Fatalf("job %s: the watch says exit %d, want 3", id, f.ExitCode)
		}
		st, err := JobStatusOf(id)
		if err != nil {
			t.Fatal(err)
		}
		if shown := map[JobState]JobState{jobUnreadable: JobInterrupted}[want]; st.State != cmp.Or(shown, want) {
			t.Fatalf("job %s: cv -status says %s, want %s", id, st.State, cmp.Or(shown, want))
		}
	}
}
