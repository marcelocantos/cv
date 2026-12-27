// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// cv-jobfacts publishes the state of cv's detached jobs as rows.
//
// It keeps two narrow tables, job and feed, in a sqlpipe database of its
// own beside cv's ledger, and serves them as a sqlpipe master on a Unix
// socket only this user can open. A program that wants to know when a job
// ends keeps a replica, scoped to the jobs it cares about, and subscribes
// to its own copy: it needs neither a webhook nor a poll, and it is brought
// level whenever it connects, whatever it missed.
//
// job says where a job stands and nothing of what it runs: no command, no
// directory, no environment, no log path. feed says how far job can be
// believed: when it was last level with cv, and why not if it is not.
//
// It is a program of its own, not part of the cv command, because sqlpipe
// carries its own SQLite and cv's ledger driver carries another: the two
// do not link into one binary. It learns where the jobs stand from cv
// itself (cv -watch-jobs, one process that only reads), so the rule for
// what state a job is in stays in one place.
//
//	cv-jobfacts [-cv PATH] [-state DIR] [-db FILE] [-socket PATH] [-keep N]
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
)

// version is set at release with -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

// buildVersion is the version reported: the release's, else the module
// version Go recorded for a go install, else dev.
func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

//go:embed agents-guide.md
var agentsGuide string

const usage = "usage: cv-jobfacts [-cv PATH] [-state DIR] [-db FILE] [-socket PATH] [-keep N]"

func stateHome(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if d := os.Getenv("CV_STATE_HOME"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "cv"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating cv's state: %w", err)
	}
	return filepath.Join(home, ".local", "state", "cv"), nil
}

// cvBinary is the cv to ask: the one named, else the one beside this
// program, else the one on PATH.
func cvBinary(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if exe, err := os.Executable(); err == nil {
		beside := filepath.Join(filepath.Dir(exe), "cv")
		if fi, err := os.Stat(beside); err == nil && fi.Mode()&0o111 != 0 {
			return beside, nil
		}
	}
	return exec.LookPath("cv")
}

// listen opens the socket, refusing a second server and replacing a socket
// nobody answers.
func listen(path string) (net.Listener, error) {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("cv-jobfacts is already serving on %s", path)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s is not a socket; not replacing it", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func run() error {
	cvPath := flag.String("cv", "", "the cv command to ask (default: beside this program, else on PATH)")
	state := flag.String("state", "", "cv's state home (default: as cv finds it)")
	dbPath := flag.String("db", "", "the database of job rows (default: STATE/jobfacts.db)")
	sock := flag.String("socket", "", "the socket to serve on (default: STATE/jobfacts.sock)")
	keep := flag.Int("keep", 5000, "keep rows for this many of the newest jobs that have ended; a job that has not ended always has its row")
	showVersion := flag.Bool("version", false, "print version and exit")
	guide := flag.Bool("help-agent", false, "print the guide for agents and for programs that read the feed")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("cv-jobfacts " + buildVersion())
		return nil
	}
	if *guide {
		fmt.Print(agentsGuide)
		return nil
	}
	if flag.NArg() != 0 || *keep < 1 {
		return errors.New(usage)
	}
	home, err := stateHome(*state)
	if err != nil {
		return err
	}
	cv, err := cvBinary(*cvPath)
	if err != nil {
		return fmt.Errorf("finding cv: %w", err)
	}
	if *dbPath == "" {
		*dbPath = filepath.Join(home, "jobfacts.db")
	}
	if *sock == "" {
		*sock = filepath.Join(home, "jobfacts.sock")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	ln, err := listen(*sock)
	if err != nil {
		return err
	}
	defer os.Remove(*sock)
	p, err := openPublisher(*dbPath, &cvWatch{path: cv, stateHome: *state, patience: usualTiming.watchPatience}, *keep)
	if err != nil {
		ln.Close()
		return err
	}
	defer p.close()
	p.logf = log.Printf

	mux := http.NewServeMux()
	mux.Handle("/sync", p.server)
	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("cv-jobfacts: serving stopped: %v", err)
			stop()
		}
	}()
	log.Printf("cv-jobfacts %s: serving %s on %s, watching %s", buildVersion(), *dbPath, *sock, cv)
	p.run(ctx)
	p.server.Close()
	shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags)
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "cv-jobfacts: %v\n", err)
		os.Exit(1)
	}
}
