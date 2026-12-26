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
	runnerLogChunk = 64 << 10
	// Allow a full coordinator reconnect window, including two polls, before replacing a live reservation.
	runnerWorkspaceLease = runnerWait + 2*runnerPoll
	runnerHeartbeat      = 5 * time.Second
	runnerSyncRetention  = 24 * time.Hour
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
	Leased  bool `json:"leased,omitempty"`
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
			return runnerReply{Busy: true}, nil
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
				if st.Dir != tree {
					return reply, errors.New("active submission belongs to a different runner workspace")
				}
				if st.State == JobRunning {
					info, err := os.Stat(activePath)
					if err != nil {
						return reply, err
					}
					if time.Since(info.ModTime()) < runnerWorkspaceLease {
						return runnerReply{Busy: true}, nil
					}
					// A v1 job that predates heartbeats may still have a live coordinator.
					// Give it a full lease from the first time we see the old reservation.
					activeRecord := filepath.Join(slot, active+".json")
					var prior runnerSyncRecord
					if err := readJSONFile(activeRecord, &prior); err != nil && !errors.Is(err, os.ErrNotExist) {
						return reply, err
					}
					if !prior.Leased {
						now := time.Now()
						if err := os.Chtimes(activePath, now, now); err != nil {
							return reply, err
						}
						prior.Leased = true
						if err := writeJSONFile(activeRecord, &prior); err != nil {
							return reply, err
						}
						return runnerReply{Busy: true}, nil
					}
					if err := CancelJob(id); err != nil {
						return reply, fmt.Errorf("reclaiming runner workspace from job %s: %w", id, err)
					}
					reply.Reclaimed = true
				}
			}
		}
		if req.Action != "start" {
			return reply, nil
		}
		if err := pruneRunnerRecords(slot, active, req.Submission, time.Now()); err != nil {
			return reply, err
		}
		ws, err := OpenWorkspace(tree, filepath.Join(slot, "tree.json"))
		if err != nil {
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
		if err := writeJSONFile(record, &runnerSyncRecord{Bytes: stats.FetchedBytes, Seconds: time.Since(start).Seconds(), Leased: true}); err != nil {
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
	if st.Dir != tree {
		return reply, errors.New("submission belongs to a different runner workspace")
	}
	if active == req.Submission && st.State == JobRunning {
		info, err := os.Stat(activePath)
		if err != nil {
			return reply, err
		}
		now := time.Now()
		if now.Sub(info.ModTime()) >= runnerHeartbeat {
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
