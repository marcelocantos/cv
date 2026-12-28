// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/marcelocantos/cv"
)

func main() {
	// A detached job records its own exit code on the way out.
	finish := cv.EnterJob()
	code := realMain()
	if finish != nil {
		finish(code)
	}
	os.Exit(code)
}

func realMain() int {
	if len(os.Args) == 3 && os.Args[1] == "-runner-stdio" {
		if err := cv.ServeRunnerStdio(os.Args[2], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return 0
	}

	var (
		dir         = flag.String("C", "", "change to directory before doing anything")
		file        = flag.String("f", "cvfile", "cvfile to read")
		verbose     = flag.Bool("v", false, "verbose output")
		force       = flag.Bool("B", false, "unconditional rebuild (ignore state)")
		dryRun      = flag.Bool("n", false, "dry run (print commands without executing)")
		jobs        = flag.Int("j", -1, "parallel jobs (-1=auto, 0=unlimited)")
		why         = flag.Bool("why", false, "explain why targets are stale")
		graph       = flag.Bool("graph", false, "print dependency subgraph")
		showState   = flag.Bool("state", false, "show build database entries")
		priority    = flag.Int("priority", 0, "standing in pool queues: a waiting recipe of higher `N` is admitted first")
		verify      = flag.Bool("verify", false, "error on undeclared reads of in-graph targets (DESIGN.md §11)")
		complete    = flag.Bool("complete", false, "output completions (targets and configs)")
		agentsGuide = flag.Bool("help-agent", false, "print the cv agents guide")
		showVersion = flag.Bool("version", false, "print version and exit")

		runner        = flag.String("on", "", "run a detached portable goal on runner `NAME`")
		detach        = flag.Bool("detach", false, "run as a detached job: print a job id and return")
		poolFlag      = flag.String("pool", "", "hold a slot in pool `NAME` when running an ad-hoc command after --")
		needsFlag     = flag.String("needs", "", "machine capacity `SPEC` required before running an ad-hoc command after -- (e.g. 'mem=8G cpu=4')")
		webhook       = flag.String("webhook", "", "POST JSON completion notice to `URL` when a detached job ends (or CV_WEBHOOK_URL)")
		webhookToken  = flag.String("webhook-token", "", "bearer `TOKEN` for -webhook (prefer CV_WEBHOOK_TOKEN to keep it off argv)")
		noNotify      = flag.Bool("no-notify", false, "disable automatic end-of-job notifications for a detached job")
		label         = flag.String("label", "", "with -d, name the job `NAME` in -status")
		about         = flag.String("about", "", "with -d, say what the job is for and why, in `TEXT` that other agents and tools read (cv -status ID, MCP cv_job, the job page)")
		openPage      = flag.Bool("open", false, "open a detached job's live page in the browser: with -d, the new job's; otherwise the job id given as an argument")
		status        = flag.Bool("status", false, "list detached jobs")
		pools         = flag.Bool("pools", false, "show machine-wide pools, live holders, and queued waiters")
		jsonOut       = flag.Bool("json", false, "format -status or -pools output as JSON")
		logID         = flag.String("log", "", "print the log of detached job `ID`")
		followID      = flag.String("follow", "", "print the log of detached job `ID` until the job ends")
		cancelID      = flag.String("cancel", "", "stop detached job `ID` and its recipes")
		resume        = flag.Bool("resume", false, "restart interrupted jobs, or the job ids given as arguments")
		cleanJobs     = flag.Bool("clean-jobs", false, "delete the records of jobs that are not running")
		redactJobs    = flag.Bool("redact-jobs", false, "take secret environment values out of the job records written before cv withheld them; nothing else in a record changes")
		watchJobs     = flag.Bool("watch-jobs", false, "print where every detached job stands as a line of JSON, again whenever that changes, until stopped; it only reads (cv-jobfacts publishes it)")
		daemon        = flag.Bool("daemon", false, "run the thin cv daemon on cvd.sock (restart-safe over ledger.db)")
		resumeOnStart = flag.Bool("resume-on-start", true, "with -daemon, automatically resume interrupted jobs on startup")
		guardShellArg = flag.String("guard-shell", "", "with -daemon, the guard shell at `PATH` runs the commands of jobs submitted from inside the guard (default ~/.config/safesh/safesh)")
		observe       = flag.Bool("observe", false, "run one pass of the notice observer: check ended jobs' T3 notices and follow-through, and file actionable findings in cv's support ledger")
		observeDry    = flag.Bool("observe-dry-run", false, "with -observe, print findings and file nothing")
		observeGrace  = flag.Duration("observe-grace", 0, "with -observe, how long after a job ends before its notice is judged (default 10m)")
		observeSince  = flag.Duration("observe-since", 0, "with -observe, also judge jobs that ended within this long before now, ahead of the observer's baseline (backfill)")
		observeFollow = flag.Duration("observe-follow", 0, "with -observe, how long a thread has to answer a failure (default 1h)")
		baseline      = flag.Bool("baseline", false, "write this machine's measurements of the cvfile's rules (or the rules given as arguments) into <cvfile>.baseline.json: faster times go in, slower ones only with -reason, which is logged")
		baselineCheck = flag.Bool("baseline-check", false, "check pending commits and the working copy for baseline loosenings without exact change log entries")
		reason        = flag.String("reason", "", "with -baseline, why slower times are accepted; logged in the baseline")
		noCause       = flag.String("no-cause", "", "answer a floor nudge from job `ID` with -note, and the target if several were nudged")
		note          = flag.String("note", "", "with -no-cause, what was checked without finding a cause")
		acceptGap     = flag.String("accept-gap", "", "with -baseline and -reason, record the escalated time for `RULE` in the baseline change log. Commit it to clear attention")
		mcpAddr       = flag.String("mcp", "", "serve the read-only MCP interface over Streamable HTTP at http://`ADDR`/mcp (loopback only, e.g. "+cv.DefaultMCPAddr+"); with -daemon, alongside it")
	)
	flag.BoolVar(detach, "d", false, "shorthand for -detach")
	var wait waitFlag
	flag.Var(&wait, "wait", "cv -wait ID waits for a detached job and exits with its status. "+
		"With -d, start the job and print its id first. Reporting the result collects this T3 thread's pending completion notice")
	var meta cv.JobMeta
	flag.Var(&meta, "meta", "with -d, attach `KEY=VALUE` metadata to the job (repeatable; e.g. target=T12, pr=123); with -status, list only jobs that carry it")

	// -j8 is the same flag as -j 8. Rewrite it only where it is a flag:
	// not a flag's value, not a target, and not after --. The daemon is
	// given this form, which a cv that only accepts -j N can run.
	argv := os.Args[1:]
	// The stdio helper alone adds this worker marker, before the usual flags.
	runnerWork := len(argv) > 0 && argv[0] == "-runner-work"
	if runnerWork {
		argv = argv[1:]
	}
	normalized := normalizeJobsArgs(argv)
	flagPart, cmdArgv, hasCmd := splitDashDash(normalized)
	if err := flag.CommandLine.Parse(flagPart); err != nil {
		return 2
	}

	args := flag.Args()

	// -wait alone names a job: cv -wait ID, or cv -wait=ID. With -d it
	// takes no id: cv -d -wait target.
	var waitID string
	if wait.set && !*detach {
		waitID = wait.id
		if waitID == "" {
			if len(args) != 1 {
				fmt.Fprintln(os.Stderr, "cv: -wait takes one job id (cv -wait ID), or goes with -d (cv -d -wait target)")
				return 2
			}
			waitID, args = args[0], nil
		}
	}
	if wait.set && *detach && wait.id != "" {
		fmt.Fprintln(os.Stderr, "cv: with -d, -wait takes no job id: cv -d -wait target")
		return 2
	}

	if *showVersion {
		fmt.Println("cv", buildVersion())
		return 0
	}

	if *agentsGuide {
		var buf bytes.Buffer
		flag.CommandLine.SetOutput(&buf)
		fmt.Fprintf(&buf, "Usage of cv:\n")
		flag.PrintDefaults()
		flag.CommandLine.SetOutput(os.Stderr)
		fmt.Print(buf.String())
		fmt.Print(cv.AgentsGuide)
		return 0
	}

	if *daemon {
		if *guardShellArg != "" {
			cv.SetGuardShell(*guardShellArg)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		if err := cv.RunDaemon(ctx, &cv.DaemonOptions{
			Version:       buildVersion(),
			ResumeOnStart: *resumeOnStart,
			MCPAddr:       *mcpAddr,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return 0
	}

	if *observe {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		var since time.Time
		if *observeSince > 0 {
			since = time.Now().Add(-*observeSince)
		}
		if err := cv.Observe(ctx, &cv.ObserveArgs{
			Since:  since,
			Grace:  *observeGrace,
			Follow: *observeFollow,
			DryRun: *observeDry,
			Out:    os.Stdout,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "cv: observe: %s\n", err)
			return 1
		}
		return 0
	}

	if *mcpAddr != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		ln, err := cv.ListenMCP(*mcpAddr)
		if err == nil {
			fmt.Fprintf(os.Stderr, "cv: serving MCP at http://%s/mcp\n", ln.Addr())
			err = cv.ServeMCP(ctx, ln, &cv.MCPArgs{Version: buildVersion()})
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return 0
	}

	if *openPage && !*detach {
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "cv: -open takes one job id (cv -open ID), or goes with -d")
			return 2
		}
		if !openJobPage(args[0]) {
			return 1
		}
		return 0
	}

	if *watchJobs {
		if len(args) != 0 {
			fmt.Fprintln(os.Stderr, "cv: -watch-jobs takes no arguments")
			return 2
		}
		// Stopped by a signal, or by whoever reads it going away: a write
		// to a closed pipe ends the process.
		if err := cv.WatchJobs(context.Background(), os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return 0
	}

	if *redactJobs {
		n, err := cv.RedactJobRecords()
		fmt.Fprintf(os.Stderr, "cv: took %d secret values out of %d job records (%d of them can still be resumed and keep their values outside the record); %d records held none; %d running jobs left alone\n",
			n.Values, n.Records, n.Kept, n.Clean, n.Running)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return 0
	}

	// Job and pool management act on the machine ledger, not on a cvfile.
	if *status || *pools || *logID != "" || *followID != "" || waitID != "" || *cancelID != "" || *resume || *cleanJobs {
		if len(meta) > 0 && !*status {
			fmt.Fprintln(os.Stderr, "cv: -meta applies to detached jobs (-d) or filters -status")
			return 1
		}
		code, err := manageJobs(*status, *pools, *jsonOut, *logID, *followID, waitID, *cancelID, *resume, *cleanJobs, meta, args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		return code
	}

	if *label != "" && !*detach {
		fmt.Fprintln(os.Stderr, "cv: -label applies only to detached jobs (-d)")
		return 1
	}
	if (*about != "" || len(meta) > 0) && !*detach {
		fmt.Fprintln(os.Stderr, "cv: -about and -meta apply only to detached jobs (-d)")
		return 1
	}
	if err := cv.ValidateJobAbout(*about); err != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\n", err)
		return 1
	}

	if *poolFlag != "" && !hasCmd {
		fmt.Fprintln(os.Stderr, "cv: -pool applies only to ad-hoc commands after -- (in a cvfile, declare [pool: name] on the rule)")
		return 1
	}
	if *needsFlag != "" && !hasCmd {
		fmt.Fprintln(os.Stderr, "cv: -needs applies only to ad-hoc commands after -- (in a cvfile, declare [needs: ...] on the rule)")
		return 1
	}
	if hasCmd && len(cmdArgv) == 0 {
		fmt.Fprintln(os.Stderr, "cv: missing command after --")
		return 1
	}
	if *poolFlag != "" {
		if err := cv.ValidatePoolName(*poolFlag); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
	}
	var adhocNeeds cv.CapacityNeeds
	if *needsFlag != "" {
		var err error
		if adhocNeeds, err = cv.ParseCapacityNeeds(*needsFlag); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
	}

	// The job starts where the caller stands, and applies -C itself.
	startDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\n", err)
		return 1
	}

	if *dir != "" {
		if err := os.Chdir(*dir); err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
	}

	if *reason != "" && !*baseline {
		fmt.Fprintln(os.Stderr, "cv: -reason goes with -baseline")
		return 1
	}
	if *note != "" && *noCause == "" {
		fmt.Fprintln(os.Stderr, "cv: -note goes with -no-cause")
		return 2
	}
	if *noCause != "" {
		if len(args) > 1 || *baseline || *baselineCheck || *acceptGap != "" || *detach || hasCmd {
			fmt.Fprintln(os.Stderr, "cv: usage: cv -no-cause ID -note \"what you checked\" [TARGET]")
			return 2
		}
		target := ""
		if len(args) == 1 {
			target = args[0]
		}
		answer, err := cv.RecordNoCause(*noCause, target, *note)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: -no-cause: %s\n", err)
			return 1
		}
		fmt.Println(answer)
		return 0
	}
	if *acceptGap != "" {
		if !*baseline || len(args) != 0 || *baselineCheck || *detach || hasCmd {
			fmt.Fprintln(os.Stderr, "cv: usage: cv -baseline -accept-gap RULE -reason \"why\"")
			return 2
		}
		if err := cv.AcceptGap(*file, *acceptGap, *reason); err != nil {
			fmt.Fprintf(os.Stderr, "cv: -accept-gap: %s\n", err)
			return 1
		}
		fmt.Printf("recorded the acceptance for %s in %s%s. Review and commit the diff to clear attention.\n", *acceptGap, *file, cv.BaselineSuffix)
		return 0
	}
	if *baseline {
		var out bytes.Buffer
		err := cv.UpdateBaseline(&cv.BaselineUpdateArgs{CVFile: *file, Rules: args, Reason: *reason, Now: time.Now(), Out: &out})
		fmt.Print(out.String())
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: -baseline: %s\n", err)
			return 1
		}
		return 0
	}
	if *baselineCheck {
		found, err := cv.CheckBaseline(*file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: -baseline-check: %s\n", err)
			return 1
		}
		for _, f := range found {
			fmt.Fprintf(os.Stderr, "cv: %s%s: %s\n", *file, cv.BaselineSuffix, f)
		}
		if len(found) > 0 {
			fmt.Fprintln(os.Stderr, "cv: a baseline loosens only with an exact change log entry. For measured times, cv -baseline -reason \"why\" writes the entry.")
			return 1
		}
		return 0
	}

	if *runner != "" || runnerWork {
		if hasCmd || *file != "cvfile" || *dryRun || *why || *graph || *showState || *complete || *verify ||
			runnerWork && (*runner != "" || *detach || cv.CurrentJobID() == "") {
			fmt.Fprintln(os.Stderr, "cv: runner placement takes one ordinary goal from the project cvfile")
			return 2
		}
		goals := 0
		for _, arg := range args {
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintln(os.Stderr, "cv: runner goal and variable names must not begin with -")
				return 2
			}
			if !strings.Contains(arg, "=") {
				goals++
			}
		}
		if goals != 1 {
			fmt.Fprintln(os.Stderr, "cv: runner placement takes one explicit goal")
			return 2
		}
	}
	if *runner != "" {
		project, err := os.Getwd()
		if err == nil && *detach {
			err = cv.CheckRunnerGrant(*runner, project)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		if !*detach {
			if cv.CurrentJobID() == "" {
				fmt.Fprintln(os.Stderr, "cv: -on requires -d")
				return 2
			}
			var inputs []string
			if err := run(*file, false, false, false, *jobs, *priority, false, false, false, false, false, "check", &inputs, args); err != nil {
				fmt.Fprintf(os.Stderr, "cv: %s\n", err)
				return 1
			}
			remoteArgs := []string{"-j", strconv.Itoa(*jobs), "-priority", strconv.Itoa(*priority)}
			if *force {
				remoteArgs = append(remoteArgs, "-B")
			}
			if *verbose {
				remoteArgs = append(remoteArgs, "-v")
			}
			code, err := cv.RunRunnerLeg(*runner, project, append(remoteArgs, args...), inputs)
			if err != nil {
				fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			}
			return code
		}
	}
	if *detach {
		// Fail here, in front of the caller, for the mistake that would
		// otherwise only show up in a job log.
		if !hasCmd {
			if _, err := os.Stat(*file); err != nil {
				fmt.Fprintf(os.Stderr, "cv: cannot open %s: %s\n", *file, err)
				return 1
			}
		}
		notify, err := resolveNotifySpec(*webhook, *webhookToken, *noNotify)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		// The caller of cv -d -wait hears the end from this cv, so the
		// job's T3 notice is held while it waits (🎯T21). A webhook is
		// an explicit request and is always sent.
		if wait.set && notify != nil && notify.Kind == cv.NotifyT3 {
			notify.Held = true
		}
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		// A signal that arrives while the job is being started is kept
		// for the wait below, which then gives the notice back.
		var sigs chan os.Signal
		if wait.set {
			sigs = make(chan os.Signal, 1)
			signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
			defer signal.Stop(sigs)
		}
		startArgs := &cv.StartJobArgs{
			Exe:    exe,
			Runner: *runner,
			Dir:    startDir,
			Args:   withoutDetach(normalized),
			Env:    cv.WithSubmitGroup(withoutNotifySecrets(os.Environ())),
			Notify: notify,
			Label:  *label,
			About:  *about,
			Meta:   meta,
			// A request the daemon received but did not answer is retried
			// locally below; the key makes the two one job.
			Submission: cv.NewSubmissionKey(),
			// cvd runs outside every sandbox. A job handed to it from
			// inside one keeps the guard: see guard.go.
			Guarded: cv.SubmitterGuarded(),
		}
		job, viaDaemon, err := cv.TryDaemonStartJob(startArgs)
		if !viaDaemon {
			if *runner != "" {
				fmt.Fprintln(os.Stderr, "cv: runner placement needs cvd")
				return 1
			}
			job, err = cv.StartJob(startArgs)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
			return 1
		}
		if job.Runner != *runner {
			fmt.Fprintln(os.Stderr, "cv: runner placement needs an updated cvd")
			return 1
		}
		if startArgs.Guarded && !job.Guarded {
			// Not reachable through a cvd that answered /health with the
			// guard protocol; said, not assumed.
			fmt.Fprintf(os.Stderr, "cv: job %s was submitted from inside the guard but is NOT guarded: cvd is older than this cv (svc restart cvd)\n", job.ID)
			return 1
		}
		if job.Guarded {
			fmt.Fprintf(os.Stderr, "cv: job %s is guarded: its commands run through the guard shell\n", job.ID)
		}
		if viaDaemon && (job.About != *about || len(job.Meta) != len(meta)) {
			// A cvd older than this cv drops fields it does not know.
			fmt.Fprintf(os.Stderr, "cv: cvd did not keep job %s's -about/-meta; it is older than this cv (svc restart cvd)\n", job.ID)
		}
		var hold *cv.NoticeHold
		if notify != nil && notify.Held {
			if hold, err = cv.HoldNotice(job.ID); err != nil {
				fmt.Fprintf(os.Stderr, "cv: %s; job %s will notify when it ends\n", err, job.ID)
			}
		}
		// The id alone on stdout, so id=$(cv -d target) works, and a
		// caller whose cv -d -wait is cut short still has it.
		fmt.Println(job.ID)
		fmt.Fprintf(os.Stderr, "cv: job %s started; cv -wait %s, cv -log %s, cv -status\n", job.ID, job.ID, job.ID)
		if *openPage {
			openJobPage(job.ID) // the job runs whether or not its page opens
		}
		if !wait.set {
			return 0
		}
		code, err := waitForJob(exe, job.ID, hold, sigs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
		}
		return code
	}

	if hasCmd {
		pool, err := cv.ImplicitAdhocPool(*poolFlag)
		if err != nil {
			// A bad settings file must not stop every job: run as if off.
			fmt.Fprintf(os.Stderr, "cv: %s; implicit pool ignored\n", err)
			pool = *poolFlag
		}
		implicit := pool != "" && *poolFlag == ""
		if implicit {
			cv.MarkImplicitPool()
		}
		code, err := cv.RunAdhocCommand(&cv.AdhocCommandArgs{
			Pool:     pool,
			Implicit: implicit,
			Needs:    adhocNeeds,
			Priority: *priority,
			Argv:     cmdArgv,
		})
		if err != nil && code == 1 {
			fmt.Fprintf(os.Stderr, "cv: %s\n", err)
		}
		return code
	}

	mode := ""
	if runnerWork {
		mode = "runner"
	}
	if err := run(*file, *verbose, *force, *dryRun, *jobs, *priority, *why, *graph, *showState, *complete, *verify, mode, nil, args); err != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\n", err)
		return 1
	}
	return 0
}

// normalizeJobsArgs rewrites -j8 into -j 8 only when that token is a flag.
// A flag's value, a target after the first positional, and everything
// after -- are left alone. -json is not a job count.
func normalizeJobsArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" || !strings.HasPrefix(a, "-") {
			out = append(out, args[i:]...)
			return out
		}
		if n, ok := attachedJobCount(a); ok {
			out = append(out, "-j", n)
			continue
		}
		out = append(out, a)
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if hasValue {
			continue
		}
		f := flag.Lookup(name)
		if f == nil {
			continue
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

func attachedJobCount(a string) (string, bool) {
	if !strings.HasPrefix(a, "-j") || strings.HasPrefix(a, "-j=") || len(a) <= 2 {
		return "", false
	}
	n := a[2:]
	if _, err := strconv.Atoi(n); err != nil {
		return "", false
	}
	return n, true
}

// splitDashDash separates flags before an explicit `--` from an ad-hoc
// command after `--`. It walks flags the same way flag.Parse does so a
// flag's value equal to "--" is not mistaken for the separator.
func splitDashDash(raw []string) (flagPart, cmdArgv []string, hasCmd bool) {
	for i := 0; i < len(raw); i++ {
		a := raw[i]
		if a == "--" {
			return raw[:i], raw[i+1:], true
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			return raw, nil, false
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f := flag.Lookup(name)
		if f == nil || hasValue {
			continue
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		i++ // skip flag's separate value
	}
	return raw, nil, false
}

// resolveNotifySpec chooses how a detached job reports completion: an
// explicit webhook (-webhook or CV_WEBHOOK_URL), else T3 Code when
// started inside a T3 thread (unless -no-notify is set).
func resolveNotifySpec(webhookURL, webhookToken string, noNotify bool) (*cv.NotifySpec, error) {
	if noNotify {
		return nil, nil
	}
	if webhookURL == "" {
		webhookURL = os.Getenv("CV_WEBHOOK_URL")
	}
	if webhookToken == "" {
		webhookToken = os.Getenv("CV_WEBHOOK_TOKEN")
	}
	if webhookURL != "" {
		if err := cv.ValidateWebhookURL(webhookURL); err != nil {
			return nil, err
		}
		return &cv.NotifySpec{
			Kind:   cv.NotifyWebhook,
			Target: webhookURL,
			Token:  webhookToken,
		}, nil
	}
	if threadID, cliPath := os.Getenv("T3CODE_THREAD_ID"), os.Getenv("T3CODE_CLI_PATH"); threadID != "" && cliPath != "" {
		return &cv.NotifySpec{
			Kind:    cv.NotifyT3,
			Target:  threadID,
			CLIPath: cliPath,
		}, nil
	}
	return nil, nil
}

// withoutNotifySecrets strips webhook URL and token env vars so recipes
// never inherit single-use notification credentials.
func withoutNotifySecrets(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "CV_WEBHOOK_URL=") || strings.HasPrefix(kv, "CV_WEBHOOK_TOKEN=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// withoutDetach returns the command line the job itself runs: the caller's
// arguments with detach-only flags removed. It walks the flags the way the
// flag package does, so a flag's separate value is never taken for a flag.
func withoutDetach(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" || !strings.HasPrefix(a, "-") {
			return append(out, args[i:]...)
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f := flag.Lookup(name)
		isBool := false
		if f != nil {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
				isBool = true
			}
		}
		if name == "d" || name == "detach" || name == "no-notify" || name == "open" || name == "wait" {
			continue
		}
		if name == "webhook" || name == "webhook-token" || name == "label" || name == "about" || name == "meta" {
			if !hasValue && i+1 < len(args) {
				i++
			}
			continue
		}
		out = append(out, a)
		if f == nil || hasValue || isBool {
			continue
		}
		if i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

// openJobPage opens job id's page, served by cvd, in the default browser.
// When cvd does not serve it, it says so and prints the address instead.
// It reports whether the page was opened.
func openJobPage(id string) bool {
	addr := os.Getenv(cv.MCPAddrEnv)
	url := cv.JobPageURL(addr, id)
	if err := cv.ProbeJobPage(addr, id); err != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\ncv: job %s's page: %s (served by cv -daemon -mcp ADDR; %s names ADDR)\n", err, id, url, cv.MCPAddrEnv)
		return false
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if err := exec.Command(opener, url).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "cv: opening %s: %s\n", url, err)
		return false
	}
	fmt.Fprintf(os.Stderr, "cv: opened %s\n", url)
	return true
}

// manageJobs carries out the job- and pool-registry flags and returns cv's exit code.
func manageJobs(status, pools, jsonOut bool, logID, followID, waitID, cancelID string, resume, cleanJobs bool, meta cv.JobMeta, args []string) (int, error) {
	if cancelID != "" {
		if err := cv.CancelJob(cancelID); err != nil {
			return 1, err
		}
		fmt.Fprintf(os.Stderr, "cv: job %s cancelled\n", cancelID)
	}

	if resume {
		// As for a submission: a resume asked for from inside the guard
		// runs the job under the guard, whatever its record says.
		guarded := cv.SubmitterGuarded()
		resumed, viaDaemon, err := cv.TryDaemonResumeJobs(args, guarded)
		if err != nil {
			return 1, err
		}
		if viaDaemon {
			for _, id := range resumed {
				fmt.Println(id)
			}
			if len(resumed) == 0 {
				fmt.Fprintln(os.Stderr, "cv: no interrupted jobs")
			}
		} else {
			exe, err := os.Executable()
			if err != nil {
				return 1, err
			}
			ids := args
			if len(ids) == 0 {
				ids, err = cv.ResumeInterrupted(exe, guarded)
				for _, id := range ids {
					fmt.Println(id)
				}
				if err != nil {
					return 1, err
				}
			} else {
				for _, id := range ids {
					if err := cv.ResumeJob(exe, id, guarded); err != nil {
						return 1, err
					}
					fmt.Println(id)
				}
			}
			if len(ids) == 0 {
				fmt.Fprintln(os.Stderr, "cv: no interrupted jobs")
			}
		}
	}

	if cleanJobs {
		jobs, err := cv.ListJobs()
		if err != nil {
			return 1, err
		}
		for _, j := range jobs {
			// An interrupted job is unfinished work; keep it for -resume.
			if j.State == cv.JobRunning || j.State == cv.JobInterrupted {
				continue
			}
			if err := cv.RemoveJob(j.ID); err != nil {
				return 1, err
			}
		}
	}

	if logID != "" {
		if err := cv.CopyJobLog(logID, os.Stdout, false); err != nil {
			return 1, err
		}
	}
	if followID != "" {
		if err := cv.CopyJobLog(followID, os.Stdout, true); err != nil {
			return 1, err
		}
	}

	if status {
		var jobs []*cv.JobStatus
		var err error
		if len(args) > 0 && !resume {
			// cv -status ID...: those jobs, in full.
			for _, id := range args {
				st, err := cv.JobStatusOf(id)
				if err != nil {
					return 1, err
				}
				jobs = append(jobs, st)
			}
		} else if jobs, err = cv.ListJobs(); err != nil {
			return 1, err
		}
		if len(meta) > 0 {
			jobs = slices.DeleteFunc(jobs, func(j *cv.JobStatus) bool { return !j.MatchesMeta(meta) })
		}
		if jsonOut {
			if jobs == nil {
				jobs = []*cv.JobStatus{}
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(jobs); err != nil {
				return 1, err
			}
		} else if len(args) > 0 && !resume {
			for i, j := range jobs {
				if i > 0 {
					fmt.Println()
				}
				printJobDetail(os.Stdout, j)
			}
		} else {
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			showRunner := slices.ContainsFunc(jobs, func(j *cv.JobStatus) bool { return j.Runner != "" })
			runnerHeading := ""
			if showRunner {
				runnerHeading = "RUNNER\t"
			}
			fmt.Fprintf(w, "ID\tSTATE\tEXIT\tPOOL\t%sSTARTED\tLABEL\tDIR\tARGS\n", runnerHeading)
			for _, j := range jobs {
				exit := "-"
				if j.State == cv.JobDone || j.State == cv.JobFailed {
					exit = fmt.Sprint(j.ExitCode)
				}
				poolCol := formatJobPools(j.Leases)
				label := j.Label
				if label == "" {
					label = "-"
				}
				runnerCol := ""
				if showRunner {
					runnerCol = j.Runner + "\t"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s%s\t%s\t%s\t%s\n", j.ID, j.State, exit, poolCol, runnerCol,
					j.Created.Local().Format("2006-01-02 15:04"), label, j.Dir, strings.Join(j.Args, " "))
			}
			w.Flush()
			noted := map[string]bool{}
			for _, j := range jobs {
				if j.Note != "" && !noted[j.Note] {
					noted[j.Note] = true
					fmt.Printf("cv: %s\n", j.Note)
				}
			}
		}
	}

	if pools {
		sizes, err := cv.LoadPoolSizes()
		if err != nil {
			return 1, err
		}
		ledger, err := cv.OpenLedger("")
		if err != nil {
			return 1, err
		}
		snaps, err := ledger.PoolSnapshots(sizes)
		ledger.Close()
		if err != nil {
			return 1, err
		}
		possible := cv.PossibleDeadlocks(snaps)
		for i := range snaps {
			snaps[i].PossibleDeadlock = possible[snaps[i].Name]
		}
		if jsonOut {
			if snaps == nil {
				snaps = []cv.PoolSnapshot{}
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(snaps); err != nil {
				return 1, err
			}
		} else {
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "POOL\tSIZE\tHOLDING\tWAITING\tDETAIL")
			for _, p := range snaps {
				var parts []string
				for _, h := range p.Holders {
					lbl := h.Owner
					if h.JobID != "" {
						lbl = fmt.Sprintf("job:%s (%s)", h.JobID, h.Owner)
					}
					parts = append(parts, fmt.Sprintf("hold:%s[p%d, held %s]", lbl, h.Priority, (time.Duration(h.HeldMS)*time.Millisecond).Truncate(time.Second)))
				}
				for _, wt := range p.Waiters {
					lbl := wt.Owner
					if wt.JobID != "" {
						lbl = fmt.Sprintf("job:%s (%s)", wt.JobID, wt.Owner)
					}
					part := fmt.Sprintf("wait#%d:%s[p%d->%d]", wt.QueuePos, lbl, wt.Priority, wt.EffectivePriority)
					if wt.WaitsFor != "" {
						part += " waits for capacity (" + wt.WaitsFor + ")"
						if wt.LetsPass {
							part += ", others may pass"
						} else {
							part += ", holds the turn"
						}
					}
					if wt.Binary != "" {
						part += " bin=" + wt.Binary
					}
					parts = append(parts, part)
				}
				detail := "-"
				if len(parts) > 0 {
					detail = strings.Join(parts, ", ")
				}
				size := fmt.Sprintf("%d", p.Size)
				if p.Name == "sys:capacity" {
					size = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\n", p.Name, size, len(p.Holders), len(p.Waiters), detail)
			}
			w.Flush()
			for _, p := range snaps {
				if p.PossibleDeadlock != "" {
					fmt.Printf("cv: %s\n", p.PossibleDeadlock)
				}
			}
		}
	}

	if waitID != "" {
		exe, err := os.Executable()
		if err != nil {
			return 1, err
		}
		thread := os.Getenv("T3CODE_THREAD_ID")
		if thread == "" {
			return waitForJob(exe, waitID, nil, nil)
		}
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer signal.Stop(sigs)
		hold, err := cv.HoldThreadNotice(waitID, thread)
		if err != nil {
			return 1, fmt.Errorf("holding job %s's notice: %w", waitID, err)
		}
		return waitForJob(exe, waitID, hold, sigs)
	}
	return 0, nil
}

// waitForJob waits for job id to end, reports its state on stderr, and
// returns the exit status cv -wait gives it: 0 when done, the job's own
// status when it failed, 1 otherwise. With a hold, the job's notice stays
// held while this cv waits and is collected once the end is reported. A
// signal on sigs before that releases the hold, so the job notifies when
// it ends, and exits.
func waitForJob(exe, id string, hold *cv.NoticeHold, sigs chan os.Signal) (int, error) {
	reporting := make(chan struct{})
	stopped := make(chan struct{})
	if sigs != nil {
		go func() {
			defer close(stopped)
			select {
			case sig := <-sigs:
				hold.Release()
				os.Exit(128 + int(sig.(syscall.Signal)))
			case <-reporting:
			}
		}()
	}
	// Say once if the job queues for a pool, so a caller whose own timeout
	// is shorter than the queue knows the job is alive (🎯T37).
	stopNotice := make(chan struct{})
	if cv.ImplicitPoolOn() {
		go announcePoolWait(id, stopNotice)
	}
	// A thread in a turn gets the job's nudges only when the turn ends, so
	// the cv it is waiting in shows them as they come.
	nudges := &nudgeAnnouncer{id: id}
	stopNudges := make(chan struct{})
	nudgesDone := make(chan struct{})
	go func() {
		defer close(nudgesDone)
		for {
			nudges.announce()
			select {
			case <-stopNudges:
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	st, err := cv.WaitJob(exe, id)
	close(stopNotice)
	close(stopNudges)
	<-nudgesDone
	nudges.announce()
	// Keep handling interrupts through the write: stderr can block. Only
	// a successful report takes the notice away from the safety path.
	if err == nil {
		hold.Ended(st.State)
		_, err = fmt.Fprintf(os.Stderr, "cv: job %s %s\n", st.ID, st.State)
	}
	if sigs != nil {
		close(reporting)
		<-stopped
	}
	if err != nil {
		hold.Release()
		return 1, err
	}
	if err := hold.CollectResult(st); err != nil {
		fmt.Fprintf(os.Stderr, "cv: %s\n", err)
	}
	switch st.State {
	case cv.JobDone:
		return 0, nil
	case cv.JobFailed:
		return st.ExitCode, nil
	default:
		return 1, nil
	}
}

// nudgeAnnouncer prints each nudge job id records, once.
type nudgeAnnouncer struct {
	id   string
	seen int
}

func (a *nudgeAnnouncer) announce() {
	all := cv.JobNudges(a.id)
	for _, n := range all[min(a.seen, len(all)):] {
		fmt.Fprintf(os.Stderr, "%s\n", n.Text)
	}
	a.seen = max(a.seen, len(all))
}

// announcePoolWait prints the pool-wait notice for job id the first time
// the job is found queued for a pool slot, and then stops.
func announcePoolWait(id string, stop <-chan struct{}) {
	ledger, err := cv.OpenLedger("")
	if err != nil {
		return
	}
	defer ledger.Close()
	for tick := 0; ; tick++ {
		if notice := cv.PoolWaitNotice(ledger, id); notice != "" {
			fmt.Fprintln(os.Stderr, notice)
			return
		}
		pause := time.Second
		if tick > 30 {
			pause = 5 * time.Second
		}
		select {
		case <-stop:
			return
		case <-time.After(pause):
		}
	}
}

// waitFlag is -wait. It parses as a boolean, so it can stand alone after
// -d, and it still takes an id: cv -wait ID leaves the id as the one
// argument, and cv -wait=ID sets it.
type waitFlag struct {
	set bool
	id  string
}

func (w *waitFlag) String() string { return w.id }

func (w *waitFlag) Set(s string) error {
	switch s {
	case "true":
		w.set = true
	case "false", "":
		w.set, w.id = false, ""
	default:
		w.set, w.id = true, s
	}
	return nil
}

func (w *waitFlag) IsBoolFlag() bool { return true }

func formatJobPools(leases []cv.LeaseSnapshot) string {
	if len(leases) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(leases))
	for _, l := range leases {
		if l.State == "waiting" {
			part := fmt.Sprintf("wait:%s(#%d)", l.Pool, l.QueuePos)
			if l.Binary != "" {
				part += "[" + l.Binary + "]"
			}
			parts = append(parts, part)
		} else {
			parts = append(parts, fmt.Sprintf("hold:%s", l.Pool))
		}
	}
	return strings.Join(parts, ",")
}

func run(file string, verbose, force, dryRun bool, jobs, priority int, why, graph, showState, complete, verify bool, mode string, inputs *[]string, args []string) error {
	// Process command-line arguments: targets, configs, and variable overrides
	vars := cv.NewVars()
	var buildTargets []string
	var activeConfigs []string
	var goals []string

	for _, arg := range args {
		if name, value, ok := strings.Cut(arg, "="); ok {
			vars.Set(name, value)
			continue
		}
		goals = append(goals, arg)
	}
	// A uniform command can start directly in its only configuration.
	// Mixed goals keep their individual suffixes, like prerequisites do.
	for i, arg := range goals {
		name, spec, _ := strings.Cut(arg, ":")
		configs := cv.SplitConfigs(spec)
		if i > 0 && !slices.Equal(activeConfigs, configs) {
			buildTargets = goals
			activeConfigs = nil
			break
		}
		activeConfigs = configs
		buildTargets = append(buildTargets, name)
	}

	// Config suffix for state file isolation
	configSuffix := strings.Join(activeConfigs, "-")

	// --complete: output target and config names for shell completion
	if complete {
		f, err := os.Open(file)
		if err != nil {
			return nil // silent failure for completion
		}
		defer f.Close()
		ast, err := cv.Parse(f)
		if err != nil {
			return nil
		}
		g, err := cv.BuildGraph(ast, vars, &cv.BuildState{Targets: make(map[string]*cv.TargetState)}, nil)
		if err != nil {
			return nil
		}
		for _, t := range g.Targets() {
			fmt.Println(t)
		}
		for _, c := range g.ConfigNames() {
			fmt.Println(c)
		}
		return nil
	}

	// --state only needs the build database
	if showState {
		state, err := cv.ReadState(configSuffix)
		if err != nil {
			return err
		}
		if len(buildTargets) == 0 {
			return fmt.Errorf("--state requires at least one target")
		}
		for _, t := range buildTargets {
			db := state
			if name, spec, ok := strings.Cut(t, ":"); ok {
				db, err = cv.ReadState(strings.Join(cv.SplitConfigs(spec), "-"))
				if err != nil {
					return err
				}
				t = name
			}
			ts := db.Targets[t]
			if ts == nil {
				fmt.Printf("no build state recorded for %q\n", t)
				continue
			}
			data, _ := json.MarshalIndent(ts, "", "  ")
			fmt.Printf("state for %q:\n%s\n", t, string(data))
		}
		return nil
	}

	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", file, err)
	}
	defer f.Close()

	ast, err := cv.Parse(f)
	if err != nil {
		return err
	}

	state, err := cv.ReadState(configSuffix)
	if err != nil {
		return err
	}

	g, err := cv.BuildGraph(ast, vars, state, activeConfigs)
	if err != nil {
		return err
	}

	if len(buildTargets) == 0 {
		def := g.DefaultTarget()
		if def == "" {
			return fmt.Errorf("no targets specified and no default target")
		}
		buildTargets = []string{def}
	}

	// --why: explain why targets are stale, then exit
	if why {
		for _, t := range buildTargets {
			reasons, err := g.WhyRebuild(t)
			if err != nil {
				return err
			}
			if len(reasons) == 0 {
				fmt.Printf("%s is up to date\n", t)
			} else {
				fmt.Printf("%s needs rebuilding:\n", t)
				for _, r := range reasons {
					fmt.Printf("  - %s\n", r)
				}
			}
		}
		return nil
	}

	// --graph: print dependency subgraph as DOT, then exit
	if graph {
		return g.PrintGraph(buildTargets)
	}

	if mode != "" {
		if err := g.CheckPortable(buildTargets); err != nil {
			return err
		}
		if mode == "check" {
			*inputs, err = g.DeclaredInputs(buildTargets)
			return err
		}
	}

	// Normal build
	if !dryRun {
		cv.DeclareJobGoals(g, buildTargets, file)
	}
	exec := cv.NewExecutor(g, state, vars, &cv.ExecutorArgs{
		Remote:       mode == "runner",
		Verbose:      verbose,
		Force:        force,
		DryRun:       dryRun,
		Verify:       verify,
		Jobs:         jobs,
		ConfigSuffix: configSuffix,
		Priority:     priority,
	})
	defer exec.Close()

	exec.PlanGates(append(g.ConfigRequires(), buildTargets...))

	// Build config requires targets first, then the main targets.
	var buildErr error
	for _, t := range append(g.ConfigRequires(), buildTargets...) {
		if buildErr = exec.Build(t); buildErr != nil {
			break
		}
	}

	if dryRun {
		return buildErr
	}
	// Save even after a failure: the rules that did succeed stay done.
	if err := exec.Save(); err != nil && buildErr == nil {
		return err
	}
	return buildErr
}

// printJobDetail prints one job in full for cv -status ID: what it is,
// who started it and its metadata, as well as its state.
func printJobDetail(w io.Writer, j *cv.JobStatus) {
	state := string(j.State)
	if j.State == cv.JobDone || j.State == cv.JobFailed {
		state += fmt.Sprintf(" (exit %d)", j.ExitCode)
	}
	fmt.Fprintf(w, "job %s: %s\n", j.ID, state)
	field := func(name, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %-9s %s\n", name+":", strings.ReplaceAll(value, "\n", "\n            "))
		}
	}
	field("label", j.Label)
	field("about", j.About)
	field("started", j.Created.Local().Format("2006-01-02 15:04:05"))
	if !j.Finished.IsZero() {
		field("ended", j.Finished.Local().Format("2006-01-02 15:04:05"))
	}
	field("dir", j.Dir)
	field("args", strings.Join(j.Args, " "))
	field("runner", j.Runner)
	if leg := j.Leg; leg != nil {
		field("leg", leg.State)
		if leg.CoordinatorCPU > 0 {
			field("local cpu", leg.CoordinatorCPU.String())
		}
		field("snapshot", leg.Snapshot)
		field("sync", fmt.Sprintf("%d bytes in %.3fs", leg.SyncBytes, leg.SyncSeconds))
		if !leg.UnreachableSince.IsZero() {
			field("unreachable since", leg.UnreachableSince.Local().Format(time.RFC3339))
		}
		if !leg.LastContact.IsZero() {
			field("contact", leg.LastContact.Local().Format(time.RFC3339))
		}
	}
	field("priority", cv.JobPriority(j))
	field("note", j.Note)
	if ji := j.Impatience; ji != nil {
		if f := ji.Floor; f != nil {
			floor := fmt.Sprintf("%s on `%s`: %q", cv.FormatDuration(f.Min), f.Rule, f.Reason)
			if f.Note != "" {
				floor += " (" + f.Note + ")"
			}
			if r := cv.JobWasteRatio(j); r > 0 {
				floor += fmt.Sprintf("; this run took %.1f× it", r)
			}
			field("floor", floor)
		} else if ji.NoFloor != "" {
			field("floor", "none: "+ji.NoFloor)
		}
		field("commit", ji.Commit)
		field("volume error", ji.VolumeError)
		if ji.Proven != "" {
			field("proven", ji.Proven)
		}
		if u := ji.Use; u != nil {
			field("cpu", fmt.Sprintf("%s over %s: %.1f of %d cores busy (load %.0f)", cv.FormatDuration(u.CPU), cv.FormatDuration(u.Wall),
				float64(u.CPU)/float64(u.Wall), u.Cores, u.Load))
		}
		if u := ji.Usual; u != nil {
			field("usual", fmt.Sprintf("%s over %d runs (%s–%s); slower past %s", cv.FormatDuration(u.Median), u.Runs,
				cv.FormatDuration(u.Fastest), cv.FormatDuration(u.Slowest), cv.FormatDuration(u.SlowAt)))
		}
		for _, n := range ji.Nudges {
			to := "to thread " + n.Thread
			if !n.Delivered {
				to = "not delivered: " + n.Error
			}
			field("nudged", fmt.Sprintf("%s at %s, %s", n.Kind, n.At.Local().Format("15:04:05"), to))
		}
	}
	if pools := formatJobPools(j.Leases); pools != "-" {
		field("pools", pools)
	}
	if j.Guarded {
		field("guard", "submitted from inside the guard; commands run through the guard shell")
	}
	if o := j.Origin; o != nil {
		field("t3", o.T3Thread)
		field("claude", o.ClaudeSession)
		field("codex", o.CodexThread)
		field("parent", o.ParentJob)
	}
	keys := make([]string, 0, len(j.Meta))
	for k := range j.Meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		name := ""
		if i == 0 {
			name = "meta:"
		}
		fmt.Fprintf(w, "  %-9s %s=%s\n", name, k, j.Meta[k])
	}
}
