// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The observer is a small check that cv's promise to the agent that
// started a job was kept. It is independent of the path it checks: it
// does not trust cv's record that a notice was sent, but looks for the
// notice in the owning T3 thread, and for that thread's answer. It acts on
// nothing. What it finds actionable it files in cv's support route, the
// ledger cv_support resolves, through bullseye's MCP server, as any other
// reporter would.
//
// For each ended job that had a T3 notice, once the grace period has
// passed, it gives one verdict:
//
//   - healthy: the notice arrived and the job succeeded, was stopped on
//     purpose (cancelled), failed or was interrupted and a later run of the
//     same command recovered it, or its thread answered the notice;
//   - missed delivery: cv recorded the notice as failed or still unsent,
//     or recorded it sent though the thread has no such message;
//   - stranded: the notice arrived for a failure or an interruption that
//     nobody recovered and the thread never answered.
//
// A job it cannot judge yet (its thread is in a turn, which holds notices
// back, or is out of reach) waits for the next pass. Verdicts and filed
// findings live in a state file, so passes resume where the last one
// stopped, through downtime, and nothing is reported twice. Findings of one
// kind go into one active report, and later jobs are added to it as
// evidence; once the product owner has disposed of it, a new finding opens
// a new report.

// Finding kinds.
const (
	findingMissedDelivery = "missed_delivery"
	findingStranded       = "stranded"
)

// Verdicts.
const (
	verdictHealthy = "healthy"
	verdictFinding = "finding"
)

const (
	defaultObserveGrace  = 10 * time.Minute
	defaultObserveFollow = time.Hour
	// observeThreadMessages is how far back in a thread the observer
	// looks for a notice. A thread longer than this whose notice is not
	// in view is inconclusive, never a miss.
	observeThreadMessages = 2000
	// observeStuckTurn is how long a thread may stay in a turn before a
	// notice it still lacks counts as missed.
	observeStuckTurn = 24 * time.Hour
	// observerStateFile sits beside ledger.db. Its baseline, set by the
	// first pass, keeps the observer from judging jobs that ended before
	// it was deployed.
	observerStateFile = "observer.json"

	defaultBullseyeMCPURL = "http://127.0.0.1:18743/mcp"
	bullseyeMCPURLEnv     = "CV_BULLSEYE_MCP_URL"
)

// ObserveArgs configures one observer pass.
type ObserveArgs struct {
	// StatePath is the observer's state file; "" means observer.json
	// beside ledger.db.
	StatePath string
	// Grace is how long after a job ends before its notice is judged.
	Grace time.Duration
	// Follow is how long a thread has to answer a failure.
	Follow time.Duration
	// Since judges only jobs that ended after it. The zero value means
	// the state file's baseline, which a first pass sets to now.
	Since time.Time
	// DryRun prints findings and files nothing.
	DryRun bool
	Out    io.Writer

	now      func() time.Time
	threads  threadReader
	reporter findingReporter
}

// observerState is what one pass leaves for the next.
type observerState struct {
	Baseline time.Time               `json:"baseline"`
	Jobs     map[string]*jobVerdict  `json:"jobs"`
	Reports  map[string]*reportState `json:"reports"` // by finding kind
}

type jobVerdict struct {
	Verdict string    `json:"verdict"`
	Kind    string    `json:"kind,omitempty"`
	Reason  string    `json:"reason"`
	Judged  time.Time `json:"judged"`
	// Evidence is what a finding's report says about the job.
	Evidence string `json:"evidence,omitempty"`
	// Report is the target this finding was filed in.
	Report string `json:"report,omitempty"`
}

type reportState struct {
	ID   string   `json:"id"`
	Jobs []string `json:"jobs"`
}

// observedFinding is a finding with the evidence the report carries.
type observedFinding struct {
	JobID    string
	Evidence string
}

// threadView is what the observer sees of a T3 thread.
type threadView struct {
	Running  bool
	Complete bool // every message is in Messages
	Messages []threadMessage
}

type threadMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type threadReader interface {
	Thread(ctx context.Context, id string) (*threadView, error)
}

// findingReporter files findings in the support route.
type findingReporter interface {
	// File files or updates the report for kind, carrying every job it
	// covers, and returns its id. id is "" for a new report.
	File(ctx context.Context, id, kind string, findings []observedFinding) (string, error)
	// Open reports whether the report is still undisposed.
	Open(ctx context.Context, id string) (bool, error)
}

// noticeRecord is cv's own record of a job's notice.
type noticeRecord struct {
	Thread    string
	SentAt    string
	SentState string
	LastError string
	// Collected is set when the cv -d -wait that started the job reported
	// its end, so no notice was sent (🎯T21; in v0.19.0, a cv -wait from
	// the job's own thread, 🎯T20).
	Collected bool
}

// t3Notices returns cv's record of every T3 notice, by job.
func (l *Ledger) t3Notices() (map[string]noticeRecord, error) {
	rows, err := l.db.Query(`SELECT job_id, target, COALESCE(sent_at, ''), COALESCE(sent_state, ''), last_error, collected_by IS NOT NULL
		FROM job_notify WHERE kind = ?`, NotifyT3)
	if err != nil {
		return nil, fmt.Errorf("ledger: reading notices: %w", err)
	}
	defer rows.Close()
	out := map[string]noticeRecord{}
	for rows.Next() {
		var id string
		var r noticeRecord
		if err := rows.Scan(&id, &r.Thread, &r.SentAt, &r.SentState, &r.LastError, &r.Collected); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// Observe runs one observer pass.
func Observe(ctx context.Context, args *ObserveArgs) error {
	if args.Grace <= 0 {
		args.Grace = defaultObserveGrace
	}
	if args.Follow <= 0 {
		args.Follow = defaultObserveFollow
	}
	if args.now == nil {
		args.now = time.Now
	}
	if args.Out == nil {
		args.Out = io.Discard
	}
	if args.threads == nil {
		args.threads = t3CLIThreads{}
	}
	if args.StatePath == "" {
		ledgerPath, err := LedgerFile()
		if err != nil {
			return err
		}
		args.StatePath = filepath.Join(filepath.Dir(ledgerPath), observerStateFile)
	}
	now := args.now()

	state := &observerState{Jobs: map[string]*jobVerdict{}, Reports: map[string]*reportState{}}
	if err := readJSONFile(args.StatePath, state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("observer state %s: %w", args.StatePath, err)
	}
	if state.Jobs == nil {
		state.Jobs = map[string]*jobVerdict{}
	}
	if state.Reports == nil {
		state.Reports = map[string]*reportState{}
	}
	if state.Baseline.IsZero() {
		state.Baseline = now
	}
	since := args.Since
	if since.IsZero() {
		since = state.Baseline
	}

	jobs, err := listJobs(false)
	if err != nil {
		return err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	notices, err := ledger.t3Notices()
	if err != nil {
		ledger.Close()
		return err
	}
	ended := map[string]time.Time{}
	for _, st := range jobs {
		ended[st.ID] = jobEnded(ledger, st)
	}
	ledger.Close()
	recoveredBy := recoveries(jobs)

	threads := map[string]*threadView{}
	threadErr := map[string]error{}
	found := 0
	for _, st := range jobs {
		n, ok := notices[st.ID]
		if !ok || st.State == JobRunning || state.Jobs[st.ID] != nil {
			continue
		}
		end := ended[st.ID]
		if end.Before(since) || now.Sub(end) < args.Grace {
			continue
		}
		if _, seen := threads[n.Thread]; !seen && threadErr[n.Thread] == nil {
			threads[n.Thread], threadErr[n.Thread] = args.threads.Thread(ctx, n.Thread)
		}
		v := judgeJob(st, n, threads[n.Thread], threadErr[n.Thread], recoveredBy[st.ID], now.Sub(end), args.Follow)
		if v == nil {
			continue // not yet
		}
		v.Judged = now
		if v.Verdict == verdictFinding {
			v.Evidence = findingEvidence(st, n, v, end)
			found++
		}
		state.Jobs[st.ID] = v
		fmt.Fprintf(args.Out, "job %s: %s %s: %s\n", st.ID, v.Verdict, v.Kind, v.Reason)
	}

	fmt.Fprintf(args.Out, "observer pass: %d new finding(s)\n", found)

	// A dry run leaves no trace: no verdict, baseline or report.
	if args.DryRun {
		return nil
	}
	// File the findings, one report per kind. The state is saved first:
	// a finding is recorded as found even if filing fails, and filing is
	// retried each pass until it has a report.
	if err := writeJSONFile(args.StatePath, state); err != nil {
		return err
	}
	if !unfiled(state) {
		return nil
	}
	if args.reporter == nil {
		r, err := newBullseyeReporter(ctx)
		if err != nil {
			return fmt.Errorf("observer: no support route to file findings in: %w", err)
		}
		defer r.Close()
		args.reporter = r
	}
	byKind := map[string][]string{}
	for id, v := range state.Jobs {
		if v.Verdict == verdictFinding && v.Report == "" {
			byKind[v.Kind] = append(byKind[v.Kind], id)
		}
	}
	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	var fileErr error
	for _, kind := range kinds {
		fresh := byKind[kind]
		rep := state.Reports[kind]
		if rep != nil {
			if open, err := args.reporter.Open(ctx, rep.ID); err != nil {
				fileErr = errors.Join(fileErr, err)
				continue
			} else if !open {
				rep = nil // disposed of: a new finding opens a new report
			}
		}
		if rep == nil {
			rep = &reportState{}
		}
		var all []observedFinding
		for _, id := range append(slices.Clone(rep.Jobs), fresh...) {
			all = append(all, observedFinding{JobID: id, Evidence: state.Jobs[id].Evidence})
		}
		sort.Slice(all, func(i, j int) bool { return jobIDLess(all[i].JobID, all[j].JobID) })
		id, err := args.reporter.File(ctx, rep.ID, kind, all)
		if err != nil {
			fileErr = errors.Join(fileErr, err)
			continue
		}
		rep.ID = id
		for _, jobID := range fresh {
			rep.Jobs = append(rep.Jobs, jobID)
			state.Jobs[jobID].Report = id
		}
		state.Reports[kind] = rep
		fmt.Fprintf(args.Out, "filed %d %s finding(s) in %s\n", len(fresh), kind, id)
	}
	if err := writeJSONFile(args.StatePath, state); err != nil {
		return errors.Join(fileErr, err)
	}
	return fileErr
}

func unfiled(state *observerState) bool {
	for _, v := range state.Jobs {
		if v.Verdict == verdictFinding && v.Report == "" {
			return true
		}
	}
	return false
}

func jobIDLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// jobEnded returns when the job ended: its result's time, else when its
// last launch's lease ended, else when it was created.
func jobEnded(l *Ledger, st *JobStatus) time.Time {
	if !st.Finished.IsZero() {
		return st.Finished
	}
	if launches, err := l.JobLaunches(st.ID); err == nil && len(launches) > 0 {
		if t, err := time.Parse(time.RFC3339Nano, launches[len(launches)-1].EndedAt); err == nil {
			return t
		}
	}
	return st.Created
}

// noticeText matches the start of cv's T3 notice for one job.
func noticeText(id string) *regexp.Regexp {
	return regexp.MustCompile(`^cv job ` + regexp.QuoteMeta(id) + ` (done|failed|cancelled|interrupted)\b`)
}

// judgeJob gives the job's verdict, or nil when it cannot be judged yet.
func judgeJob(st *JobStatus, n noticeRecord, th *threadView, thErr error, recoveredBy string, since, follow time.Duration) *jobVerdict {
	missed := func(reason string) *jobVerdict {
		return &jobVerdict{Verdict: verdictFinding, Kind: findingMissedDelivery, Reason: reason}
	}
	if n.Collected {
		return &jobVerdict{Verdict: verdictHealthy, Reason: fmt.Sprintf("%s; the cv waiting for it in thread %s reported its end, so no notice was needed", st.State, n.Thread)}
	}
	if n.SentAt == "" {
		return missed(fmt.Sprintf("cv has not sent its notice to thread %s %s after the job ended (last error: %q)", n.Thread, since.Round(time.Second), n.LastError))
	}
	if thErr != nil || th == nil {
		return nil // the thread is out of reach: try again next pass
	}
	at := -1
	re := noticeText(st.ID)
	for i, m := range th.Messages {
		if m.Role == "user" && re.MatchString(m.Text) {
			at = i
		}
	}
	if at < 0 {
		switch {
		case !th.Complete:
			return nil // the notice may be older than the messages in view
		case th.Running && since < observeStuckTurn:
			return nil // a thread in a turn holds notices back until it ends
		case n.LastError != "":
			return missed(fmt.Sprintf("cv recorded its notice to thread %s as failed at %s (%q), and the thread has no such message", n.Thread, n.SentAt, n.LastError))
		default:
			return missed(fmt.Sprintf("cv recorded its notice to thread %s as sent at %s, but the thread has no such message", n.Thread, n.SentAt))
		}
	}
	healthy := func(reason string) *jobVerdict { return &jobVerdict{Verdict: verdictHealthy, Reason: reason} }
	switch {
	case st.State == JobDone:
		return healthy("done; its notice reached the thread")
	case st.State == JobCancelled:
		return healthy("cancelled on purpose; its notice reached the thread")
	case recoveredBy != "":
		return healthy(fmt.Sprintf("%s; job %s ran the same command in the same directory and succeeded", st.State, recoveredBy))
	}
	answered := slices.ContainsFunc(th.Messages[at+1:], func(m threadMessage) bool { return m.Role == "assistant" })
	switch {
	case answered:
		return healthy(fmt.Sprintf("%s; its notice reached thread %s and the thread answered it", st.State, n.Thread))
	case th.Running || since < follow:
		return nil // the thread may yet answer
	default:
		return &jobVerdict{Verdict: verdictFinding, Kind: findingStranded,
			Reason: fmt.Sprintf("%s and not recovered; its notice reached thread %s, which has not answered it in %s", st.State, n.Thread, since.Round(time.Minute))}
	}
}

func findingEvidence(st *JobStatus, n noticeRecord, v *jobVerdict, ended time.Time) string {
	exit := ""
	if st.State == JobDone || st.State == JobFailed {
		exit = fmt.Sprintf(", exit %d", st.ExitCode)
	}
	label := ""
	if st.Label != "" {
		label = fmt.Sprintf(" %q", st.Label)
	}
	_, _, cmd := describeArgs(st.Args)
	return fmt.Sprintf("job %s%s: %s%s, ended %s, `%s` in %s. Notice: thread %s, cv recorded sent_at=%q state=%q last_error=%q. Verdict: %s",
		st.ID, label, st.State, exit, ended.UTC().Format(time.RFC3339), strings.Join(cmd, " "), st.Dir,
		n.Thread, n.SentAt, n.SentState, n.LastError, v.Reason)
}

// t3CLIThreads reads threads with `t3 thread show`.
type t3CLIThreads struct{}

func (t3CLIThreads) Thread(ctx context.Context, id string) (*threadView, error) {
	cli := t3CLI()
	if cli == "" {
		return nil, errors.New("no t3 command")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, cli, "thread", "show", id, "--json", "--messages", fmt.Sprint(observeThreadMessages)).Output()
	if err != nil {
		return nil, fmt.Errorf("t3 thread show %s: %w", id, err)
	}
	var shown struct {
		Thread struct {
			Status string `json:"status"`
		} `json:"thread"`
		Messages []threadMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil {
		return nil, fmt.Errorf("t3 thread show %s: %w", id, err)
	}
	return &threadView{
		Running:  shown.Thread.Status == "running",
		Complete: len(shown.Messages) < observeThreadMessages,
		Messages: shown.Messages,
	}, nil
}

// bullseyeReporter files findings through bullseye's MCP server, in the
// ledger cv_support resolves.
type bullseyeReporter struct {
	cwd     string
	session *mcp.ClientSession
}

func newBullseyeReporter(ctx context.Context) (*bullseyeReporter, error) {
	l := ResolveSupportLedger()
	if !l.Found {
		return nil, errors.New(l.Note)
	}
	url := os.Getenv(bullseyeMCPURLEnv)
	if url == "" {
		url = defaultBullseyeMCPURL
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "cv-observer", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: url, MaxRetries: 2}, nil)
	if err != nil {
		return nil, fmt.Errorf("bullseye MCP at %s: %w", url, err)
	}
	return &bullseyeReporter{cwd: l.Cwd, session: cs}, nil
}

// Close ends the reporter's MCP session.
func (b *bullseyeReporter) Close() error { return b.session.Close() }

var reportIDLine = regexp.MustCompile(`(?m)^ids: (T[0-9.]+)\s*$`)

func (b *bullseyeReporter) call(ctx context.Context, tool string, args map[string]any) (string, error) {
	res, err := b.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "", fmt.Errorf("bullseye %s: %w", tool, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text.WriteString(t.Text)
		}
	}
	if res.IsError {
		return "", fmt.Errorf("bullseye %s: %s", tool, text.String())
	}
	return text.String(), nil
}

func (b *bullseyeReporter) Open(ctx context.Context, id string) (bool, error) {
	out, err := b.call(ctx, "bullseye_query", map[string]any{"cwd": b.cwd, "view": "target", "id": id, "format": "json"})
	if err != nil {
		return false, err
	}
	var got struct {
		Target struct {
			Status string `json:"status"`
		} `json:"target"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		return false, fmt.Errorf("bullseye target %s: %w", id, err)
	}
	return got.Target.Status != "achieved" && got.Target.Status != "set_aside", nil
}

func (b *bullseyeReporter) File(ctx context.Context, id, kind string, findings []observedFinding) (string, error) {
	name, acceptance := reportWording(kind)
	var ev strings.Builder
	fmt.Fprintf(&ev, "Filed by `cv -observe`, cv's notice observer, which compares cv's record of each job's T3 notice with the owning thread's own messages. %d job(s):\n", len(findings))
	for _, f := range findings {
		fmt.Fprintf(&ev, "\n- %s", f.Evidence)
	}
	args := map[string]any{
		"cwd":                     b.cwd,
		"op":                      "track",
		"context":                 ev.String(),
		"adopt_model_preferences": false,
		"adopt_command_checks":    false,
	}
	if id == "" {
		args["name"] = name
		args["acceptance"] = acceptance
		args["tags"] = []string{"report", "from:cv-observer", "observer:" + kind}
		args["origin"] = "cv -observe"
	} else {
		args["id"] = id
	}
	out, err := b.call(ctx, "bullseye_commit", args)
	if err != nil {
		return "", err
	}
	if id != "" {
		return id, nil
	}
	m := reportIDLine.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("bullseye filed the report but its result names no id:\n%s", out)
	}
	return m[1], nil
}

func reportWording(kind string) (name string, acceptance []string) {
	switch kind {
	case findingMissedDelivery:
		return "Every ended cv job's T3 notice reaches the thread that started it (cv -observe found notices that did not)",
			[]string{"The jobs listed in this report's context are explained: why each notice did not reach its thread.", "The cause is fixed, or recorded as outside cv, and `cv -observe` files no new missed-delivery finding for the same cause."}
	default:
		return "Every failed or interrupted cv job is recovered or answered by the thread that started it (cv -observe found stranded work)",
			[]string{"Each job listed in this report's context is recovered, answered by its thread, or deliberately abandoned with a reason.", "If cv's notice or resume path let the work strand, that is fixed."}
	}
}
