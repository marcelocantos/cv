// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe/transport/ws"
)

// These tests script what cv says (scripted), so that each fault is made
// exactly and the tests take milliseconds. lifecycle_test.go runs the same
// publisher over the real cv and real jobs.

// waitLimit bounds a wait for something that should happen, so that a hang
// fails with a message. It is far longer than any such wait takes: a
// tighter bound fails on a loaded machine and proves nothing more.
const waitLimit = 2 * time.Minute

// quick are a publisher's times for a test.
var quick = timing{
	stampEvery:    time.Hour,
	saidNothing:   time.Hour,
	watchPatience: time.Hour,
	watchAgain:    10 * time.Millisecond,
	watchAgainMax: 80 * time.Millisecond,
}

// maxAge is how old a level a reader believes (agents-guide.md).
const maxAge = 45 * time.Second

func nowMS() int64 { return time.Now().UnixMilli() }

// said is a sighting of every job, with no job gone; unchanged is one that
// says only when.
func said(jobs ...fact) sighting {
	seen := make([]sighted, len(jobs))
	for i, j := range jobs {
		seen[i] = sighted{fact: j}
	}
	return sighting{At: nowMS(), Jobs: &seen, Gone: &[]gone{}}
}
func unchanged() sighting { return sighting{At: nowMS()} }

// lost is s with these the jobs cv's ledger knows and its registry no
// longer has.
func (s sighting) lost(jobs ...gone) sighting {
	s.Gone = &jobs
	return s
}

// was is a job cv no longer has, as its ledger knows it: launched attempt
// times, under the uid job gives it.
func was(id, attempt int64) gone { return gone{ID: id, UID: fmt.Sprintf("%d-a", id), Attempt: attempt} }

func job(id int64, state string) fact {
	return fact{ID: id, UID: fmt.Sprintf("%d-a", id), Attempt: 1, State: state}
}

// scripted is a source that says what a test tells it to.
type scripted struct {
	lines  chan sighting
	ends   chan error
	starts atomic.Int32
	// broken, when set, ends every watch at once with this error.
	broken atomic.Pointer[string]
}

func newScripted() *scripted {
	return &scripted{lines: make(chan sighting), ends: make(chan error)}
}

func (s *scripted) watch(ctx context.Context, got func(sighting)) error {
	s.starts.Add(1)
	if why := s.broken.Load(); why != nil {
		return errors.New(*why)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line := <-s.lines:
			got(line)
		case err := <-s.ends:
			return err
		}
	}
}

// logged collects what a publisher logs.
type logged struct {
	mu    sync.Mutex
	lines []string
}

func (l *logged) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logged) count(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			n++
		}
	}
	return n
}

// still is a publisher that is not running: a test hands it sightings one
// at a time (take) and reads what it wrote.
func still(t *testing.T, dbPath string, keep int) (*publisher, *logged) {
	t.Helper()
	p, err := openPublisher(dbPath, newScripted(), keep)
	if err != nil {
		t.Fatal(err)
	}
	log := &logged{}
	p.logf, p.times = log.logf, quick
	t.Cleanup(p.close)
	return p, log
}

// agrees fails unless what the publisher holds is what its database holds:
// the two are written together and must never part.
func agrees(t *testing.T, p *publisher) {
	t.Helper()
	rows, err := p.rows()
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(rows, p.held) {
		t.Fatalf("the publisher holds %v and its database holds %v", p.held, rows)
	}
	feed, err := p.feedRow()
	if err != nil {
		t.Fatal(err)
	}
	if feed != p.feed {
		t.Fatalf("the publisher holds feed %+v and its database holds %+v", p.feed, feed)
	}
}

// states is the publisher's table as "id:state:attempt …" in id order.
func states(p *publisher) string { return show(p.held) }

func show(rows map[int64]fact) string {
	ids := make([]int64, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	for i := range ids {
		for j := i + 1; j < len(ids); j++ {
			if ids[j] < ids[i] {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	out := ""
	for _, id := range ids {
		out += fmt.Sprintf("%d:%s:%d ", id, rows[id].State, rows[id].Attempt)
	}
	return out
}

// The table is what cv last said, whatever was said before: this is the
// rule that replaces following each job by its events.
func TestTheTableIsWhatCvLastSaid(t *testing.T) {
	ctx := context.Background()
	p, _ := still(t, ":memory:", 100)
	take := func(s sighting, want string) {
		t.Helper()
		p.take(ctx, s)
		agrees(t, p)
		if got := states(p); got != want {
			t.Fatalf("the table is %q, want %q", got, want)
		}
		if p.feed.State != feedLevel {
			t.Fatalf("the feed is %+v after a sighting", p.feed)
		}
	}
	take(said(job(5, stateRunning)), "5:running:1 ")
	// A job with a lower id turns up after a higher one.
	take(said(job(3, stateRunning), job(5, stateRunning)), "3:running:1 5:running:1 ")
	take(said(job(3, stateDone), job(5, stateFailed)), "3:done:1 5:failed:1 ")

	// A job that ended is resumed: it is running again, on its second
	// attempt, and then ends as that attempt did.
	resumed := job(3, stateRunning)
	resumed.Attempt = 2
	take(said(resumed, job(5, stateFailed)), "3:running:2 5:failed:1 ")
	resumed.State = stateCancelled
	take(said(resumed, job(5, stateFailed)), "3:cancelled:2 5:failed:1 ")

	// cv removes the records of ended jobs: how they ended was seen, the
	// ledger has no later launch of either, and so it stands.
	take(said().lost(was(3, 2), was(5, 1)), "3:cancelled:2 5:failed:1 ")

	// Another job turns up under an id that has a row: the row is that
	// job's now, not the old verdict.
	other := fact{ID: 5, UID: "5-b", Attempt: 1, State: stateRunning}
	take(said(other).lost(was(3, 2)), "3:cancelled:2 5:running:1 ")
	if p.held[5].UID != "5-b" {
		t.Fatalf("job 5's row has uid %q, want the new job's", p.held[5].UID)
	}

	// cv loses the record of a job nobody saw end. Its row does not say
	// it ended, and does not go on saying it is running.
	lost5 := gone{ID: 5, UID: "5-b", Attempt: 1}
	take(said().lost(was(3, 2), lost5), "3:cancelled:2 5:unknown:1 ")
	take(said(job(8, stateInterrupted)).lost(was(3, 2), lost5), "3:cancelled:2 5:unknown:1 8:interrupted:1 ")
	take(said().lost(was(3, 2), lost5, was(8, 1)), "3:cancelled:2 5:unknown:1 8:unknown:1 ")

	// More jobs than any window, all at once.
	var many []fact
	for id := int64(100); id < 400; id++ {
		many = append(many, job(id, stateRunning))
	}
	p.take(ctx, said(many...))
	agrees(t, p)
	if len(p.held) != 303 {
		t.Fatalf("after 300 jobs appeared at once the table has %d rows, want 303", len(p.held))
	}
}

// Every job that has not ended keeps its row, however old; of the rest the
// newest keep do. What is dropped from the table is dropped from memory.
func TestOnlyEndedJobsAreDropped(t *testing.T) {
	ctx := context.Background()
	p, _ := still(t, ":memory:", 2)
	p.take(ctx, said(job(1, stateRunning), job(2, stateInterrupted), job(3, stateDone), job(4, stateFailed), job(5, stateDone), job(6, stateCancelled)))
	agrees(t, p)
	if got, want := states(p), "1:running:1 2:interrupted:1 5:done:1 6:cancelled:1 "; got != want {
		t.Fatalf("with room for 2 ended jobs the table is %q, want %q", got, want)
	}
	// The old running job ends: it is now one of the ended, and the oldest.
	p.take(ctx, said(job(1, stateDone), job(2, stateInterrupted), job(3, stateDone), job(4, stateFailed), job(5, stateDone), job(6, stateCancelled)))
	agrees(t, p)
	if got, want := states(p), "2:interrupted:1 5:done:1 6:cancelled:1 "; got != want {
		t.Fatalf("after the old job ended the table is %q, want %q", got, want)
	}
	// The same said again changes nothing: a dropped row does not come back.
	p.take(ctx, said(job(1, stateDone), job(2, stateInterrupted), job(3, stateDone), job(4, stateFailed), job(5, stateDone), job(6, stateCancelled)))
	agrees(t, p)
	if len(p.held) != 3 {
		t.Fatalf("the table has %d rows after the same sighting again, want 3", len(p.held))
	}
}

// A write that fails is made again at the next line from cv, whichever of
// its statements failed, and until then the feed does not say level.
func TestAFailedWriteIsMadeAgain(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"rows", "drops", "feed"} {
		p, log := still(t, ":memory:", 1)
		p.take(ctx, said(job(1, stateDone), job(2, stateRunning)))
		level := p.feed.Level

		failing := true
		p.failWrite = func(at string) error {
			if failing && at == stage {
				return errors.New("disk full")
			}
			return nil
		}
		// Job 2 ends and job 3 ended too: a row changes, a row is new, and
		// with room for one ended job two rows go. A replica has connected,
		// so the level is to be written too.
		now := said(job(1, stateDone), job(2, stateFailed), job(3, stateDone))
		p.levelWanted.Store(now.At + 1)
		p.take(ctx, now)
		agrees(t, p)
		if p.feed.State == feedLevel && p.feed.Level != level {
			t.Fatalf("%s failed, and the feed says level at a new time: %+v", stage, p.feed)
		}
		if stage != "feed" && (p.feed.State != feedBehind || !strings.Contains(p.feed.Detail, "disk full")) {
			t.Fatalf("%s failed, and the feed says %+v", stage, p.feed)
		}
		// The same fault at the next line is not logged again.
		p.take(ctx, unchanged())
		agrees(t, p)
		if n := log.count("disk full"); n > 2 {
			t.Fatalf("%s failing twice was logged %d times", stage, n)
		}

		failing = false
		again := unchanged()
		p.take(ctx, again)
		agrees(t, p)
		if got, want := states(p), "3:done:1 "; got != want {
			t.Fatalf("after %s failed and was made again the table is %q, want %q", stage, got, want)
		}
		if p.feed != (feedRow{State: feedLevel, Level: again.At}) {
			t.Fatalf("after %s failed and was made again the feed is %+v", stage, p.feed)
		}
	}
}

// What cv could not read, or said wrongly, is not published as where the
// jobs stand, and the feed says why.
func TestWhatCvCouldNotSayIsNotPublished(t *testing.T) {
	ctx := context.Background()
	p, _ := still(t, ":memory:", 100)

	// A line that says "as last said" before anything was said.
	p.take(ctx, unchanged())
	if p.feed.State != feedBehind {
		t.Fatalf("before cv said where its jobs stand the feed is %+v", p.feed)
	}

	p.take(ctx, said(job(1, stateRunning)))
	level := p.feed.Level

	p.take(ctx, sighting{At: nowMS(), Error: "ledger: database is locked"})
	agrees(t, p)
	if p.feed.State != feedBehind || !strings.Contains(p.feed.Detail, "database is locked") || p.feed.Level != level {
		t.Fatalf("after cv could not look the feed is %+v", p.feed)
	}
	if got := states(p); got != "1:running:1 " {
		t.Fatalf("after cv could not look the table is %q", got)
	}
	// cv looks again and finds the same: the table is level again.
	p.take(ctx, unchanged())
	if p.feed.State != feedLevel {
		t.Fatalf("after cv looked again the feed is %+v", p.feed)
	}

	for name, bad := range map[string]sighting{
		"a job twice":                    said(job(1, stateDone), job(1, stateRunning)),
		"a job with no uid":              said(fact{ID: 2, Attempt: 1, State: stateDone}),
		"a job with no state":            said(fact{ID: 2, UID: "2-a"}),
		"this program's own word":        said(job(2, stateUnknown)),
		"an ending of no launch":         said(fact{ID: 2, UID: "2-a", State: stateDone}),
		"a job it has and no longer has": said(job(1, stateRunning)).lost(was(1, 1)),
		"a gone job twice":               said(job(1, stateRunning)).lost(was(2, 1), was(2, 1)),
	} {
		p.take(ctx, bad)
		agrees(t, p)
		if p.feed.State != feedBehind || states(p) != "1:running:1 " {
			t.Fatalf("after cv said %s the feed is %+v and the table %q", name, p.feed, states(p))
		}
		// "As last said" of something not believed is not believed.
		p.take(ctx, unchanged())
		if p.feed.State != feedBehind {
			t.Fatalf("after cv said %s and then nothing new, the feed is %+v", name, p.feed)
		}
		p.take(ctx, said(job(1, stateRunning)))
		if p.feed.State != feedLevel {
			t.Fatalf("after cv said its jobs properly again the feed is %+v", p.feed)
		}
	}
}

// With nothing changed the level is written only now and then: a quiet
// machine writes nothing twice a second.
func TestTheLevelIsNotWrittenAtEveryLine(t *testing.T) {
	ctx := context.Background()
	p, _ := still(t, ":memory:", 100)
	p.take(ctx, said(job(1, stateRunning)))
	level := p.feed.Level
	for range 5 {
		later := unchanged()
		later.At += 5
		p.take(ctx, later)
	}
	if p.feed.Level != level {
		t.Fatalf("five lines with nothing changed moved the level from %d to %d", level, p.feed.Level)
	}
	// After stampEvery it is written if a replica is connected, and not
	// for nobody.
	old := unchanged()
	old.At = level + p.times.stampEvery.Milliseconds()
	p.take(ctx, old)
	if p.feed.Level != level {
		t.Fatalf("with no replica connected a line %s after the level moved it", p.times.stampEvery)
	}
	p.readers = func() int { return 1 }
	p.take(ctx, old)
	if p.feed.Level != old.At {
		t.Fatalf("with a replica connected a line %s after the level did not move it", p.times.stampEvery)
	}
	// And it is written for a replica that has connected since.
	p.levelWanted.Store(old.At + 50)
	before := sighting{At: old.At + 40}
	p.take(ctx, before)
	after := sighting{At: old.At + 60}
	p.take(ctx, after)
	p.take(ctx, sighting{At: old.At + 70})
	agrees(t, p)
	if p.feed.Level != after.At {
		t.Fatalf("after a replica connected at %d the level is %d, want the first sighting after it, %d", old.At+50, p.feed.Level, after.At)
	}
}

// ── a running publisher, and replicas of it ─────────────────────

type counted struct {
	net.Conn
	in *atomic.Int64
}

func (c counted) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.in.Add(int64(n))
	return n, err
}

// replicaOf is a replica of the publisher at sock, with what it has been
// sent counted. It dials again by itself when the publisher goes away.
type replicaOf struct {
	db    *sqlpipe.Database
	rep   *sqlpipe.Replica
	mu    sync.Mutex
	in    atomic.Int64
	since int64 // when it started asking, ms
	// connected is whether a connection is up. The replica's own state
	// does not say: it stays Live after the connection is lost, until the
	// next one is made.
	connected atomic.Bool
	end       func()
}

// follow starts a replica scoped to the feed and to the jobs ids. With no
// ids it holds everything.
func follow(t *testing.T, sock string, ids ...int64) *replicaOf {
	t.Helper()
	db, err := sqlpipe.OpenDatabase(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := sqlpipe.NewReplica(db, sqlpipe.ReplicaConfig{SchemaPolicy: sqlpipe.SchemaAdopt})
	if err != nil {
		t.Fatal(err)
	}
	r := &replicaOf{db: db, rep: rep, since: nowMS()}
	if ids != nil {
		values := make([]sqlpipe.Value, len(ids))
		for i, id := range ids {
			values[i] = id
		}
		scope := &sqlpipe.Scope{}
		scope.Where("job", []sqlpipe.ScopeTerm{{Column: "id", Op: sqlpipe.ScopeIn, Values: values}}, nil)
		scope.Whole("feed")
		if err := rep.SetScope(scope); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	client := &ws.Client{URL: "ws://cv-jobfacts/sync", Replica: rep, Lock: &r.mu, MaxBackoff: 50 * time.Millisecond,
		OnConnect: func() { r.connected.Store(true) }, OnDisconnect: func(error) { r.connected.Store(false) },
		DialOptions: &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				c, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
				if err != nil {
					return nil, err
				}
				return counted{c, &r.in}, nil
			}}}}}
	go func() { defer close(done); _ = client.Run(ctx) }()
	var once sync.Once
	r.end = func() { once.Do(func() { cancel(); <-done; rep.Close(); db.Close() }) }
	t.Cleanup(r.end)
	return r
}

// rows is what the replica holds, as "id:state:exit:attempt …" in id order.
func (r *replicaOf) rows() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.db.Query("SELECT id, state, exit_code, attempt FROM job ORDER BY id")
	if err != nil {
		return "(" + err.Error() + ")"
	}
	out := ""
	for _, row := range res.Rows {
		out += fmt.Sprintf("%v:%v:%v:%v ", row[0], row[1], row[2], row[3])
	}
	return out
}

func (r *replicaOf) feed() feedRow {
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.db.Query("SELECT state, detail, level FROM feed WHERE id = 1")
	if err != nil || len(res.Rows) == 0 {
		return feedRow{}
	}
	return feedRow{State: asText(res.Rows[0][0]), Detail: asText(res.Rows[0][1]), Level: asInt(res.Rows[0][2])}
}

// verdict is the reader's rule (agents-guide.md): what the replica may say
// of job id, as "state:exit:attempt:uid", and whether it may say anything.
// It may when it is connected and level, the feed says level, and the
// level is no older than the moment the replica started asking, nor older
// than maxAge.
func (r *replicaOf) verdict(id int64) (string, bool) {
	v, _ := r.look(id)
	return v, v != ""
}

// look is verdict, and also whether the replica may be believed at all:
// with believed true and nothing said, the feed is level and has no row for
// the job, which is itself something a reader acts on (rule 7).
func (r *replicaOf) look(id int64) (said string, believed bool) {
	feed := r.feed()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.connected.Load() || r.rep.State() != sqlpipe.ReplicaLive || feed.State != feedLevel ||
		feed.Level < r.since || nowMS()-feed.Level > maxAge.Milliseconds() {
		return "", false
	}
	res, err := r.db.Query("SELECT state, exit_code, attempt, uid FROM job WHERE id = ?", id)
	if err != nil {
		return "", false
	}
	if len(res.Rows) == 0 {
		return "", true
	}
	row := res.Rows[0]
	return fmt.Sprintf("%v:%v:%v:%v", row[0], row[1], row[2], row[3]), true
}

// eventually waits for got to return want.
func eventually(t *testing.T, what, want string, got func() string) {
	t.Helper()
	last := ""
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if last = got(); last == want {
			return
		}
	}
	t.Fatalf("%s is %q, want %q", what, last, want)
}

func (r *replicaOf) becomes(t *testing.T, want string) {
	t.Helper()
	eventually(t, "what the replica holds", want, r.rows)
}

// feedBecomes waits for the replica's feed row to be in state, and returns it.
func (r *replicaOf) feedBecomes(t *testing.T, state string) feedRow {
	t.Helper()
	eventually(t, "the replica's feed", state, func() string { return r.feed().State })
	return r.feed()
}

// running is a publisher that is serving.
type running struct {
	p    *publisher
	log  *logged
	sock string
	stop func()
}

// shortDir is a directory whose path is short enough for a socket:
// t.TempDir() is too long on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "jf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// serve runs a publisher over src on sock.
func serve(t *testing.T, src source, dbPath, sock string, times timing, setup ...func(*publisher)) *running {
	t.Helper()
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	p, err := openPublisher(dbPath, src, 5000)
	if err != nil {
		t.Fatal(err)
	}
	log := &logged{}
	p.logf = func(format string, args ...any) {
		log.logf(format, args...)
		t.Logf(format, args...)
	}
	p.times = times
	for _, f := range setup {
		f(p)
	}
	mux := http.NewServeMux()
	mux.Handle("/sync", p.server)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { defer close(ran); p.run(ctx) }()
	var once sync.Once
	r := &running{p: p, log: log, sock: sock}
	r.stop = func() {
		once.Do(func() {
			cancel()
			<-ran
			p.server.Close()
			srv.Close()
			p.close()
			os.Remove(sock)
		})
	}
	t.Cleanup(r.stop)
	return r
}

// A scoped replica is sent the jobs it asked for and no other: their state
// as it stands when it connects, and each change after. A job outside its
// scope, however it changes, sends it no row.
func TestScopedReplicaHoldsOnlyTheJobsItAskedFor(t *testing.T) {
	cv := newScripted()
	pub := serve(t, cv, ":memory:", filepath.Join(shortDir(t), "s"), quick)
	old := fact{ID: 1, UID: "1-a", Attempt: 1, State: stateDone, Label: "old", Created: 1000, Finished: 2000}
	gate := fact{ID: 2, UID: "2-a", Attempt: 1, State: stateRunning, Label: "gate", Created: 3000}
	lint := fact{ID: 3, UID: "3-a", Attempt: 1, State: stateFailed, ExitCode: 2, Label: "lint", Created: 3000, Finished: 4000}
	cv.lines <- said(old, gate, lint)

	all := follow(t, pub.sock)
	all.becomes(t, "1:done:0:1 2:running:0:1 3:failed:2:1 ")

	r := follow(t, pub.sock, 2)
	r.becomes(t, "2:running:0:1 ")
	// The level it is owed for having connected.
	cv.lines <- unchanged()
	eventually(t, "the scoped replica's verdict", "running:0:1:2-a", func() string { v, _ := r.verdict(2); return v })
	synced := r.in.Load()

	// A job nobody asked for starts and ends: nothing of it is held.
	other := fact{ID: 4, UID: "4-a", Attempt: 1, State: stateRunning, Label: "other", Created: 5000}
	cv.lines <- said(old, gate, lint, other)
	all.becomes(t, "1:done:0:1 2:running:0:1 3:failed:2:1 4:running:0:1 ")
	other.State, other.Finished = stateDone, 6000
	cv.lines <- said(old, gate, lint, other)
	all.becomes(t, "1:done:0:1 2:running:0:1 3:failed:2:1 4:done:0:1 ")
	if got := r.rows(); got != "2:running:0:1 " {
		t.Fatalf("after another job ran, the scoped replica holds %q", got)
	}
	others := r.in.Load() - synced

	// The job it asked for ends.
	gate.State, gate.ExitCode, gate.Finished = stateFailed, 7, 7000
	cv.lines <- said(old, gate, lint, other)
	r.becomes(t, "2:failed:7:1 ")
	own := r.in.Load() - synced - others
	t.Logf("scoped to 1 job: %d bytes to connect and be level; %d bytes for 2 changes to another job; %d bytes for its own job ending", synced, others, own)
	if others > 400 {
		t.Errorf("two changes to a job outside the scope cost the replica %d bytes", others)
	}
}

// A commit that could not be sent to the replicas is sent at the next line.
func TestAFailedFlushIsSentAgain(t *testing.T) {
	cv := newScripted()
	var fail, failed atomic.Bool
	pub := serve(t, cv, ":memory:", filepath.Join(shortDir(t), "s"), quick, func(p *publisher) {
		p.failFlush = func() error {
			if fail.CompareAndSwap(true, false) {
				failed.Store(true)
				return errors.New("flush refused")
			}
			return nil
		}
	})
	cv.lines <- said(job(1, stateRunning))
	r := follow(t, pub.sock, 1)
	r.becomes(t, "1:running:0:1 ")

	fail.Store(true)
	cv.lines <- said(job(1, stateDone))
	cv.lines <- unchanged()
	r.becomes(t, "1:done:0:1 ")
	if !failed.Load() {
		t.Fatal("the flush was not made to fail")
	}
	if n := pub.log.count("flush refused"); n != 1 {
		t.Fatalf("the failed flush was logged %d times, want once", n)
	}
}

// A watch that keeps ending is started again with a pause that grows, the
// feed says why it is behind, and it is level again once a watch stays.
func TestAWatchThatEndsIsStartedAgainWithoutSpinning(t *testing.T) {
	cv := newScripted()
	why := "cv: flag provided but not defined: -watch-jobs"
	cv.broken.Store(&why)
	pub := serve(t, cv, ":memory:", filepath.Join(shortDir(t), "s"), quick)
	r := follow(t, pub.sock)
	if feed := r.feedBecomes(t, feedBehind); !strings.Contains(feed.Detail, "starting") && !strings.Contains(feed.Detail, why) {
		t.Fatalf("with a watch that cannot start the feed says %+v", feed)
	}
	eventually(t, "the feed's reason", "true", func() string { return fmt.Sprint(strings.Contains(r.feed().Detail, why)) })

	// 10 ms doubling to 80 ms: about six starts in the first 300 ms, where
	// starting again at once would make thousands.
	time.Sleep(300 * time.Millisecond)
	if n := cv.starts.Load(); n < 3 || n > 12 {
		t.Fatalf("in 300 ms a watch that ends at once was started %d times, want a handful", n)
	}
	if n := pub.log.count(why); n != 1 {
		t.Fatalf("the same reason was logged %d times, want once", n)
	}

	cv.broken.Store(nil)
	cv.lines <- said(job(1, stateRunning))
	r.feedBecomes(t, feedLevel)
	r.becomes(t, "1:running:0:1 ")

	// A watch that ends after having worked: behind, then level again from
	// the first line of the next one, which carries every job.
	cv.ends <- errors.New("signal: killed")
	r.feedBecomes(t, feedBehind)
	cv.lines <- said(job(1, stateDone))
	r.feedBecomes(t, feedLevel)
	r.becomes(t, "1:done:0:1 ")
}

// cv going quiet without its watch ending is said, and so is stopping: a
// replica is never left reading "level" from a publisher that is not
// keeping up.
func TestSilenceAndStoppingAreSaid(t *testing.T) {
	cv := newScripted()
	times := quick
	times.saidNothing = 80 * time.Millisecond
	db := filepath.Join(t.TempDir(), "jobfacts.db")
	sock := filepath.Join(shortDir(t), "s")
	pub := serve(t, cv, db, sock, times)
	r := follow(t, sock, 1)
	cv.lines <- said(job(1, stateRunning))
	r.feedBecomes(t, feedLevel)

	if feed := r.feedBecomes(t, feedBehind); !strings.Contains(feed.Detail, "said nothing") {
		t.Fatalf("after cv went quiet the feed says %+v", feed)
	}
	if _, ok := r.verdict(1); ok {
		t.Fatal("the reader's rule gives a verdict from a feed that is behind")
	}
	cv.lines <- unchanged()
	r.feedBecomes(t, feedLevel)

	pub.stop()
	// Its database says so for whoever opens it next, and a publisher
	// started on it does not say level until cv has spoken.
	if stopped, _ := still(t, db, 5000); stopped.feed.State != feedBehind || stopped.feed.Detail != "stopped" {
		t.Fatalf("a stopped publisher's database says the feed is %+v", stopped.feed)
	} else {
		stopped.close()
	}
	serve(t, newScripted(), db, sock, times)
	if feed := r.feedBecomes(t, feedBehind); feed.Detail == "" {
		t.Fatalf("after a restart the replica's feed is %+v", feed)
	}
	if got := r.rows(); got != "1:running:0:1 " {
		t.Fatalf("after a restart the replica holds %q", got)
	}
	if _, ok := r.verdict(1); ok {
		t.Fatal("the reader's rule gives a verdict before the restarted publisher is level")
	}
}

// Review round 2, finding 2. An ending held from before is how one launch
// ended. It stands for a job cv no longer has only while cv's ledger shows
// that launch to be the job's last: the publisher may have been down while
// the job was started again and cleaned away.
func TestARetainedEndingNeedsProofThatItIsTheLast(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobfacts.db")
	p, _ := still(t, path, 100)
	failed := func(id int64) fact { return job(id, stateFailed) }
	p.take(ctx, said(failed(1), failed(2), failed(3), failed(4), job(5, stateDone)))
	agrees(t, p)
	p.close()

	// The publisher is down. Job 1 is resumed, passes, and is cleaned. Job
	// 2 is cleaned as it was. Job 3 is cleaned, and the ledger it was in is
	// replaced by one that gave its id to another job. Job 4 is cleaned,
	// and the ledger no longer knows the id at all. Job 5 is still there.
	p, _ = still(t, path, 100)
	if got, want := states(p), "1:failed:1 2:failed:1 3:failed:1 4:failed:1 5:done:1 "; got != want {
		t.Fatalf("the table as it was left is %q, want %q", got, want)
	}
	p.take(ctx, said(job(5, stateDone)).lost(was(1, 2), was(2, 1), gone{ID: 3, UID: "3-other", Attempt: 1}))
	agrees(t, p)
	if got, want := states(p), "1:unknown:2 2:failed:1 3:unknown:1 4:unknown:1 5:done:1 "; got != want {
		t.Fatalf("after the restart the table is %q, want %q: only job 2's ending is known to be its last", got, want)
	}
	if p.held[1].ExitCode != 0 || p.held[1].Finished != 0 || p.held[1].UID != "1-a" {
		t.Fatalf("job 1's row is %+v: it carries the exit code or time of a launch that was not the last", p.held[1])
	}

	// A cv that does not say which jobs are gone proves nothing: the feed
	// is not level, and no row changes.
	q, _ := still(t, ":memory:", 100)
	seen := []sighted{{fact: job(1, stateDone)}}
	q.take(ctx, sighting{At: nowMS(), Jobs: &seen})
	if q.feed.State != feedBehind || !strings.Contains(q.feed.Detail, "no longer has") || len(q.held) != 0 {
		t.Fatalf("after a sighting with no word of the gone jobs the feed is %+v and the table %q", q.feed, states(q))
	}
}

// Review round 2, finding 7. What cv says it cannot read is published as
// that, without a uid, and is never one of the endings.
func TestAnUnreadableJobIsPublishedAsThat(t *testing.T) {
	ctx := context.Background()
	p, log := still(t, ":memory:", 100)
	p.take(ctx, said(job(1, stateDone)))
	damaged := said()
	*damaged.Jobs = []sighted{{fact: fact{ID: 1, Attempt: 1, State: stateUnreadable}, Why: "its result has no exit code"}}
	p.take(ctx, damaged)
	agrees(t, p)
	if p.feed.State != feedLevel || states(p) != "1:unreadable:1 " || p.held[1].UID != "" {
		t.Fatalf("after cv said job 1 is unreadable the feed is %+v and the table %q (uid %q)", p.feed, states(p), p.held[1].UID)
	}
	if log.count("its result has no exit code") != 1 {
		t.Fatal("why cv cannot read the job was not logged once")
	}
	// It is kept however many jobs have ended since: cv still has it.
	q, _ := still(t, ":memory:", 1)
	*damaged.Jobs = append(*damaged.Jobs, sighted{fact: job(2, stateDone)}, sighted{fact: job(3, stateDone)},
		sighted{fact: fact{ID: 4, UID: "4-a", State: "unstarted"}})
	q.take(ctx, damaged)
	if got, want := states(q), "1:unreadable:1 3:done:1 4:unstarted:0 "; got != want {
		t.Fatalf("with room for one ended job the table is %q, want %q", got, want)
	}
}
