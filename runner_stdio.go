// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	runnerLogChunk      = 64 << 10
	runnerHeartbeat     = 5 * time.Second
	runnerSyncRetention = 24 * time.Hour
)

var (
	// Allow a full coordinator reconnect window, including two polls, before replacing a live reservation.
	runnerWorkspaceLease = runnerWait + 2*runnerPoll
	// A stale reservation is reclaimed only after this much further silence
	// has been watched. One watched interval counts for at most
	// runnerObservationGap, so sleep and clock jumps add next to nothing.
	runnerReclaimGrace   = time.Minute
	runnerObservationGap = 5 * time.Second
)

// ServeRunnerStdio is invoked by SSH using the runner owner's command. All
// writable cv state for this endpoint is kept below its configured root.
func ServeRunnerStdio(root string, in io.Reader, out io.Writer) error {
	if !filepath.IsAbs(root) {
		return errors.New("runner workspace root must be absolute")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if err := os.Setenv("CV_STATE_HOME", filepath.Join(root, "state")); err != nil {
		return err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	defer ledger.Close()
	// Reads of adjacent small blobs otherwise become individual pipe syscalls.
	in = bufio.NewReaderSize(in, runnerLogChunk)
	for {
		var req runnerRequest
		if err := readRunnerFrame(in, &req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		reply, err := handleRunnerRequest(root, ledger, &req, in, out)
		if err != nil {
			reply = runnerReply{Error: err.Error()}
		}
		if err := sendRunnerFrame(out, &reply); err != nil {
			return err
		}
	}
}

type runnerSyncRecord struct {
	Bytes   int64
	Seconds float64
	// Set on a reservation that has outlived its lease: the heartbeat it
	// stopped at, the last look at it, and the silence watched since.
	StaleMtime time.Time     `json:"stale_mtime,omitzero"`
	Looked     time.Time     `json:"looked,omitzero"`
	Silence    time.Duration `json:"silence_ns,omitempty"`
}

func handleRunnerRequest(root string, ledger *Ledger, req *runnerRequest, in io.Reader, out io.Writer) (runnerReply, error) {
	reply := runnerReply{}
	if req.Version != runnerProtocol {
		return reply, fmt.Errorf("runner protocol version %d, want %d", req.Version, runnerProtocol)
	}
	if !validDigest(req.Project) || !validDigest(req.Submission) || req.Offset < 0 ||
		(req.Action != "start" && req.Action != "status" && req.Action != "cancel") {
		return reply, errors.New("malformed runner request")
	}
	if req.Action == "start" && (req.Snapshot == nil || len(req.Args) == 0) {
		return reply, errors.New("runner start needs a snapshot and goal")
	}
	slot := filepath.Join(root, "workspaces", req.Project)
	if err := os.MkdirAll(slot, 0o700); err != nil {
		return reply, err
	}
	lock, err := os.OpenFile(filepath.Join(slot, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return reply, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return runnerReply{Busy: true, Locked: true}, nil
		}
		return reply, err
	}
	owner, err := ledger.SubmissionOwner(req.Submission)
	if err != nil {
		return reply, err
	}
	tree := filepath.Join(slot, "tree")
	record := filepath.Join(slot, req.Submission+".json")
	activePath := filepath.Join(slot, "active.json")
	var active string
	if err := readJSONFile(activePath, &active); err != nil && !errors.Is(err, os.ErrNotExist) {
		return reply, err
	}
	if owner == "" {
		if active != "" && req.Action != "cancel" {
			if !validDigest(active) {
				return reply, errors.New("malformed active runner submission")
			}
			id, err := ledger.SubmissionOwner(active)
			if err != nil {
				return reply, err
			}
			if id != "" {
				dir, err := jobDir(id)
				if err != nil {
					return reply, err
				}
				st, err := readJobStatusWithLedger(ledger, dir)
				if err != nil {
					return reply, err
				}
				if st.Dir != tree && !isColdRunnerTree(st.Dir, slot, active) {
					return reply, errors.New("active submission belongs to a different runner workspace")
				}
				if st.State == JobRunning {
					abandoned, silence, err := reservationAbandoned(activePath, filepath.Join(slot, active+".json"))
					if err != nil {
						return reply, err
					}
					if !abandoned {
						return runnerReply{Busy: true}, nil
					}
					if err := CancelJob(id); err != nil {
						return reply, fmt.Errorf("reclaiming runner workspace from job %s: %w", id, err)
					}
					// After the cancel: the job no longer writes its log.
					if err := appendToFile(filepath.Join(dir, "log"), fmt.Sprintf(
						"cv: cancelled: this runner reclaimed the job's workspace for a later job. Its coordinator had not checked in for over %s, the last %s of that watched.\n",
						runnerWorkspaceLease, silence.Round(time.Second))); err != nil {
						return reply, err
					}
					reply.Reclaimed = true
				}
			}
		}
		if req.Action != "start" {
			return reply, nil
		}
		ws, err := OpenWorkspace(tree, filepath.Join(slot, "tree.json"))
		if errors.Is(err, errBirthUnavailable) {
			// Never reclaim a tree we can't identify. An exclusive new
			// directory also keeps an interrupted attempt out of reuse.
			tree, err = newColdRunnerTree(slot, req.Submission)
			if err != nil {
				return reply, fmt.Errorf("creating a fresh runner workspace: %w", err)
			}
			ws, err = OpenWorkspace(tree, filepath.Join(filepath.Dir(tree), "tree.json"))
		}
		if err != nil {
			return reply, err
		}
		if err := pruneRunnerRecords(slot, active, req.Submission, time.Now()); err != nil {
			return reply, err
		}
		start := time.Now()
		stats, err := ws.Sync(context.Background(), &SyncArgs{
			Snapshot: req.Snapshot,
			Blobs:    runnerBlobs{in: in, out: out, snapshot: req.Snapshot},
		})
		if err != nil {
			return reply, err
		}
		if err := writeJSONFile(record, &runnerSyncRecord{Bytes: stats.FetchedBytes, Seconds: time.Since(start).Seconds()}); err != nil {
			return reply, err
		}
		// Publish the reservation before asking cv to start. If the reply
		// disappears, the reservation and cv's submission key still name it.
		if err := writeJSONFile(activePath, &req.Submission); err != nil {
			return reply, err
		}
		exe, err := os.Executable()
		if err != nil {
			return reply, err
		}
		argv := append([]string{"-runner-work"}, req.Args...)
		startArgs := &StartJobArgs{Exe: exe, Dir: tree, Args: argv, Env: os.Environ(),
			Label: "runner leg", Submission: req.Submission}
		// Launch the detached cv while holding the workspace lock. An
		// asynchronous daemon request could outlive this SSH helper and
		// start after another submission has repopulated the workspace.
		job, err := StartJob(startArgs)
		if err != nil {
			return reply, err
		}
		owner = job.ID
	}
	if owner == "" {
		return reply, nil
	}
	dir, err := jobDir(owner)
	if err != nil {
		return reply, err
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	if err != nil {
		return reply, err
	}
	if st.Dir != tree && !isColdRunnerTree(st.Dir, slot, req.Submission) {
		return reply, errors.New("submission belongs to a different runner workspace")
	}
	if active == req.Submission && st.State == JobRunning {
		info, err := os.Stat(activePath)
		if err != nil {
			return reply, err
		}
		now := time.Now()
		// Either direction: a clock set back must not silence the heartbeat.
		if now.Sub(info.ModTime()).Abs() >= runnerHeartbeat {
			if err := os.Chtimes(activePath, now, now); err != nil {
				return reply, err
			}
		}
	}
	if req.Action == "cancel" && st.State == JobRunning {
		if err := CancelJob(owner); err != nil {
			return reply, err
		}
		st, err = readJobStatusWithLedger(ledger, dir)
		if err != nil {
			return reply, err
		}
	}
	var syncRec runnerSyncRecord
	if err := readJSONFile(record, &syncRec); err != nil && !(errors.Is(err, os.ErrNotExist) && st.State != JobRunning) {
		return reply, err
	}
	reply.State, reply.Exit, reply.SyncBytes, reply.SyncSeconds = st.State, st.ExitCode, syncRec.Bytes, syncRec.Seconds
	log, err := os.Open(filepath.Join(dir, "log"))
	if err != nil {
		return reply, err
	}
	defer log.Close()
	reply.Log = make([]byte, runnerLogChunk)
	n, err := log.ReadAt(reply.Log, req.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return reply, err
	}
	reply.Log = reply.Log[:n]
	if n == runnerLogChunk {
		reply.State = JobRunning // drain remaining bytes before the final verdict
	}
	return reply, nil
}

func newColdRunnerTree(slot, submission string) (string, error) {
	// A retry before StartJob has no ledger owner yet. Leave the
	// interrupted attempt intact and allocate a new one.
	attempt, err := os.MkdirTemp(slot, "cold-"+submission+"-")
	if err != nil {
		return "", err
	}
	return filepath.Join(attempt, "tree"), nil
}

func isColdRunnerTree(tree, slot, submission string) bool {
	parent := filepath.Dir(tree)
	if filepath.Dir(parent) != slot || tree != filepath.Join(parent, "tree") {
		return false
	}
	suffix, ok := strings.CutPrefix(filepath.Base(parent), "cold-"+submission)
	if !ok || suffix == "" {
		return ok // Older jobs have no attempt suffix.
	}
	digits, ok := strings.CutPrefix(suffix, "-")
	return ok && digits != "" && strings.Trim(digits, "0123456789") == ""
}

// reservationAbandoned decides whether a running job's reservation may be
// taken. An old heartbeat alone proves nothing, since the clock jumps across
// a sleep or a WSL resync and the owner has had no chance to check in. So the
// silence must also be watched: looks by a waiting job add up, each interval
// counting for at most runnerObservationGap, and any heartbeat starts over.
func reservationAbandoned(activePath, recordPath string) (bool, time.Duration, error) {
	info, err := os.Stat(activePath)
	if err != nil {
		return false, 0, err
	}
	now := time.Now()
	if now.Sub(info.ModTime()) < runnerWorkspaceLease {
		return false, 0, nil
	}
	var rec runnerSyncRecord
	if err := readJSONFile(recordPath, &rec); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, 0, err
	}
	if rec.StaleMtime.Equal(info.ModTime()) {
		rec.Silence += min(max(now.Sub(rec.Looked), 0), runnerObservationGap)
	} else {
		rec.StaleMtime, rec.Silence = info.ModTime(), 0
	}
	rec.Looked = now
	if rec.Silence >= runnerReclaimGrace {
		return true, rec.Silence, nil
	}
	return false, rec.Silence, writeJSONFile(recordPath, &rec)
}

func appendToFile(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

// Old terminal jobs remain available in the ledger after their sync measurements expire.
func pruneRunnerRecords(slot, active, submission string, now time.Time) error {
	entries, err := os.ReadDir(slot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validDigest(key) || key == active || key == submission || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if now.Sub(info.ModTime()) >= runnerSyncRetention {
			if err := os.Remove(filepath.Join(slot, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type runnerBlobs struct {
	in       io.Reader
	out      io.Writer
	snapshot *Snapshot
}

func (b runnerBlobs) Fetch(ctx context.Context, hashes []string, put func(string, io.Reader) error) error {
	if len(hashes) == 0 {
		return nil
	}
	if err := sendRunnerFrame(b.out, &runnerReply{Need: hashes}); err != nil {
		return err
	}
	sizes := make(map[string]int64)
	for _, e := range b.snapshot.Entries {
		if e.Type == EntryFile {
			sizes[e.SHA256] = e.Size
		}
	}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := put(hash, io.LimitReader(b.in, sizes[hash])); err != nil {
			return err
		}
	}
	return nil
}
