// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests run the real thing: the cv command built from this checkout,
// real detached jobs in a registry of the test's own, cv -watch-jobs under
// the publisher, and replicas over the socket. Each has its own registry,
// database and socket, so they run side by side.
//
// A step waits for cv's next look, which is every half second
// (cv.jobWatchEvery): a test with ten steps takes about five seconds, and
// that is the watch's real pace, not slack in the test.

// The variables through which a job started by a test would reach beyond
// it: the caller's T3 thread, a webhook, a running daemon (cv's own
// testmain_test.go has the story).
var outsideWorld = []string{
	"T3CODE_THREAD_ID",
	"T3CODE_CLI_PATH",
	"CV_WEBHOOK_URL",
	"CV_WEBHOOK_TOKEN",
	"CV_DAEMON_SOCKET",
	"CV_STATE_HOME",
	"CLAUDE_CODE_SESSION_ID",
	"CODEX_THREAD_ID",
	"CV_JOB_ID",
}

var built struct {
	once sync.Once
	dir  string
	err  error
}

func TestMain(m *testing.M) {
	clear := append([]string{}, outsideWorld...)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "T3CODE_") {
			clear = append(clear, name)
		}
	}
	for _, name := range clear {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "clearing %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	// No test reaches the machine's own ledger and registry: one that sets
	// no state home of its own gets this one, which is thrown away. A cv
	// under test migrates the ledger it opens, and the cv that is installed
	// cannot read a ledger migrated past it.
	state, err := os.MkdirTemp("", "cv-jobfacts-test-state")
	if err != nil {
		fmt.Fprintf(os.Stderr, "making a state home for the tests: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("CV_STATE_HOME", state)
	code := m.Run()
	os.RemoveAll(state)
	if built.dir != "" {
		os.RemoveAll(built.dir)
	}
	os.Exit(code)
}

// goBuild builds pkg in dir to out, once more if the first build lost files
// from the shared Go build cache (cv's launch_once_test.go).
func goBuild(dir, out, pkg string) error {
	run := func() ([]byte, error) {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		return cmd.CombinedOutput()
	}
	b, err := run()
	if err != nil && bytes.Contains(b, []byte("go-build")) && bytes.Contains(b, []byte("no such file or directory")) {
		b, err = run()
	}
	if err != nil {
		return fmt.Errorf("building %s: %v\n%s", pkg, err, b)
	}
	return nil
}

// binaries builds cv and cv-jobfacts from this checkout, once, and returns
// the directory they are in.
func binaries(t *testing.T) string {
	t.Helper()
	built.once.Do(func() {
		if built.dir, built.err = os.MkdirTemp("", "jfbin"); built.err != nil {
			return
		}
		if built.err = goBuild("..", filepath.Join(built.dir, "cv"), "./cmd/cv"); built.err != nil {
			return
		}
		built.err = goBuild(".", filepath.Join(built.dir, "cv-jobfacts"), ".")
	})
	if built.err != nil {
		t.Fatal(built.err)
	}
	return built.dir
}

// lifeTimes are a publisher's times over the real cv.
var lifeTimes = timing{
	stampEvery:    2 * time.Second,
	saidNothing:   usualTiming.saidNothing,
	watchPatience: usualTiming.watchPatience,
	watchAgain:    50 * time.Millisecond,
	watchAgainMax: 400 * time.Millisecond,
}

// A rig is one cv registry with a publisher's database and socket.
type rig struct {
	t     *testing.T
	cv    string
	state string
	db    string
	sock  string
	watch *cvWatch
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{t: t, cv: filepath.Join(binaries(t), "cv"), state: filepath.Join(t.TempDir(), "state")}
	g.db = filepath.Join(g.state, "jobfacts.db")
	g.sock = filepath.Join(shortDir(t), "s")
	if err := os.MkdirAll(g.state, 0o700); err != nil {
		t.Fatal(err)
	}
	g.watch = &cvWatch{path: g.cv, stateHome: g.state, patience: usualTiming.watchPatience}
	return g
}

// run runs cv in dir against the rig's registry and returns what it printed.
// A cv that exits non-zero is not a failure of the test: cv -wait exits
// with its job's status.
func (g *rig) run(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command(g.cv, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CV_STATE_HOME="+g.state)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		g.t.Fatalf("cv %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// A liveJob is a real job that runs until it is told how to end.
type liveJob struct {
	id  int64
	dir string
}

// start starts a job that runs until the file "go" appears in its
// directory, and then exits with the number written in it.
func (g *rig) start(label string) liveJob {
	g.t.Helper()
	dir := g.t.TempDir()
	out := g.run(dir, "-d", "-no-notify", "-label", label, "--", "sh", "-c", "while [ -d \"$PWD\" ] && [ ! -e go ]; do sleep 0.02; done; exit $(cat go)")
	id, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		g.t.Fatalf("cv -d printed %q, want a job id", out)
	}
	j := liveJob{id: id, dir: dir}
	// The registry may have been moved and the id reused. Release this
	// directory's gate even if the registry can no longer find its worker.
	g.t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(dir, "go"), []byte("0"), 0o600); err != nil {
			g.t.Error(err)
		}
		var jobs []struct{ Dir, State string }
		name := strconv.FormatInt(id, 10)
		out := g.run(dir, "-status", "-json", name)
		if json.Unmarshal([]byte(out), &jobs) == nil && len(jobs) == 1 && jobs[0].Dir == dir && jobs[0].State == "running" {
			g.run(dir, "-cancel", name)
		}
	})
	return j
}

// end lets a job exit with code and waits for cv to have its result.
func (g *rig) end(j liveJob, code int) {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(j.dir, "go"), []byte(strconv.Itoa(code)), 0o600); err != nil {
		g.t.Fatal(err)
	}
	g.run(j.dir, "-wait", strconv.FormatInt(j.id, 10))
}

// resume starts an ended job again; it runs until end is called again.
func (g *rig) resume(j liveJob) {
	g.t.Helper()
	if err := os.Remove(filepath.Join(j.dir, "go")); err != nil && !os.IsNotExist(err) {
		g.t.Fatal(err)
	}
	if out := g.run(j.dir, "-resume", strconv.FormatInt(j.id, 10)); out != strconv.FormatInt(j.id, 10) {
		g.t.Fatalf("cv -resume %d printed %q", j.id, out)
	}
}

func (g *rig) publish() *running {
	g.t.Helper()
	return serve(g.t, g.watch, g.db, g.sock, lifeTimes)
}

// says waits until the reader's rule lets r say want of job id, as
// "state:exit:attempt".
func says(t *testing.T, r *replicaOf, id int64, want string) (uid string) {
	t.Helper()
	eventually(t, fmt.Sprintf("the verdict on job %d", id), want, func() string {
		v, ok := r.verdict(id)
		if !ok {
			return "(none)"
		}
		i := strings.LastIndex(v, ":")
		uid = v[i+1:]
		return v[:i]
	})
	return uid
}

// first waits for the first thing the reader's rule lets r say of job id,
// as "state:exit:attempt". It is what a waiter that has just asked acts on.
func first(t *testing.T, r *replicaOf, id int64) string {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if v, ok := r.verdict(id); ok {
			return v[:strings.LastIndex(v, ":")]
		}
	}
	t.Fatalf("the reader's rule never let anything be said of job %d", id)
	return ""
}

// Finding 1 of the review: after cv -clean-jobs, the next job was given a
// cleaned job's id, and a waiter on the new job was told the old job's
// "done". Now the new job has its own id, the old verdict stands under the
// old one, and the two have different uids.
func TestCleanedJobsDoNotLendTheirVerdict(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	old := g.start("old")
	onOld := follow(t, pub.sock, old.id)
	oldUID := says(t, onOld, old.id, "running:0:1")
	g.end(old, 0)
	says(t, onOld, old.id, "done:0:1")

	g.run(old.dir, "-clean-jobs")
	fresh := g.start("fresh")
	if fresh.id <= old.id {
		t.Fatalf("after job %d was cleaned, the next job was given id %d", old.id, fresh.id)
	}
	// A waiter that asks about the cleaned job's id is still told how that
	// job ended, and one that asks about the new job is told it is running.
	onBoth := follow(t, pub.sock, old.id, fresh.id)
	if got := first(t, onBoth, fresh.id); got != "running:0:1" {
		t.Fatalf("the first thing said of new job %d is %q, want running", fresh.id, got)
	}
	if uid := says(t, onBoth, old.id, "done:0:1"); uid != oldUID {
		t.Fatalf("job %d's row has uid %q after the clean, it had %q", old.id, uid, oldUID)
	}
	g.end(fresh, 3)
	if uid := says(t, onBoth, fresh.id, "failed:3:1"); uid == oldUID || uid == "" {
		t.Fatalf("new job %d has uid %q, the cleaned job had %q", fresh.id, uid, oldUID)
	}
	if n := g.watch.started.Load(); n != 1 {
		t.Fatalf("the publisher started %d watches, want 1", n)
	}
}

// Finding 2: a job that ended and was resumed went on showing how its first
// attempt ended, even after the publisher restarted. Now each resume shows
// as the same job running again, whether it had failed, been cancelled or
// passed, and whether or not the publisher was up when it was resumed.
func TestAResumedJobIsRunningAgain(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	j := g.start("gate")
	r := follow(t, pub.sock, j.id)
	uid := says(t, r, j.id, "running:0:1")
	g.end(j, 2)
	says(t, r, j.id, "failed:2:1")

	g.resume(j)
	if again := says(t, r, j.id, "running:0:2"); again != uid {
		t.Fatalf("the resumed job has uid %q, it had %q", again, uid)
	}
	g.end(j, 0)
	says(t, r, j.id, "done:0:2")

	// Cancelled, then resumed.
	c := g.start("cancelled")
	onC := follow(t, pub.sock, c.id)
	says(t, onC, c.id, "running:0:1")
	g.run(c.dir, "-cancel", strconv.FormatInt(c.id, 10))
	says(t, onC, c.id, "cancelled:0:1")
	g.resume(c)
	says(t, onC, c.id, "running:0:2")
	g.end(c, 0)
	says(t, onC, c.id, "done:0:2")

	// Resumed while the publisher is down. Its database still says the job
	// is done, and a waiter that asks now must not be told so: the first
	// thing it is told is that the job is running, on its third attempt.
	r.end()
	pub.stop()
	g.resume(j)
	asked := follow(t, g.sock, j.id)
	if v, ok := asked.verdict(j.id); ok {
		t.Fatalf("with the publisher down the reader's rule says %q", v)
	}
	g.publish()
	if got := first(t, asked, j.id); got != "running:0:3" {
		t.Fatalf("after a resume the publisher did not see, the first thing said of job %d is %q, want running:0:3", j.id, got)
	}
	g.end(j, 0)
	says(t, asked, j.id, "done:0:3")
}

// Finding 3: jobs were found by a high-water mark over a window of 200, so
// an older job still running, and any job past the window, was never
// published. Now every job cv has is, however many arrived while the
// publisher was down and whatever their order.
func TestABacklogOfJobsIsAllPublished(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	// The oldest job is still running when the others have all ended.
	oldest := g.start("oldest")
	const more = 205
	began := time.Now()
	var wg sync.WaitGroup
	ids := make(chan int64, more)
	dir := t.TempDir()
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range ids {
				_ = id
				g.run(dir, "-d", "-no-notify", "--", "true")
			}
		}()
	}
	for i := range more {
		ids <- int64(i)
	}
	close(ids)
	wg.Wait()
	t.Logf("%d jobs started in %s", more, time.Since(began).Round(time.Millisecond))
	last := g.start("last")

	pub := g.publish()
	all := follow(t, pub.sock)
	count := func() string {
		all.mu.Lock()
		defer all.mu.Unlock()
		res, err := all.db.Query("SELECT COUNT(*), SUM(state = 'done'), SUM(state = 'running'), MIN(id), MAX(id) FROM job")
		if err != nil || len(res.Rows) == 0 {
			return "(nothing)"
		}
		return fmt.Sprintf("%v jobs: %v done, %v running, ids %v to %v", res.Rows[0][0], res.Rows[0][1], res.Rows[0][2], res.Rows[0][3], res.Rows[0][4])
	}
	eventually(t, "what the replica holds", fmt.Sprintf("%d jobs: %d done, 2 running, ids %d to %d", more+2, more, oldest.id, last.id), count)

	// The oldest, far behind the newest, is followed to its end.
	g.end(oldest, 0)
	g.end(last, 4)
	eventually(t, "what the replica holds", fmt.Sprintf("%d jobs: %d done, 0 running, ids %d to %d", more+2, more+1, oldest.id, last.id), count)
	if n, live := g.watch.started.Load(), g.watch.running.Load(); n != 1 || live != 1 {
		t.Fatalf("for %d jobs the publisher started %d watches and has %d running, want 1 and 1", more+2, n, live)
	}
}

// A replica that stays up through the publisher stopping and starting is
// told what happened while it was away, without being started again: it
// dials by itself and is brought level.
func TestAReplicaThatStaysIsBroughtLevelAfterARestart(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	j := g.start("gate")
	other := g.start("other")
	r := follow(t, pub.sock, j.id)
	says(t, r, j.id, "running:0:1")

	// The publisher's last word ("stopped") may or may not reach a replica
	// before the socket closes behind it. The lost connection always does,
	// and that alone is enough to stop the reader's rule.
	pub.stop()
	eventually(t, "the replica's connection", "false", func() string { return fmt.Sprint(r.connected.Load()) })
	if v, ok := r.verdict(j.id); ok {
		t.Fatalf("with the publisher stopped the reader's rule says %q", v)
	}
	g.end(j, 5)
	g.end(other, 0)

	g.publish()
	says(t, r, j.id, "failed:5:1")
	if got := r.rows(); got != fmt.Sprintf("%d:failed:5:1 ", j.id) {
		t.Fatalf("the replica scoped to job %d holds %q", j.id, got)
	}
}

// Finding 4: a publisher that could not learn where the jobs stood said
// nothing and left its rows as they were. Now each way of not knowing is in
// the feed, the watch is started again, and the rows are level once it can
// be.
func TestNotKnowingIsSaid(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	j := g.start("gate")

	// No cv to ask.
	g.watch.path = filepath.Join(t.TempDir(), "no-such-cv")
	pub := g.publish()
	r := follow(t, pub.sock, j.id)
	eventually(t, "the feed's reason", "true", func() string { return fmt.Sprint(strings.Contains(r.feed().Detail, "no such file")) })
	if v, ok := r.verdict(j.id); ok {
		t.Fatalf("with no cv to ask the reader's rule says %q", v)
	}
	r.end()
	pub.stop()

	// Something that is not cv: one that exits at once, one that writes
	// what is not a sighting.
	for _, name := range []string{"true", "echo"} {
		notCv, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		g.watch = &cvWatch{path: notCv, stateHome: g.state, patience: usualTiming.watchPatience}
		pub = g.publish()
		r = follow(t, pub.sock, j.id)
		eventually(t, "the feed with "+notCv+" for cv", "true", func() string {
			feed := r.feed()
			return fmt.Sprint(feed.State == feedBehind && strings.Contains(feed.Detail, "the watch on cv's jobs ended"))
		})
		// Started again every 400 ms at most once the pause has grown: a
		// spin would be thousands of starts in this half second.
		was := g.watch.started.Load()
		time.Sleep(500 * time.Millisecond)
		if n := g.watch.started.Load() - was; n > 6 {
			t.Fatalf("%s for cv was started %d times in half a second", notCv, n)
		}
		r.end()
		pub.stop()
	}

	// The real cv, whose watch is killed, and then cannot read its registry.
	g.watch = &cvWatch{path: g.cv, stateHome: g.state, patience: usualTiming.watchPatience}
	pub = g.publish()
	r = follow(t, pub.sock, j.id)
	says(t, r, j.id, "running:0:1")
	if err := syscall.Kill(int(g.watch.pid.Load()), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the watches started", "2", func() string { return fmt.Sprint(g.watch.started.Load()) })
	if n := pub.log.count("the watch on cv's jobs ended"); n != 1 {
		t.Fatalf("the killed watch was logged %d times, want once", n)
	}
	says(t, r, j.id, "running:0:1")

	jobs := filepath.Join(g.state, "jobs")
	if err := os.Chmod(jobs, 0); err != nil {
		t.Fatal(err)
	}
	restore := func() { os.Chmod(jobs, 0o700) }
	t.Cleanup(restore)
	eventually(t, "the feed while cv cannot read its registry", "true", func() string {
		feed := r.feed()
		return fmt.Sprint(feed.State == feedBehind && strings.Contains(feed.Detail, "cv could not read its jobs"))
	})
	if got := r.rows(); got != fmt.Sprintf("%d:running:0:1 ", j.id) {
		t.Fatalf("while cv cannot read its registry the replica holds %q", got)
	}
	restore()
	g.end(j, 0)
	says(t, r, j.id, "done:0:1")
	if n := g.watch.running.Load(); n != 1 {
		t.Fatalf("%d watches are running, want 1", n)
	}
}

// A job whose record cv removes before anyone saw it end is not said to
// have ended, nor to be running still.
func TestAJobThatVanishesUnfinishedIsUnknown(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	j := g.start("gate")
	r := follow(t, pub.sock, j.id)
	says(t, r, j.id, "running:0:1")
	// With the publisher down the job is stopped and its record removed,
	// as a registry wiped under a running job leaves it. The record is in
	// the registry this test made (newRig: under t.TempDir()).
	pub.stop()
	g.run(j.dir, "-cancel", strconv.FormatInt(j.id, 10))
	if !strings.HasPrefix(g.state, os.TempDir()) {
		t.Fatalf("the rig's registry %s is not a temporary directory", g.state)
	}
	if err := os.RemoveAll(filepath.Join(g.state, "jobs", strconv.FormatInt(j.id, 10))); err != nil {
		t.Fatal(err)
	}
	g.publish()
	says(t, r, j.id, "unknown:0:1")
}

// Review round 2, finding 2, with the real cv. Attempt 1 fails and is
// published. With the publisher down the job is resumed, passes, and is
// cleaned away. The publisher's database still holds "failed, attempt 1";
// that was never the job's last launch, and it must not be said again. cv's
// ledger still has both launches, so the row says the job's second launch
// ended unseen. A job that was only cleaned keeps its ending.
func TestAMissedResumeThenACleanDoesNotBringBackTheOldVerdict(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	j, k := g.start("resumed"), g.start("only cleaned")
	r := follow(t, pub.sock, j.id, k.id)
	says(t, r, j.id, "running:0:1")
	g.end(j, 1)
	g.end(k, 3)
	uid := says(t, r, j.id, "failed:1:1")
	says(t, r, k.id, "failed:3:1")
	r.end()
	pub.stop()

	g.resume(j)
	g.end(j, 0)
	g.run(j.dir, "-clean-jobs")
	if left, err := os.ReadDir(filepath.Join(g.state, "jobs")); err != nil || len(left) != 0 {
		t.Fatalf("after cv -clean-jobs the registry holds %v (%v)", left, err)
	}

	asked := follow(t, g.sock, j.id, k.id)
	g.publish()
	if got := first(t, asked, j.id); got != "unknown:0:2" {
		t.Fatalf("after a resume and a clean the publisher did not see, the first thing said of job %d is %q; its second launch is the latest, and nobody saw it end", j.id, got)
	}
	if again := says(t, asked, j.id, "unknown:0:2"); again != uid {
		t.Fatalf("job %d's row has uid %q, it had %q", j.id, again, uid)
	}
	says(t, asked, k.id, "failed:3:1")
}

// Review round 2, finding 6, with the real cv. cv's registry and ledger
// are replaced while the publisher and its watch run on. The new registry's
// first job has the old one's id; it is published as the job it is, under
// its own uid, and the old job's "done" is not said of it.
func TestAReplacedRegistryIsNotPublishedAsTheOldOne(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	pub := g.publish()
	old := g.start("old")
	r := follow(t, pub.sock, old.id)
	says(t, r, old.id, "running:0:1")
	g.end(old, 0)
	oldUID := says(t, r, old.id, "done:0:1")

	aside := filepath.Join(g.state, "aside")
	if err := os.Mkdir(aside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"jobs", "ledger.db", "ledger.db-wal", "ledger.db-shm"} {
		if err := os.Rename(filepath.Join(g.state, name), filepath.Join(aside, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	fresh := g.start("fresh")
	if fresh.id != old.id {
		t.Fatalf("the new registry's first job is %d, want the old one's id %d", fresh.id, old.id)
	}
	if uid := says(t, r, fresh.id, "running:0:1"); uid == oldUID || uid == "" {
		t.Fatalf("the new job %d is published under uid %q; the old registry's job had %q", fresh.id, uid, oldUID)
	}
	g.end(fresh, 4)
	if uid := says(t, r, fresh.id, "failed:4:1"); uid == oldUID {
		t.Fatalf("the new job's ending is published under the old job's uid %q", uid)
	}
}

// status is what cv -status -json says of a job, as "state:exit".
func (g *rig) status(id int64) string {
	g.t.Helper()
	var st []struct {
		State    string `json:"state"`
		ExitCode int    `json:"exit_code"`
	}
	out := g.run(g.state, "-status", "-json", strconv.FormatInt(id, 10))
	if err := json.Unmarshal([]byte(out), &st); err != nil || len(st) != 1 {
		g.t.Fatalf("cv -status -json %d printed %.200q: %v", id, out, err)
	}
	return fmt.Sprintf("%s:%d", st[0].State, st[0].ExitCode)
}

// Review round 3, finding 1, with the real cv. A job's process is told its
// directory by path. Job A is running when cv's registry and ledger are
// moved aside; the new registry's first job, B, has A's id, A's path, and
// the same attempt and lease numbers. B fails. Then A passes, and its
// process wrote its result into the directory at its path, which is B's: cv
// and the feed said B passed. A's process now finds another launch's record
// there and writes nothing, and says so in its own log.
func TestAProcessThatOutlivesItsRegistryDoesNotEndAnotherJob(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	a := g.start("A")
	eventually(t, "job A", "running:0", func() string { return g.status(a.id) })
	name := strconv.FormatInt(a.id, 10)
	pidText, err := os.ReadFile(filepath.Join(g.state, "jobs", name, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil {
		t.Fatal(err)
	}

	aside := filepath.Join(g.state, "aside")
	if err := os.Mkdir(aside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"jobs", "ledger.db", "ledger.db-wal", "ledger.db-shm"} {
		if err := os.Rename(filepath.Join(g.state, name), filepath.Join(aside, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	b := g.start("B")
	if b.id != a.id {
		t.Fatalf("the new registry's first job is %d, want A's id %d", b.id, a.id)
	}
	g.end(b, 3)
	if got := g.status(b.id); got != "failed:3" {
		t.Fatalf("job B exited 3 and cv -status says %q", got)
	}

	// A passes, in a process that outlived its registry.
	if err := os.WriteFile(filepath.Join(a.dir, "go"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "job A's process has gone", "true", func() string { return fmt.Sprint(syscall.Kill(pid, 0) == syscall.ESRCH) })

	if got := g.status(b.id); got != "failed:3" {
		t.Fatalf("after job A passed, cv -status says job B is %q; B exited 3", got)
	}
	pub := g.publish()
	r := follow(t, pub.sock, b.id)
	if got := first(t, r, b.id); got != "failed:3:1" {
		t.Fatalf("after job A passed, the first thing the feed says of job B is %q; B exited 3", got)
	}
	log, err := os.ReadFile(filepath.Join(aside, "jobs", name, "log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "is not written") {
		t.Fatalf("job A's process did not say that it wrote no result; its log:\n%s", log)
	}
}

// Review round 3, finding 2, cv's half, with the real cv and -keep 1. Job 1
// passes and is published. With the publisher down it is resumed and fails,
// and job 2 ends. The publisher keeps one ended job, so job 1's row goes
// without its second launch ever being said. What a reader can rely on is
// that the feed is level and has no row for the job: that takes back
// whatever it was told of it (the reader's rule 7), and the row is never
// left, or put back, saying "done".
func TestAJobEvictedAfterAMissedResumeHasNoRow(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	keepOne := func(p *publisher) { p.keep = 1 }
	pub := serve(t, g.watch, g.db, g.sock, lifeTimes, keepOne)
	one := g.start("one")
	r := follow(t, pub.sock, one.id)
	says(t, r, one.id, "running:0:1")
	g.end(one, 0)
	says(t, r, one.id, "done:0:1")
	pub.stop()

	g.resume(one)
	g.end(one, 1)
	two := g.start("two")
	g.end(two, 0)

	r.end()
	// A reader that starts asking now: it believes no level from before.
	asked := follow(t, g.sock, one.id)
	serve(t, g.watch, g.db, g.sock, lifeTimes, keepOne)
	eventually(t, fmt.Sprintf("what a level feed says of job %d", one.id), "no row", func() string {
		said, believed := asked.look(one.id)
		switch {
		case !believed:
			return "(not level)"
		case strings.HasPrefix(said, "done:"):
			t.Fatalf("after a resume that failed, a level feed says job %d is %q", one.id, said)
		case said == "":
			return "no row"
		}
		return said
	})
	all := follow(t, g.sock)
	says(t, all, two.id, "done:0:1")
	if said, _ := all.look(one.id); said != "" {
		t.Fatalf("with one ended job kept, the feed still says %q of job %d", said, one.id)
	}
}

// The program as it is installed: its flags, its socket, a replica over it,
// and what it leaves behind when it is killed.
func TestTheInstalledProgram(t *testing.T) {
	t.Parallel()
	g := newRig(t)
	bin := filepath.Join(binaries(t), "cv-jobfacts")

	for flag, want := range map[string]string{"--version": "cv-jobfacts ", "-version": "cv-jobfacts ", "--help-agent": "## Reading a verdict: the rule"} {
		out, err := exec.Command(bin, flag).CombinedOutput()
		if err != nil || !strings.Contains(string(out), want) {
			t.Fatalf("cv-jobfacts %s: %v\n%s", flag, err, out)
		}
	}
	if out, err := exec.Command(bin, "-keep", "0").CombinedOutput(); err == nil || !strings.Contains(string(out), "usage:") {
		t.Fatalf("cv-jobfacts -keep 0: %v\n%s", err, out)
	}

	j := g.start("gate")
	var log bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("cv-jobfacts wrote:\n%s", log.String())
		}
	})
	launch := func() *exec.Cmd {
		t.Helper()
		// It finds the cv beside it.
		cmd := exec.Command(bin, "-state", g.state, "-socket", g.sock)
		cmd.Stderr = &log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	cmd := launch()
	r := follow(t, g.sock, j.id)
	says(t, r, j.id, "running:0:1")

	// Killed outright, it says nothing as it goes. Its watch must not
	// outlive it: cv's next line finds the pipe closed.
	children := func(of *exec.Cmd) []int {
		out, _ := exec.Command("pgrep", "-P", strconv.Itoa(of.Process.Pid)).Output()
		var pids []int
		for _, f := range strings.Fields(string(out)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	gone := func(pid int) func() string {
		return func() string { return fmt.Sprint(syscall.Kill(pid, 0) == syscall.ESRCH) }
	}
	watch := children(cmd)
	if len(watch) != 1 {
		t.Fatalf("the program has %d child processes, want one watch", len(watch))
	}
	cmd.Process.Kill()
	cmd.Wait()
	eventually(t, "whether the watch of a killed publisher has gone", "true", gone(watch[0]))
	eventually(t, "the replica's connection", "false", func() string { return fmt.Sprint(r.connected.Load()) })
	if v, ok := r.verdict(j.id); ok {
		t.Fatalf("with the publisher killed the reader's rule says %q", v)
	}

	// Started again over the socket file the killed one left, with the job
	// ended meanwhile.
	g.end(j, 6)
	cmd = launch()
	says(t, r, j.id, "failed:6:1")
	watch = children(cmd)
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cv-jobfacts ended with %v after SIGTERM\n%s", err, log.String())
	}
	if _, err := os.Stat(g.sock); !os.IsNotExist(err) {
		t.Fatalf("after a clean stop the socket is still there: %v", err)
	}
	if len(watch) != 1 || gone(watch[0])() != "true" {
		t.Fatalf("after a clean stop the watch %v is still running", watch)
	}
	eventually(t, "the replica's connection", "false", func() string { return fmt.Sprint(r.connected.Load()) })
	// Its database says it stopped, for whoever opens it next.
	if stopped, _ := still(t, g.db, 5000); stopped.feed.State != feedBehind || stopped.feed.Detail != "stopped" {
		t.Fatalf("a stopped cv-jobfacts left its feed as %+v", stopped.feed)
	}
}
