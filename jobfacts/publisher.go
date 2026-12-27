// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/marcelocantos/sqlpipe/go/sqlpipe"
	"github.com/marcelocantos/sqlpipe/go/sqlpipe/transport/ws"
)

// schemaDDL is what is published: the jobs, and how far the jobs can be
// believed.
//
// job: id is cv's job id. uid names that job and no other: a waiter that
// has seen a job's uid can tell it from any other job that turns up under
// the same id (cv does not reuse ids, but a registry that was wiped starts
// again from 1). attempt is which launch of the job the row is true of, 2
// once it has been resumed: (uid, attempt) is whose ending a row is, and a
// reader that waits for one job's launch to end takes no other's. state is
// cv's own word (running, done, failed, cancelled, interrupted, unstarted,
// unreadable) or unknown: cv no longer has the job, and how its latest
// launch ended is not known. Only done, failed and cancelled are endings.
// uid is ” only for unreadable. exit_code means something for done and
// failed. label is the name the submitter gave the job (-label). created
// and finished are milliseconds since 1970, 0 when not known.
//
// Nothing here says what the job runs or where: a reader of this table
// learns that job 12 "gate" failed, and no more.
//
// feed has one row, id 1. level is when the job table was last level with
// cv, in milliseconds since 1970: every row was true of cv at some moment
// after it. state is level, or behind when cv-jobfacts knows it is not
// keeping up, and then detail says why. A row is a verdict only for a
// reader that finds state level and a level no older than its own
// question; anything else is "not known yet", never "ended".
const schemaDDL = `CREATE TABLE job (
  id INTEGER PRIMARY KEY,
  uid TEXT NOT NULL DEFAULT '',
  attempt INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  exit_code INTEGER NOT NULL DEFAULT 0,
  label TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL DEFAULT 0,
  finished INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE feed (
  id INTEGER PRIMARY KEY,
  state TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  level INTEGER NOT NULL DEFAULT 0
);`

const (
	stateRunning     = "running"
	stateInterrupted = "interrupted"
	stateDone        = "done"
	stateFailed      = "failed"
	stateCancelled   = "cancelled"
	// cv's word for a job whose record or result is there and cannot be
	// believed. It is the one state cv says without a uid.
	stateUnreadable = "unreadable"
	// stateUnknown is this program's word, not cv's: cv has no record of
	// the job now, and nothing shows that the ending last seen, if one was,
	// is the ending of its latest launch.
	stateUnknown = "unknown"

	feedLevel  = "level"
	feedBehind = "behind"
)

// The times a publisher keeps. A test shortens them.
type timing struct {
	// With nothing changed, the level is written this often while a
	// replica is connected: it is how a reader tells a publisher that is
	// keeping up from one that has stopped.
	stampEvery time.Duration
	// cv says where the jobs stand twice a second. After this long with
	// nothing said the feed is behind, and says so.
	saidNothing time.Duration
	// A watch that has said nothing for this long is stopped and started
	// again. It is long because a first look at a large registry on a
	// loaded machine is slow, and a watch stopped for being slow never
	// finishes one.
	watchPatience time.Duration
	// A watch that ends is started again after watchAgain, doubling up to
	// watchAgainMax; one that ran for that long starts the count again.
	watchAgain, watchAgainMax time.Duration
}

var usualTiming = timing{
	stampEvery:    10 * time.Second,
	saidNothing:   15 * time.Second,
	watchPatience: 2 * time.Minute,
	watchAgain:    time.Second,
	watchAgainMax: 30 * time.Second,
}

// A fact is one row of job, and one job of a sighting.
type fact struct {
	ID       int64  `json:"id"`
	UID      string `json:"uid"`
	Attempt  int64  `json:"attempt"`
	State    string `json:"state"`
	ExitCode int64  `json:"exit_code"`
	Label    string `json:"label"`
	Created  int64  `json:"created"`
	Finished int64  `json:"finished"`
}

// A sighted is a job in a sighting: its fact, and for one that is
// unreadable, what cannot be read. That is logged and not published.
type sighted struct {
	fact
	Why string `json:"why"`
}

// A gone is a job cv's ledger knows and its registry no longer has
// (cv.JobGone): the uid the ledger gave the id out with, "" for an id from
// before it did that, and how many times the job was launched.
type gone struct {
	ID      int64  `json:"id"`
	UID     string `json:"uid"`
	Attempt int64  `json:"attempt"`
}

// A sighting is one line of cv -watch-jobs (cv.JobSighting): when cv
// looked, every job it has, and the newest of those it no longer has; or
// nothing of either when it stands as last said.
type sighting struct {
	At    int64      `json:"at"`
	Jobs  *[]sighted `json:"jobs"`
	Gone  *[]gone    `json:"gone"`
	Error string     `json:"error"`
}

// A feedRow is the one row of feed.
type feedRow struct {
	State  string
	Detail string
	Level  int64
}

// A source says where cv's jobs stand. cv is the one that knows.
type source interface {
	// watch hands over sightings until the watch ends, and returns why it
	// ended. It returns when ctx ends.
	watch(ctx context.Context, got func(sighting)) error
}

// cvWatch is cv -watch-jobs: one process, however many jobs there are.
type cvWatch struct {
	path      string
	stateHome string
	patience  time.Duration

	// How many watches have been started, how many are running now, and
	// the process of the latest.
	started, running, pid atomic.Int32
}

func (c *cvWatch) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.path, args...)
	// cv reads who is asking from the environment, and a job's own process
	// is marked there too. This program is nobody's thread and no job.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "T3CODE_") || strings.HasPrefix(name, "CV_JOB") {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	if c.stateHome != "" {
		cmd.Env = append(cmd.Env, "CV_STATE_HOME="+c.stateHome)
	}
	return cmd
}

// lastWords keeps the end of what a process wrote, to say why it ended.
type lastWords struct {
	mu  sync.Mutex
	buf []byte
}

func (l *lastWords) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	if over := len(l.buf) - 2048; over > 0 {
		l.buf = l.buf[over:]
	}
	return len(p), nil
}

func (l *lastWords) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(string(l.buf))
}

func (c *cvWatch) watch(ctx context.Context, got func(sighting)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.command(ctx, "-watch-jobs")
	cmd.WaitDelay = 2 * time.Second
	var said lastWords
	cmd.Stderr = &said
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	c.pid.Store(int32(cmd.Process.Pid))
	c.started.Add(1)
	c.running.Add(1)
	defer c.running.Add(-1)
	// A watch that stops speaking without ending is stopped, so that
	// another can be started.
	spoke := make(chan struct{}, 1)
	var silent atomic.Bool
	go func() {
		t := time.NewTimer(c.patience)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-spoke:
				t.Reset(c.patience)
			case <-t.C:
				silent.Store(true)
				cancel()
				return
			}
		}
	}()
	var unreadable error
	lines := bufio.NewReaderSize(out, 1<<16)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			break
		}
		var s sighting
		if err := json.Unmarshal(line, &s); err != nil || s.At <= 0 {
			unreadable = fmt.Errorf("it wrote a line that cannot be read: %.120q", line)
			break
		}
		select {
		case spoke <- struct{}{}:
		default:
		}
		got(s)
	}
	cancel()
	err = cmd.Wait()
	switch {
	case silent.Load():
		return fmt.Errorf("it said nothing for %s and was stopped", c.patience)
	case unreadable != nil:
		return unreadable
	case said.String() != "":
		return fmt.Errorf("%v: %s", err, said.String())
	case err == nil:
		return errors.New("it exited")
	}
	return err
}

// A publisher keeps the job table level with cv and serves it.
//
// It holds no events and remembers no order. cv says where every job
// stands (a sighting); the table is made to say the same; that is all. A
// job that was resumed, a job that turned up late, a job whose record cv
// removed and a write that failed are all one case: the table differs from
// the latest sighting, and the next pass makes it agree.
type publisher struct {
	db     *sqlpipe.Database
	master *sqlpipe.Master
	server *ws.Server
	source source
	keep   int
	times  timing
	logf   func(string, ...any)

	sightings chan sighting
	problems  chan string
	// levelWanted is when a replica last connected, in ms: the level is
	// written at every sighting until it is past that, so that a reader
	// who has just asked is told how level the table is now.
	levelWanted atomic.Int64
	// readers is how many replicas are connected.
	readers func() int

	// The rest belongs to run.
	held      map[int64]fact // the rows of job, as they are in the database
	feed      feedRow        // the row of feed, likewise
	want      []fact         // the latest sighting of every job
	gone      map[int64]gone // the latest sighting of the jobs cv no longer has
	wantSaid  []sighted      // want and gone as cv said them, for checking one
	goneSaid  []gone         // half against the other
	sighted   bool           // want and gone have both been set
	owed      bool           // the table may differ from want
	unflushed bool           // a commit has not been sent to the replicas
	refused   string         // why the latest sighting of every job was not believed
	noted     map[string]bool

	// failWrite and failFlush, when a test sets them, fail a statement of
	// a write (rows, drops or feed) or a flush before it is made.
	failWrite func(stage string) error
	failFlush func() error
}

func openPublisher(dbPath string, src source, keep int) (*publisher, error) {
	db, err := sqlpipe.OpenDatabase(dbPath)
	if err != nil {
		return nil, err
	}
	if dbPath != ":memory:" {
		if err := os.Chmod(dbPath, 0o600); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := db.Migrate(schemaDDL); err != nil {
		db.Close()
		return nil, err
	}
	master, err := sqlpipe.NewMaster(db, sqlpipe.MasterConfig{})
	if err != nil {
		db.Close()
		return nil, err
	}
	p := &publisher{db: db, master: master, source: src, keep: keep, times: usualTiming,
		logf: func(string, ...any) {}, sightings: make(chan sighting), problems: make(chan string)}
	// Every replica is served through a view, so that the scope it asks
	// for is the scope it is sent. The tables are all there is to see, so
	// the view sets no limit of its own.
	p.server = &ws.Server{Master: master, View: func(*http.Request) (*sqlpipe.MasterViewConfig, error) {
		p.levelWanted.Store(time.Now().UnixMilli())
		return &sqlpipe.MasterViewConfig{}, nil
	}, OnError: func(err error) {
		// A replica that hangs up has ended nothing that needs saying.
		if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			p.logf("cv-jobfacts: a replica's connection ended: %v", err)
		}
	}}
	p.readers = p.server.Replicas
	if p.held, err = p.rows(); err != nil {
		p.close()
		return nil, err
	}
	if p.feed, err = p.feedRow(); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *publisher) close() {
	_ = p.master.Close()
	_ = p.db.Close()
}

// rows are the rows of job, by id.
func (p *publisher) rows() (map[int64]fact, error) {
	r, err := p.db.Query("SELECT id, uid, attempt, state, exit_code, label, created, finished FROM job")
	if err != nil {
		return nil, err
	}
	out := make(map[int64]fact, len(r.Rows))
	for _, row := range r.Rows {
		f := fact{ID: asInt(row[0]), UID: asText(row[1]), Attempt: asInt(row[2]), State: asText(row[3]),
			ExitCode: asInt(row[4]), Label: asText(row[5]), Created: asInt(row[6]), Finished: asInt(row[7])}
		out[f.ID] = f
	}
	return out, nil
}

func (p *publisher) feedRow() (feedRow, error) {
	r, err := p.db.Query("SELECT state, detail, level FROM feed WHERE id = 1")
	if err != nil || len(r.Rows) == 0 {
		return feedRow{}, err
	}
	return feedRow{State: asText(r.Rows[0][0]), Detail: asText(r.Rows[0][1]), Level: asInt(r.Rows[0][2])}, nil
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func asText(v any) string { s, _ := v.(string); return s }

// ended is a state a launch stays in: how it ended. Every other state is
// not an ending.
func ended(state string) bool {
	return state == stateDone || state == stateFailed || state == stateCancelled
}

// table is what job should hold, given the latest sighting and what it
// holds now. It is a function of those alone.
//
//   - Every job in the sighting has its row as sighted.
//   - A job cv no longer has keeps the row of how it ended only with proof
//     that this was its last launch: cv's ledger still knows the id as that
//     job's, by the uid it reserved the id with, and has no launch of it
//     after the one whose ending the row holds. The ledger never forgets a
//     launch, so a job that was started again while nobody was watching and
//     then cleaned away is found out here.
//   - Any other job cv no longer has is unknown, which is not a verdict:
//     it was last seen unfinished, or it was launched again and nobody saw
//     how that ended, or the ledger does not know it (another ledger), or
//     the ledger has no uid for the id (a job from before ids were
//     reserved: once its record is gone nothing proves that the launches
//     the ledger counts are that job's and not another registry's).
//   - A job cv has that has not ended is always kept. Of the rest, the
//     newest keep are.
func table(want []fact, lost map[int64]gone, held map[int64]fact, keep int) map[int64]fact {
	next := make(map[int64]fact, len(want))
	for _, f := range want {
		next[f.ID] = f
	}
	for id, h := range held {
		if _, has := next[id]; has {
			continue
		}
		g, known := lost[id]
		same := known && h.UID != "" && g.UID == h.UID
		if !(ended(h.State) && same && g.Attempt == h.Attempt) {
			h.State, h.ExitCode, h.Finished = stateUnknown, 0, 0
		}
		if same && g.Attempt > h.Attempt {
			// How many launches it had is known, though not how the last
			// one ended: a reader that was told of an earlier one's ending
			// can see that it is no longer the latest.
			h.Attempt = g.Attempt
		}
		next[id] = h
	}
	var over []int64
	for id, f := range next {
		if ended(f.State) || f.State == stateUnknown {
			over = append(over, id)
		}
	}
	if len(over) > keep {
		slices.Sort(over)
		for _, id := range over[:len(over)-keep] {
			delete(next, id)
		}
	}
	return next
}

// checked returns a reason not to believe a sighting's jobs, or "".
func checked(jobs []sighted, lost []gone) string {
	seen := make(map[int64]bool, len(jobs))
	for _, f := range jobs {
		switch {
		case f.ID <= 0, f.State == "", f.Attempt < 0:
			return fmt.Sprintf("cv named a job without an id, a state or a launch count: %+v", f.fact)
		case f.UID == "" && f.State != stateUnreadable:
			return fmt.Sprintf("cv said job %d is %s without saying which job it is (no uid)", f.ID, f.State)
		case f.State == stateUnknown:
			return fmt.Sprintf("cv said job %d is %q, which is not a state of cv's", f.ID, f.State)
		case ended(f.State) && f.Attempt < 1:
			return fmt.Sprintf("cv said job %d is %s without saying which launch ended", f.ID, f.State)
		case seen[f.ID]:
			return fmt.Sprintf("cv named job %d twice", f.ID)
		}
		seen[f.ID] = true
	}
	away := make(map[int64]bool, len(lost))
	for _, g := range lost {
		switch {
		case g.ID <= 0, g.Attempt < 0:
			return fmt.Sprintf("cv named a job it no longer has without an id or a launch count: %+v", g)
		case away[g.ID]:
			return fmt.Sprintf("cv named job %d twice among those it no longer has", g.ID)
		case seen[g.ID]:
			return fmt.Sprintf("cv said it has job %d and that it no longer has it", g.ID)
		}
		away[g.ID] = true
	}
	return ""
}

// write makes the database hold next and feed, and holds them here too.
//
// It is three statements at most, each whole or not at all: the rows that
// differ, the rows that go, then the feed row. They are not one
// transaction, because the transport reads this connection from its own
// goroutines and must not find one open. The order makes that safe: a
// reader between two of them sees newer rows under an older level, which
// claims less than is true. A failure leaves what was written written and
// held, and the rest for the next pass.
func (p *publisher) write(next map[int64]fact, feed feedRow) error {
	var puts []fact
	var drops []int64
	for id, f := range next {
		if was, has := p.held[id]; !has || was != f {
			puts = append(puts, f)
		}
	}
	for id := range p.held {
		if _, has := next[id]; !has {
			drops = append(drops, id)
		}
	}
	fails := func(stage string) error {
		if p.failWrite != nil {
			return p.failWrite(stage)
		}
		return nil
	}
	if len(puts) > 0 {
		rows, err := json.Marshal(puts)
		if err == nil {
			err = fails("rows")
		}
		if err == nil {
			err = p.db.Exec(`INSERT INTO job (id, uid, attempt, state, exit_code, label, created, finished)
 SELECT json_extract(value, '$.id'), json_extract(value, '$.uid'), json_extract(value, '$.attempt'),
  json_extract(value, '$.state'), json_extract(value, '$.exit_code'), json_extract(value, '$.label'),
  json_extract(value, '$.created'), json_extract(value, '$.finished')
 FROM json_each(?) WHERE true
 ON CONFLICT(id) DO UPDATE SET uid=excluded.uid, attempt=excluded.attempt, state=excluded.state, exit_code=excluded.exit_code,
  label=excluded.label, created=excluded.created, finished=excluded.finished`, string(rows))
		}
		if err != nil {
			return err
		}
		p.unflushed = true
		for _, f := range puts {
			p.held[f.ID] = f
		}
	}
	if len(drops) > 0 {
		ids, err := json.Marshal(drops)
		if err == nil {
			err = fails("drops")
		}
		if err == nil {
			err = p.db.Exec("DELETE FROM job WHERE id IN (SELECT value FROM json_each(?))", string(ids))
		}
		if err != nil {
			return err
		}
		p.unflushed = true
		for _, id := range drops {
			delete(p.held, id)
		}
	}
	if feed != p.feed {
		err := fails("feed")
		if err == nil {
			err = p.db.Exec(`INSERT INTO feed (id, state, detail, level) VALUES (1, ?, ?, ?)
 ON CONFLICT(id) DO UPDATE SET state=excluded.state, detail=excluded.detail, level=excluded.level`,
				feed.State, feed.Detail, feed.Level)
		}
		if err != nil {
			return err
		}
		p.unflushed = true
		p.feed = feed
	}
	return nil
}

// flush sends what was committed to the replicas. One that fails is tried
// again at the next sighting.
func (p *publisher) flush(ctx context.Context) {
	if !p.unflushed {
		return
	}
	var err error
	if p.failFlush != nil {
		err = p.failFlush()
	}
	if err == nil {
		err = p.server.Flush(ctx)
	}
	if err != nil {
		p.note("cv-jobfacts: what was written could not be sent to the replicas, and will be sent again: %v", err)
		return
	}
	p.unflushed = false
}

// note logs a fault once for as long as it lasts: it is said again only
// after the feed has been level in between.
func (p *publisher) note(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if p.noted[msg] {
		return
	}
	if p.noted == nil {
		p.noted = map[string]bool{}
	}
	p.noted[msg] = true
	p.logf("%s", msg)
}

// behind records that the table is not being kept level, and why. The rows
// stay as they are: what they say was true when it was written, and the
// feed row now says it may not be.
func (p *publisher) behind(ctx context.Context, why string) {
	p.note("cv-jobfacts: behind cv: %s", why)
	if err := p.write(p.held, feedRow{State: feedBehind, Detail: why, Level: p.feed.Level}); err != nil {
		p.note("cv-jobfacts: the feed could not be marked behind: %v", err)
		return
	}
	p.flush(ctx)
}

// latest is the jobs and the gone jobs as they stand with s taken: each
// half is s's when s carries it, and the last one believed when it does
// not.
func (p *publisher) latest(s sighting) ([]sighted, []gone) {
	jobs, lost := p.wantSaid, p.goneSaid
	if s.Jobs != nil {
		jobs = *s.Jobs
	}
	if s.Gone != nil {
		lost = *s.Gone
	}
	return jobs, lost
}

// take brings the table level with a sighting.
func (p *publisher) take(ctx context.Context, s sighting) {
	if s.Error != "" {
		p.behind(ctx, "cv could not read its jobs: "+s.Error)
		return
	}
	if s.Jobs != nil || s.Gone != nil {
		// A sighting that cannot be believed is not published, and neither
		// is a later line that says "as last said" of it. Each half is
		// checked against the other as it now stands.
		jobs, lost := p.latest(s)
		if p.refused = checked(jobs, lost); p.refused == "" {
			if s.Jobs != nil {
				p.want, p.wantSaid = make([]fact, len(jobs)), jobs
				for i, j := range jobs {
					p.want[i] = j.fact
					if j.Why != "" {
						p.note("cv-jobfacts: cv cannot read job %d, and says so: %s", j.ID, j.Why)
					}
				}
			}
			if s.Gone != nil {
				p.gone, p.goneSaid = make(map[int64]gone, len(lost)), lost
				for _, g := range lost {
					p.gone[g.ID] = g
				}
			}
			p.sighted = p.want != nil && p.gone != nil
			p.owed = true
		}
	}
	switch {
	case p.refused != "":
		p.behind(ctx, p.refused)
		return
	case !p.sighted:
		// cv's first line carries every job it has and those it no longer
		// has. One that does not says nothing this program can use: the
		// endings held here cannot be shown to be the last without it.
		why := "cv has not yet said where its jobs stand"
		if p.want != nil {
			why = "cv does not say which jobs it no longer has (a cv older than this cv-jobfacts)"
		}
		p.behind(ctx, why)
		return
	}
	was := p.feed.State
	// The level is written when the feed does not say level, when a
	// replica has connected since it was written, and now and then while
	// one is connected. Not at every change: a row that is newer than the
	// level claims less than is true, and a reader scoped to one job is
	// then sent nothing when another job changes. And not with nobody
	// connected: whoever connects next is told the level then.
	feed := p.feed
	if feed.State != feedLevel || feed.Level < p.levelWanted.Load() ||
		(s.At-feed.Level >= p.times.stampEvery.Milliseconds() && p.readers() > 0) {
		feed = feedRow{State: feedLevel, Level: s.At}
	}
	next := p.held
	if p.owed {
		next = table(p.want, p.gone, p.held, p.keep)
	}
	if err := p.write(next, feed); err != nil {
		// The sighting is kept: the next line, changed or not, tries what
		// is left of this write again.
		p.behind(ctx, fmt.Sprintf("the table could not be written, and will be written again: %v", err))
		return
	}
	p.owed = false
	p.flush(ctx)
	if was != feedLevel && !p.unflushed {
		p.logf("cv-jobfacts: level with cv: %d job(s) published of the %d cv has", len(p.held), len(p.want))
		p.noted = nil
	}
}

// supervise keeps one watch running until ctx ends.
func (p *publisher) supervise(ctx context.Context) {
	again := p.times.watchAgain
	for ctx.Err() == nil {
		started := time.Now()
		err := p.source.watch(ctx, func(s sighting) {
			select {
			case p.sightings <- s:
			case <-ctx.Done():
			}
		})
		if ctx.Err() != nil {
			return
		}
		select {
		case p.problems <- fmt.Sprintf("the watch on cv's jobs ended: %v", err):
		case <-ctx.Done():
			return
		}
		if time.Since(started) >= p.times.watchAgainMax {
			again = p.times.watchAgain
		}
		if !sleep(ctx, again) {
			return
		}
		again = min(again*2, p.times.watchAgainMax)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// run publishes until ctx ends. Every write is made here.
func (p *publisher) run(ctx context.Context) {
	// What the database holds is from before this start: true then, not
	// known to be true now.
	p.behind(ctx, "starting: not yet level with cv")
	var watching sync.WaitGroup
	watching.Add(1)
	go func() {
		defer watching.Done()
		p.supervise(ctx)
	}()
	quiet := time.NewTimer(p.times.saidNothing)
	defer quiet.Stop()
	for {
		select {
		case <-ctx.Done():
			watching.Wait()
			// Left in the database for whoever opens it next, and said to
			// the replicas that are there. A replica may lose it to the
			// socket closing behind it, and must not need it: a connection
			// that is gone is reason enough to believe no row.
			last, cancel := context.WithTimeout(context.Background(), time.Second)
			p.behind(last, "stopped")
			cancel()
			return
		case s := <-p.sightings:
			quiet.Reset(p.times.saidNothing)
			p.take(ctx, s)
		case why := <-p.problems:
			p.behind(ctx, why)
		case <-quiet.C:
			p.behind(ctx, fmt.Sprintf("cv has said nothing of its jobs for %s", p.times.saidNothing))
			quiet.Reset(p.times.saidNothing)
		}
	}
}
