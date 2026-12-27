// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Job-end notifications: outbound HTTP webhooks (with optional single-use
// bearer token or unguessable URL) and built-in T3 Code thread messages.
//
// Delivery state lives in the ledger's job_notify table, tied to the job's
// liveness lease. When a job ends cleanly or is cancelled, that process
// delivers the notice at once. When a job's supervisor dies without a
// chance to clean up, its lease lapses and the next cv process to visit
// the ledger delivers the notice once. Delivery claims are atomic in
// SQLite so a single-use webhook token is never spent twice.

package cv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const (
	NotifyWebhook = "webhook"
	NotifyT3      = "t3"

	notifyHTTPTimeout  = 10 * time.Second
	notifyMaxAttempts  = 4
	notifyBackoffStart = 100 * time.Millisecond
	notifyBackoffCap   = 2 * time.Second

	// The longest one delivery can take: every attempt running to its
	// timeout, with the longest pause between each. A claim must outlast
	// it, or a second cv process claims the notice and sends it again
	// while the first is still sending.
	notifyWorstDelivery = notifyMaxAttempts*(max(notifyHTTPTimeout, notifyT3TimeoutDefault)+notifyT3PipeGrace) +
		(notifyMaxAttempts-1)*notifyBackoffCap
	notifyClaimTTL = notifyWorstDelivery + notifyClaimMargin
	// Room for the ledger writes around the sends.
	notifyClaimMargin = 10 * time.Second

	// `t3 thread send` starts the T3 app's command-line client, which can
	// take several seconds on a loaded machine.
	notifyT3TimeoutDefault = 30 * time.Second
	notifyT3PipeGrace      = time.Second
)

// notifyT3Timeout bounds one `t3 thread send`. A variable so a test can
// reach a timeout without waiting for the real one.
var notifyT3Timeout = notifyT3TimeoutDefault

// errSendUncertain marks a send that may have been delivered: it timed
// out after the receiver could already have accepted it. Sending again
// risks a duplicate, so such a notice is recorded as sent, with the
// uncertainty as its last error.
var errSendUncertain = errors.New("may have been delivered")

// NotifySpec describes how cv notifies the caller when a detached job ends.
type NotifySpec struct {
	Kind    string // NotifyWebhook or NotifyT3
	Target  string // webhook URL or T3 thread id
	Token   string // optional bearer token (scrubbed after delivery)
	CLIPath string // path to t3 binary (for NotifyT3)
	// Held is set when the submitter waits for the job itself
	// (cv -d -wait). The notice is then held from the moment it is
	// registered. A later wait in the same thread can also hold it.
	Held bool
}

// ValidateWebhookURL checks that raw is a well-formed http or https URL.
func ValidateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid webhook URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid webhook URL %q: want http:// or https:// with host", raw)
	}
	return nil
}

// JobNoticePayload is the JSON body POSTed to a webhook when a job ends.
type JobNoticePayload struct {
	Event    string    `json:"event"`
	JobID    string    `json:"job_id"`
	State    JobState  `json:"state"`
	ExitCode int       `json:"exit_code"`
	Dir      string    `json:"dir"`
	Args     []string  `json:"args"`
	Attempts int       `json:"attempts"`
	Created  time.Time `json:"created"`
	Finished time.Time `json:"finished,omitempty"`
	LogPath  string    `json:"log_path"`
}

type pendingNotice struct {
	jobID   string
	leaseID int64
	kind    string
	target  string
	token   string
	cliPath string
}

// RegisterJobNotice records a notification target for jobID tied to leaseID.
func (l *Ledger) RegisterJobNotice(jobID string, leaseID int64, spec *NotifySpec) error {
	if spec == nil {
		return nil
	}
	return l.write(l.patience(), func(tx *sql.Tx) error {
		var heldUntil int64
		var heldBoot string
		if spec.Held {
			heldUntil, heldBoot = l.uptimeMS()+leaseTTL.Milliseconds(), l.clock.BootID()
		}
		_, err := tx.Exec(`
			INSERT INTO job_notify (job_id, lease_id, kind, target, token, cli_path, held_up_ms, held_boot_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(job_id) DO UPDATE SET
				lease_id = excluded.lease_id,
				kind = excluded.kind,
				target = excluded.target,
				token = excluded.token,
				cli_path = excluded.cli_path,
				held_up_ms = excluded.held_up_ms,
				held_boot_id = excluded.held_boot_id,
				sent_at = NULL,
				sent_state = NULL,
				collected_by = NULL,
				last_error = '',
				attempts = 0,
				claim_up_ms = 0,
				claim_boot_id = ''`,
			jobID, leaseID, spec.Kind, spec.Target, spec.Token, spec.CLIPath, heldUntil, heldBoot)
		return err
	})
}

// UpdateJobNoticeLease binds an unsent notification for jobID to a resumed
// attempt's lease so it waits for the new attempt to end.
func (l *Ledger) UpdateJobNoticeLease(jobID string, leaseID int64) error {
	return l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE job_notify SET lease_id = ?, claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND sent_at IS NULL`,
			leaseID, jobID)
		return err
	})
}

// claimNotice atomically claims one unsent notification whose job lease is
// no longer live and that no live hold keeps back (🎯T21, 🎯T51).
// If jobID is non-empty, only that job is
// considered.
// Jobs in skip are ignored during this sweep.
func (l *Ledger) claimNotice(jobID string, skip map[string]bool) (*pendingNotice, error) {
	var claimed *pendingNotice
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		claimed = nil
		now := l.uptimeMS()
		boot := l.clock.BootID()

		query := `
			SELECT n.job_id, n.lease_id, n.kind, n.target, n.token, n.cli_path
			FROM job_notify n
			WHERE n.sent_at IS NULL
			  AND (n.claim_boot_id <> ? OR n.claim_up_ms <= ?)
			  AND NOT EXISTS (
			      SELECT 1 FROM lease l
			      WHERE l.id = n.lease_id AND ` + leaseCounts + `
			  )
			  AND NOT (n.held_boot_id = ? AND n.held_up_ms > ?)`
		args := []any{boot, now, boot, now, boot, now}
		if jobID != "" {
			query += ` AND n.job_id = ?`
			args = append(args, jobID)
		}

		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		var candidate *pendingNotice
		for rows.Next() {
			var p pendingNotice
			if err := rows.Scan(&p.jobID, &p.leaseID, &p.kind, &p.target, &p.token, &p.cliPath); err != nil {
				rows.Close()
				return err
			}
			if skip[p.jobID] {
				continue
			}
			candidate = &p
			break
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if candidate == nil {
			return nil
		}
		res, err := tx.Exec(`
			UPDATE job_notify
			SET claim_up_ms = ?, claim_boot_id = ?, attempts = attempts + 1
			WHERE job_id = ? AND sent_at IS NULL`,
			now+notifyClaimTTL.Milliseconds(), boot, candidate.jobID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			claimed = candidate
		}
		return nil
	})
	return claimed, err
}

func (l *Ledger) finishNotice(jobID, kind, target string, state JobState, permErr string) error {
	redacted := redactNoticeTarget(kind, target)
	return l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE job_notify
			SET sent_at = ?, sent_state = ?, last_error = ?, token = '', target = ?, claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND sent_at IS NULL`,
			l.wallText(), string(state), permErr, redacted, jobID)
		return err
	})
}

func (l *Ledger) releaseNoticeClaim(jobID string, lastErr string) error {
	return l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE job_notify
			SET last_error = ?, claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND sent_at IS NULL`,
			lastErr, jobID)
		return err
	})
}

// redactNoticeTarget removes secret path/query material from a spent
// webhook URL before leaving the completed row in history.
func redactNoticeTarget(kind, target string) string {
	if kind != NotifyWebhook {
		return target
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[redacted]"
	}
	return u.Scheme + "://" + u.Host + "/[redacted]"
}

// DeliverJobNotice sends the end-of-job notification for jobID if one is
// registered and unsent. Delivery errors never fail the caller; transient
// errors are retried with jittered backoff and left retryable for a later
// visitor.
func (l *Ledger) DeliverJobNotice(jobID string) {
	p, err := l.claimNotice(jobID, nil)
	if err != nil || p == nil {
		return
	}
	l.deliverClaimedNotice(p)
}

// SweepJobNotices delivers any unsent notifications whose jobs have ended
// or whose supervisors lapsed. Each pending job is tried at most once per
// sweep so an unreachable endpoint never stalls cv.
func (l *Ledger) SweepJobNotices() {
	tried := map[string]bool{}
	for {
		p, err := l.claimNotice("", tried)
		if err != nil || p == nil {
			return
		}
		tried[p.jobID] = true
		l.deliverClaimedNotice(p)
	}
}

func (l *Ledger) deliverClaimedNotice(p *pendingNotice) {
	dir, err := jobDir(p.jobID)
	if err != nil {
		// Job directory was already removed before delivery.
		_ = l.finishNotice(p.jobID, p.kind, p.target, JobInterrupted, "job directory removed")
		return
	}
	st, err := readJobStatusWithLedger(l, dir)
	if err != nil {
		_ = l.releaseNoticeClaim(p.jobID, err.Error())
		return
	}
	if !waitIsOver(l, p.jobID, st) {
		// Resumed between claim and read, or its lease lapsed in a stall
		// while its worker lives on (🎯T28): release the claim so it waits.
		_ = l.releaseNoticeClaim(p.jobID, "")
		return
	}

	payload := JobNoticePayload{
		Event:    "job.ended",
		JobID:    st.ID,
		State:    st.State,
		ExitCode: st.ExitCode,
		Dir:      st.Dir,
		Args:     st.Args,
		Attempts: st.Attempts,
		Created:  st.Created,
		Finished: st.Finished,
		LogPath:  filepath.Join(dir, "log"),
	}

	var sendErr error
	var permanent bool
	ceiling := notifyBackoffStart
	for attempt := 0; attempt < notifyMaxAttempts; attempt++ {
		if attempt > 0 {
			pause := time.Duration(l.rand() * float64(ceiling))
			l.sleep(pause)
			if ceiling *= 2; ceiling > notifyBackoffCap {
				ceiling = notifyBackoffCap
			}
		}
		permanent, sendErr = sendNotice(p, &payload)
		if sendErr == nil || permanent || errors.Is(sendErr, errSendUncertain) {
			break
		}
	}

	if sendErr == nil {
		_ = l.finishNotice(p.jobID, p.kind, p.target, st.State, "")
		return
	}
	if permanent || errors.Is(sendErr, errSendUncertain) {
		_ = l.finishNotice(p.jobID, p.kind, p.target, st.State, sendErr.Error())
		return
	}
	_ = l.releaseNoticeClaim(p.jobID, sendErr.Error())
}

// sendNotice attempts one delivery and reports whether a failure is
// permanent (should not be retried, e.g. a spent/rejected single-use token).
func sendNotice(p *pendingNotice, payload *JobNoticePayload) (permanent bool, err error) {
	switch p.kind {
	case NotifyWebhook:
		return sendWebhookNotice(p.target, p.token, payload)
	case NotifyT3:
		return sendT3Notice(p.jobID, p.cliPath, p.target, payload)
	default:
		return true, fmt.Errorf("unknown notification kind %q", p.kind)
	}
}

func sendWebhookNotice(rawURL, token string, payload *JobNoticePayload) (permanent bool, err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return true, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cv")
	req.Header.Set("Idempotency-Key", fmt.Sprintf("cv-job-%s-attempt-%d", payload.JobID, payload.Attempts))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return false, fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	default:
		// 400, 401, 403, 404, 410, etc.: endpoint rejected or single-use token spent.
		return true, fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
}

func sendT3Notice(jobID, cliPath, threadID string, payload *JobNoticePayload) (permanent bool, err error) {
	if cliPath == "" || threadID == "" {
		return true, fmt.Errorf("missing t3 cli path or thread id")
	}
	return sendT3Text(jobID, cliPath, threadID, formatT3Message(payload))
}

// notifyT3Context bounds one t3 thread send. A test replaces it to cut a
// send off at a chosen event instead of after a time.
var notifyT3Context = func() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), notifyT3Timeout)
}

// sendT3Text sends one message to a T3 thread with `t3 thread send`. A busy
// thread gets it as its next turn.
//
// cliPath is a path the job's submitter gave, and whoever delivers the
// notice (the job, cvd, a waiter) starts it. For a guarded job that
// start goes through the guard shell, like every other command of the
// job (guard.go).
func sendT3Text(jobID, cliPath, threadID, msg string) (permanent bool, err error) {
	ctx, cancel := notifyT3Context()
	defer cancel()
	cmd, err := commandForJob(ctx, jobID, []string{cliPath, "thread", "send", threadID, msg})
	if err != nil {
		return true, err
	}
	// A client stopped at the timeout may leave children holding its
	// output open; stop waiting for them after this long.
	cmd.WaitDelay = notifyT3PipeGrace
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		// T3 may have accepted the message before the client was
		// stopped, and a thread message cannot be taken back. Cleared
		// on 2026-12-05 after a slow client sent each notice twice.
		return false, fmt.Errorf("t3 thread send timed out after %v and %w", notifyT3Timeout, errSendUncertain)
	}
	if err != nil {
		return false, fmt.Errorf("t3 thread send: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return false, nil
}

func formatT3Message(p *JobNoticePayload) string {
	var b strings.Builder
	fmt.Fprintf(&b, "cv job %s %s", p.JobID, p.State)
	if p.State == JobDone || p.State == JobFailed {
		fmt.Fprintf(&b, " (exit %d)", p.ExitCode)
	}
	if len(p.Args) > 0 {
		fmt.Fprintf(&b, ": `cv %s`", strings.Join(p.Args, " "))
	}
	if p.Dir != "" {
		fmt.Fprintf(&b, " in %s", p.Dir)
	}
	fmt.Fprintf(&b, ". Read its log with `cv -log %s` (%s).", p.JobID, p.LogPath)
	return b.String()
}
