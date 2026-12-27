// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"os"
	"testing"
	"time"
)

// noticeRow is job 1's notice as the ledger records it.
func noticeRow(t *testing.T, l *Ledger) (sentAt, state string, collectedBy sql.NullInt64) {
	t.Helper()
	var sent, st sql.NullString
	if err := l.db.QueryRow(`SELECT sent_at, sent_state, collected_by FROM job_notify WHERE job_id = '1'`).
		Scan(&sent, &st, &collectedBy); err != nil {
		t.Fatal(err)
	}
	return sent.String, st.String, collectedBy
}

// holdJobNotice registers job 1's notice again, held, as cv -d -wait does.
func holdJobNotice(t *testing.T, l *Ledger, t3 string) {
	t.Helper()
	var lease int64
	if err := l.db.QueryRow(`SELECT lease_id FROM job_notify WHERE job_id = '1'`).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterJobNotice("1", lease, &NotifySpec{Kind: NotifyT3, Target: "thread-1", CLIPath: t3, Held: true}); err != nil {
		t.Fatal(err)
	}
}

// 🎯T21: a held notice is not sent; the waiting cv collects it.
func TestAHeldNoticeIsCollectedNotSent(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	holdJobNotice(t, l, t3)

	// The job's own process, cvd and the sweep all try to deliver when
	// the job ends; each leaves a held notice alone.
	l.DeliverJobNotice("1")
	l.SweepJobNotices()
	if n := sends(t, record); n != 0 {
		t.Fatalf("held notice sent %d times", n)
	}

	if _, err := l.collectNotice("1", JobDone, 4242, 0, ""); err != nil {
		t.Fatal(err)
	}
	sentAt, state, by := noticeRow(t, l)
	if sentAt == "" || state != string(JobDone) || !by.Valid || by.Int64 != 4242 {
		t.Fatalf("notice row: sent_at=%q state=%q collected_by=%v, want it collected by 4242", sentAt, state, by)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 0 {
		t.Fatalf("collected notice was still sent %d times", n)
	}
}

// A hold that lapses (its cv killed outright) lets the notice go.
func TestALapsedHoldLetsTheNoticeGo(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	holdJobNotice(t, l, t3)

	l.DeliverJobNotice("1")
	if n := sends(t, record); n != 0 {
		t.Fatalf("held notice sent %d times", n)
	}
	if _, err := l.db.Exec(`UPDATE job_notify SET held_up_ms = 0 WHERE job_id = '1'`); err != nil {
		t.Fatal(err)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 1 {
		t.Fatalf("notice sent %d times after its hold lapsed, want 1", n)
	}
	if _, _, by := noticeRow(t, l); by.Valid {
		t.Fatalf("a sent notice is recorded as collected by %d", by.Int64)
	}
}

// A cv that stops waiting before the end (a signal, an error) releases
// the hold and sends the notice itself; a later Collect does nothing.
func TestAReleasedHoldSendsTheNotice(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	holdJobNotice(t, l, t3)

	h, err := HoldNotice("1")
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if n := sends(t, record); n != 1 {
		t.Fatalf("notice sent %d times after its hold was released, want 1", n)
	}
	if err := h.Collect(JobDone); err != nil {
		t.Fatal(err)
	}
	if _, _, by := noticeRow(t, l); by.Valid {
		t.Fatalf("a sent notice is recorded as collected by %d", by.Int64)
	}
}

// Collection requires a hold, even for the target thread.
func TestAnUnheldNoticeCannotBeCollected(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	if _, err := l.collectNotice("1", JobDone, os.Getpid(), 0, "thread-1"); err != nil {
		t.Fatal(err)
	}
	if sentAt, _, by := noticeRow(t, l); sentAt != "" || by.Valid {
		t.Fatalf("an unheld notice was collected: sent_at=%q collected_by=%v", sentAt, by)
	}
	l.DeliverJobNotice("1")
	if n := sends(t, record); n != 1 {
		t.Fatalf("unheld notice sent %d times, want 1", n)
	}
}

// A collect never takes a notice that a delivery has claimed: that one is
// being sent.
func TestACollectLeavesAClaimedNoticeToItsSender(t *testing.T) {
	t3, _ := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	holdJobNotice(t, l, t3)
	if _, err := l.db.Exec(`UPDATE job_notify SET held_up_ms = 0 WHERE job_id = '1'`); err != nil {
		t.Fatal(err)
	}
	p, err := l.claimNotice("1", nil)
	if err != nil || p == nil {
		t.Fatalf("claimNotice: %v, %v", p, err)
	}
	if _, err := l.collectNotice("1", JobDone, os.Getpid(), 0, "thread-1"); err != nil {
		t.Fatal(err)
	}
	if sentAt, _, by := noticeRow(t, l); sentAt != "" || by.Valid {
		t.Fatalf("collect took a claimed notice: sent_at=%q collected_by=%v", sentAt, by)
	}
}

func TestLaterWaitCannotTakeASentOrClaimedNotice(t *testing.T) {
	t3, _ := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	if p, err := l.claimNotice("1", nil); err != nil || p == nil {
		t.Fatalf("claimNotice: %v, %v", p, err)
	}
	for _, state := range []string{"claimed", "sent"} {
		if state == "sent" {
			if err := l.finishNotice("1", NotifyT3, "thread-1", JobDone, ""); err != nil {
				t.Fatal(err)
			}
		}
		if h, err := HoldThreadNotice("1", "thread-1"); err != nil || h != nil {
			t.Fatalf("hold on %s notice: %v, %v", state, h, err)
		}
	}
}

func TestOverlappingWaitsKeepTheNoticeUntilTheLastWaiterLeaves(t *testing.T) {
	for _, collect := range []bool{false, true} {
		t3, record := fakeT3(t, 0, 0)
		l := endedJobWithT3Notice(t, t3)
		holdJobNotice(t, l, t3)
		starter, err := HoldNotice("1")
		if err != nil || starter == nil {
			t.Fatalf("starter hold: %v, %v", starter, err)
		}
		t.Cleanup(starter.Release)
		later, err := HoldThreadNotice("1", "thread-1")
		if err != nil || later == nil {
			t.Fatalf("later hold: %v, %v", later, err)
		}
		t.Cleanup(later.Release)
		starter.Release()
		l.SweepJobNotices()
		if n := sends(t, record); n != 0 {
			t.Fatalf("one waiter left and the notice was sent %d times", n)
		}
		if collect {
			if err := later.Collect(JobDone); err != nil {
				t.Fatal(err)
			}
		} else {
			later.Release()
		}
		l.SweepJobNotices()
		sent, _, by := noticeRow(t, l)
		want := 1
		if collect {
			want = 0
		}
		if sent == "" || by.Valid != collect || sends(t, record) != want {
			t.Fatalf("collect=%t, sent_at=%q collected_by=%v calls=%d", collect, sent, by, sends(t, record))
		}
	}
}

func TestLaterWaitCannotCollectAResumedAttempt(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	h, err := HoldThreadNotice("1", "thread-1")
	if err != nil || h == nil {
		t.Fatalf("hold: %v, %v", h, err)
	}
	defer h.Release()
	st := &JobStatus{Job: Job{ID: "1"}, State: JobFailed}
	if err := l.db.QueryRow("SELECT lease_id FROM job_notify WHERE job_id = '1'").Scan(&st.LeaseID); err != nil {
		t.Fatal(err)
	}
	next, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("1"), Owner: "resume", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.UpdateJobNoticeLease("1", next); err != nil {
		t.Fatal(err)
	}
	if err := h.CollectResult(st); err != nil {
		t.Fatal(err)
	}
	if err := l.End(next); err != nil {
		t.Fatal(err)
	}
	l.DeliverJobNotice("1")
	if _, _, by := noticeRow(t, l); by.Valid || sends(t, record) != 1 {
		t.Fatalf("resumed notice: collected_by=%v, calls=%d", by, sends(t, record))
	}
}

// The hold renews while held, waits for a notice still being registered,
// and stops once the hold is gone.
func TestANoticeHoldRenewsUntilItLapses(t *testing.T) {
	t3, _ := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	held, _, err := l.renewNoticeHold("2", l.clock.Uptime()+leaseTTL)
	if err != nil || !held {
		t.Fatalf("renewing before registration: held=%v err=%v, want held", held, err)
	}
	holdJobNotice(t, l, t3)
	held, _, err = l.renewNoticeHold("1", l.clock.Uptime()+leaseTTL)
	if err != nil || !held {
		t.Fatalf("renewing a live hold: held=%v err=%v", held, err)
	}
	if _, err := l.db.Exec(`UPDATE job_notify SET held_up_ms = 0 WHERE job_id = '1'`); err != nil {
		t.Fatal(err)
	}
	held, _, err = l.renewNoticeHold("1", l.clock.Uptime()+time.Second)
	if err != nil || held {
		t.Fatalf("renewing a lapsed hold: held=%v err=%v, want not held", held, err)
	}
}

// The observer counts a collected notice as handled.
func TestTheObserverCountsACollectedNoticeAsHandled(t *testing.T) {
	st := &JobStatus{Job: Job{ID: "1"}, State: JobFailed, ExitCode: 1}
	n := noticeRecord{Thread: "thread-1", SentAt: "2026-12-08T00:00:00Z", SentState: string(JobFailed), Collected: true}
	th := &threadView{Complete: true}
	v := judgeJob(st, n, th, nil, "", time.Hour, time.Minute)
	if v == nil || v.Verdict != verdictHealthy {
		t.Fatalf("verdict = %+v, want healthy", v)
	}
}

// 26 Dec 2026: a coordinator was told of every healthy job a worker was
// already waiting for. It now hears of one that failed, or that nobody
// waited for to its end. A thread that is not listed keeps its notice.
func TestACoordinatorIsToldOnlyWhatItsWorkersWaitDoesNotSettle(t *testing.T) {
	const listed = "# the overseer\nthread-1 # its id\n"
	for _, c := range []struct {
		name, list string
		wait       bool
		state      JobState
		leave      bool
		sends      int
	}{
		{"done, a worker waited", listed, true, JobDone, false, 0},
		{"failed, a worker waited", listed, true, JobFailed, false, 1},
		{"cancelled, a worker waited", listed, true, JobCancelled, false, 1},
		{"interrupted, a worker waited", listed, true, JobInterrupted, false, 1},
		{"the worker left before the end", listed, true, JobDone, true, 1},
		{"nobody waited", listed, false, JobDone, false, 1},
		{"not a coordinator", "", true, JobDone, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CV_CONFIG_HOME", t.TempDir())
			t3, record := fakeT3(t, 0, 0)
			l := endedJobWithT3Notice(t, t3)
			path, err := CoordinatorsFile()
			if err != nil {
				t.Fatal(err)
			}
			if c.list != "" {
				if err := os.WriteFile(path, []byte(c.list), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.wait {
				h, err := HoldThreadNotice("1", "worker")
				if err != nil || (h != nil) != (c.list != "") {
					t.Fatalf("a worker's hold: %v, %v", h, err)
				}
				l.SweepJobNotices()
				if c.list != "" && sends(t, record) != 0 {
					t.Fatal("sent while the worker waited")
				}
				if c.leave {
					h.Release()
				} else if err := h.Collect(c.state); err != nil {
					t.Fatal(err)
				}
			}
			l.SweepJobNotices()
			if n := sends(t, record); n != c.sends {
				t.Fatalf("sent %d times, want %d", n, c.sends)
			}
		})
	}
}
