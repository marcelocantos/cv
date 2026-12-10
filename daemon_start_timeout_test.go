// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 🎯T26: when cvd takes a start request and does not answer in time, a
// start with a submission key falls back to starting locally (the key
// makes the two one job) instead of failing with no job id.
func TestAnUnansweredDaemonStartFallsBackLocally(t *testing.T) {
	short, err := os.MkdirTemp("/tmp", "cvd") // a unix socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	sock := filepath.Join(short, "cvd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { // accept, read nothing back: a cvd too busy to answer
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	t.Setenv("CV_DAEMON_SOCKET", sock)
	defer func(old time.Duration) { daemonStartTimeout = old }(daemonStartTimeout)
	daemonStartTimeout = 200 * time.Millisecond

	args := &StartJobArgs{Dir: t.TempDir(), Args: []string{"--", "true"}, Submission: NewSubmissionKey()}
	if _, ok, err := TryDaemonStartJob(args); ok || err != nil {
		t.Fatalf("unanswered start with a submission key: ok=%v err=%v; want ok=false so the caller starts it locally", ok, err)
	}
	args.Submission = ""
	if _, ok, err := TryDaemonStartJob(args); !ok || err == nil {
		t.Fatalf("unanswered start without a key: ok=%v err=%v; want the error, since a local retry could start it twice", ok, err)
	}
}
