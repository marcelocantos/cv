// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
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

// 🎯T20: a cv -wait from the thread a notice goes to collects the notice;
// nothing is sent to that thread.
func TestAWaitFromTheNoticesThreadCollectsIt(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	w, err := l.attendJob("1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	// The job's own process, cvd and the sweep all try to deliver when
	// the job ends; each holds back while the waiter is live.
	l.DeliverJobNotice("1")
	l.SweepJobNotices()
	if n := sends(t, record); n != 0 {
		t.Fatalf("notice sent %d times while its thread was waiting", n)
	}

	if err := l.collectNotice(w.id, "1", "thread-1", JobDone); err != nil {
		t.Fatal(err)
	}
	sentAt, state, by := noticeRow(t, l)
	if sentAt == "" || state != string(JobDone) || !by.Valid || by.Int64 != w.id {
		t.Fatalf("notice row: sent_at=%q state=%q collected_by=%v, want it collected by waiter %d", sentAt, state, by, w.id)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 0 {
		t.Fatalf("collected notice was still sent %d times", n)
	}
}

// A waiter that lapses (killed outright) does not hold the notice back.
func TestALapsedWaiterLetsTheNoticeGo(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	w, err := l.attendJob("1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	l.DeliverJobNotice("1")
	if n := sends(t, record); n != 0 {
		t.Fatalf("notice sent %d times while its thread was waiting", n)
	}
	// The waiter stops renewing; its registration's expiry passes.
	if _, err := l.db.Exec(`UPDATE job_waiter SET expires_up_ms = 0 WHERE id = ?`, w.id); err != nil {
		t.Fatal(err)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 1 {
		t.Fatalf("notice sent %d times after its waiter lapsed, want 1", n)
	}
	if _, _, by := noticeRow(t, l); by.Valid {
		t.Fatalf("a sent notice is recorded as collected by %d", by.Int64)
	}
}

// A waiter that leaves before reporting (an error, or SIGTERM from
// `timeout`) sends the notice itself.
func TestAWaiterThatLeavesSendsTheNotice(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	w, err := l.attendJob("1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	l.DeliverJobNotice("1")
	if n := sends(t, record); n != 0 {
		t.Fatalf("notice sent %d times while its thread was waiting", n)
	}
	other, err := OpenLedger("") // Leave closes the waiter's own ledger
	if err != nil {
		t.Fatal(err)
	}
	w.l = other
	w.Leave()
	if n := sends(t, record); n != 1 {
		t.Fatalf("notice sent %d times after its waiter left, want 1", n)
	}
	// Collect after Leave does nothing.
	if err := w.Collect(JobDone); err != nil {
		t.Fatal(err)
	}
	if _, _, by := noticeRow(t, l); by.Valid {
		t.Fatalf("a sent notice is recorded as collected by %d", by.Int64)
	}
}

// A waiter from another thread neither holds back nor collects the
// notice: the notice exists to wake its own thread.
func TestAWaitFromAnotherThreadLeavesTheNoticeAlone(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	w, err := l.attendJob("1", "thread-2")
	if err != nil {
		t.Fatal(err)
	}
	l.DeliverJobNotice("1")
	if n := sends(t, record); n != 1 {
		t.Fatalf("notice sent %d times while another thread waited, want 1", n)
	}
	if err := l.collectNotice(w.id, "1", "thread-2", JobDone); err != nil {
		t.Fatal(err)
	}
	if _, _, by := noticeRow(t, l); by.Valid {
		t.Fatalf("another thread's waiter collected the notice (%d)", by.Int64)
	}
}

// A collect never takes a notice that a delivery has claimed: that one is
// being sent.
func TestACollectLeavesAClaimedNoticeToItsSender(t *testing.T) {
	t3, _ := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)

	p, err := l.claimNotice("1", nil)
	if err != nil || p == nil {
		t.Fatalf("claimNotice: %v, %v", p, err)
	}
	w, err := l.attendJob("1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.collectNotice(w.id, "1", "thread-1", JobDone); err != nil {
		t.Fatal(err)
	}
	if sentAt, _, by := noticeRow(t, l); sentAt != "" || by.Valid {
		t.Fatalf("collect took a claimed notice: sent_at=%q collected_by=%v", sentAt, by)
	}
}

// Webhook notices are never held back by a waiter.
func TestAWaiterDoesNotHoldBackAWebhook(t *testing.T) {
	t3, _ := fakeT3(t, 0, 0)
	l := endedJobWithT3Notice(t, t3)
	if _, err := l.db.Exec(`UPDATE job_notify SET kind = ?, target = 'http://127.0.0.1:1/hook' WHERE job_id = '1'`, NotifyWebhook); err != nil {
		t.Fatal(err)
	}
	if _, err := l.attendJob("1", "http://127.0.0.1:1/hook"); err != nil {
		t.Fatal(err)
	}
	p, err := l.claimNotice("1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil {
		t.Fatal("a waiter held back a webhook notice")
	}
}

// A live registration is renewed; a lapsed one stays lapsed.
func TestAWaiterRegistrationRenewsUntilItLapses(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	w, err := l.attendJob("1", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	held, _, err := l.renewWaiter(w.id, l.clock.Uptime()+leaseTTL)
	if err != nil || !held {
		t.Fatalf("renewing a live registration: held=%v err=%v", held, err)
	}
	if _, err := l.db.Exec(`UPDATE job_waiter SET expires_up_ms = 0 WHERE id = ?`, w.id); err != nil {
		t.Fatal(err)
	}
	held, _, err = l.renewWaiter(w.id, l.clock.Uptime()+time.Second)
	if err != nil || held {
		t.Fatalf("renewing a lapsed registration: held=%v err=%v", held, err)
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
