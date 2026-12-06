// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The observer's world for a test: a fake t3 command whose `thread send`
// appends the notice to a per-thread file, or drops it (a silent miss); a
// thread reader over those files; and a reporter that remembers what it
// was asked to file.

type fakeThreads struct {
	dir     string
	running map[string]bool
}

func (f *fakeThreads) Thread(_ context.Context, id string) (*threadView, error) {
	v := &threadView{Complete: true, Running: f.running[id]}
	file, err := os.Open(filepath.Join(f.dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		role, text, _ := strings.Cut(sc.Text(), "\t")
		v.Messages = append(v.Messages, threadMessage{Role: role, Text: text})
	}
	return v, sc.Err()
}

// answer appends the thread's reply after whatever it has received.
func (f *fakeThreads) answer(t *testing.T, id string) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(f.dir, id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	file.WriteString("assistant\tOn it.\n")
}

type filed struct {
	id, kind string
	jobs     []string
}

type fakeReporter struct {
	calls    []filed
	disposed map[string]bool
	next     int
}

func (r *fakeReporter) File(_ context.Context, id, kind string, findings []observedFinding) (string, error) {
	if id == "" {
		r.next++
		id = "T" + string(rune('0'+r.next))
	}
	var jobs []string
	for _, f := range findings {
		if f.Evidence == "" {
			return "", errors.New("a finding without evidence")
		}
		jobs = append(jobs, f.JobID)
	}
	r.calls = append(r.calls, filed{id, kind, jobs})
	return id, nil
}

func (r *fakeReporter) Open(_ context.Context, id string) (bool, error) { return !r.disposed[id], nil }

type observerWorld struct {
	cv, work, sent, silent string
	threads                *fakeThreads
	reporter               *fakeReporter
	start                  time.Time
	state                  string
}

func newObserverWorld(t *testing.T) *observerWorld {
	w := &observerWorld{cv: buildCV(t), work: t.TempDir(), start: time.Now().Add(-time.Second)}
	t.Setenv("CV_STATE_HOME", t.TempDir())
	store := t.TempDir()
	w.threads = &fakeThreads{dir: store, running: map[string]bool{}}
	w.reporter = &fakeReporter{disposed: map[string]bool{}}
	w.state = filepath.Join(t.TempDir(), "observer.json")
	bin := t.TempDir()
	w.sent = filepath.Join(bin, "t3")
	// `t3 thread send <thread> <message>`: the message reaches the thread.
	script := "#!/bin/sh\n[ \"$1 $2\" = 'thread send' ] || exit 2\nprintf 'user\\t%s\\n' \"$4\" >> '" + store + "/'\"$3\"\n"
	if err := os.WriteFile(w.sent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The injected miss: the client reports success and sends nothing.
	w.silent = filepath.Join(bin, "t3-silent")
	if err := os.WriteFile(w.silent, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return w
}

// run starts a job whose notice goes to thread through cli, and waits for
// it to end and its notice to go.
func (w *observerWorld) run(t *testing.T, thread, cli string, command ...string) string {
	t.Helper()
	job, cmd, _, err := startJobProcess(&StartJobArgs{
		Exe:        w.cv,
		Dir:        w.work,
		Args:       append([]string{"--"}, command...),
		Env:        os.Environ(),
		Notify:     &NotifySpec{Kind: NotifyT3, Target: thread, CLIPath: cli},
		Submission: NewSubmissionKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd != nil {
		cmd.Wait()
	}
	if _, err := WaitJob(w.cv, job.ID); err != nil {
		t.Fatal(err)
	}
	return job.ID
}

// observe runs a pass as if it were later by after.
func (w *observerWorld) observe(t *testing.T, after time.Duration) {
	t.Helper()
	err := Observe(context.Background(), &ObserveArgs{
		StatePath: w.state,
		Since:     w.start,
		Grace:     time.Minute,
		Follow:    30 * time.Minute,
		now:       func() time.Time { return time.Now().Add(after) },
		threads:   w.threads,
		reporter:  w.reporter,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (w *observerWorld) verdict(t *testing.T, id string) *jobVerdict {
	t.Helper()
	var st observerState
	if err := readJSONFile(w.state, &st); err != nil {
		t.Fatal(err)
	}
	return st.Jobs[id]
}

// The pilot in miniature: an injected miss is filed and a healthy control
// is not, and neither is judged before the grace period ends.
func TestObserverFilesAnInjectedMissAndPassesAHealthyControl(t *testing.T) {
	w := newObserverWorld(t)
	control := w.run(t, "owner", w.sent, "true")
	miss := w.run(t, "owner", w.silent, "true")

	w.observe(t, 0) // within the grace period
	if len(w.reporter.calls) != 0 || w.verdict(t, control) != nil || w.verdict(t, miss) != nil {
		t.Fatalf("the observer judged jobs within the grace period: calls %v", w.reporter.calls)
	}

	w.observe(t, 2*time.Hour)
	if v := w.verdict(t, control); v == nil || v.Verdict != verdictHealthy {
		t.Fatalf("control job %s = %+v, want healthy", control, v)
	}
	if v := w.verdict(t, miss); v == nil || v.Kind != findingMissedDelivery {
		t.Fatalf("injected miss job %s = %+v, want a missed delivery", miss, v)
	}
	if len(w.reporter.calls) != 1 || !slices.Equal(w.reporter.calls[0].jobs, []string{miss}) {
		t.Fatalf("filed %v, want one report of job %s", w.reporter.calls, miss)
	}

	// Replay: another pass, as after a restart, files nothing again.
	w.observe(t, 3*time.Hour)
	if len(w.reporter.calls) != 1 {
		t.Fatalf("a second pass filed again: %v", w.reporter.calls)
	}
}

// A failure is healthy when it is handled: recovered by a later run, or
// answered by its thread. Left unanswered, it is stranded work.
func TestObserverTellsAHandledFailureFromStrandedWork(t *testing.T) {
	w := newObserverWorld(t)
	recovered := w.run(t, "a", w.sent, "sh", "-c", "test -f ok")
	os.WriteFile(filepath.Join(w.work, "ok"), nil, 0o644)
	w.run(t, "a", w.sent, "sh", "-c", "test -f ok")
	answered := w.run(t, "b", w.sent, "sh", "-c", "exit 3")
	w.threads.answer(t, "b")
	stranded := w.run(t, "c", w.sent, "sh", "-c", "exit 4")

	w.observe(t, 10*time.Minute) // past grace, within follow-through
	if v := w.verdict(t, stranded); v != nil {
		t.Fatalf("job %s was judged %+v before its thread had time to answer", stranded, v)
	}
	w.observe(t, 2*time.Hour)
	for id, want := range map[string]string{recovered: verdictHealthy, answered: verdictHealthy, stranded: verdictFinding} {
		if v := w.verdict(t, id); v == nil || v.Verdict != want {
			t.Errorf("job %s = %+v, want %s", id, v, want)
		}
	}
	if v := w.verdict(t, stranded); v == nil || v.Kind != findingStranded {
		t.Fatalf("job %s = %+v, want stranded", stranded, v)
	}
}

// A thread in a turn holds its notices back, so a notice it lacks is not
// yet a miss.
func TestObserverWaitsForAThreadInATurn(t *testing.T) {
	w := newObserverWorld(t)
	w.threads.running["busy"] = true
	id := w.run(t, "busy", w.silent, "true")
	w.observe(t, 2*time.Hour)
	if v := w.verdict(t, id); v != nil {
		t.Fatalf("job %s = %+v while its thread was in a turn, want no verdict yet", id, v)
	}
	w.threads.running["busy"] = false
	w.observe(t, 3*time.Hour)
	if v := w.verdict(t, id); v == nil || v.Kind != findingMissedDelivery {
		t.Fatalf("job %s = %+v once its thread was idle, want a missed delivery", id, v)
	}
}

// Findings of one kind go into one report while it is open; once it has
// been disposed of, a new finding opens a new report.
func TestObserverCorrelatesFindingsIntoOneOpenReport(t *testing.T) {
	w := newObserverWorld(t)
	first := w.run(t, "owner", w.silent, "true")
	second := w.run(t, "owner", w.silent, "true")
	w.observe(t, 2*time.Hour)
	if len(w.reporter.calls) != 1 || len(w.reporter.calls[0].jobs) != 2 {
		t.Fatalf("filed %v, want one report of both jobs", w.reporter.calls)
	}
	report := w.reporter.calls[0].id

	third := w.run(t, "owner", w.silent, "true")
	w.observe(t, 3*time.Hour)
	last := w.reporter.calls[len(w.reporter.calls)-1]
	if last.id != report || !slices.Equal(last.jobs, []string{first, second, third}) {
		t.Fatalf("filed %+v, want report %s updated with jobs %s, %s, %s", last, report, first, second, third)
	}

	w.reporter.disposed[report] = true
	fourth := w.run(t, "owner", w.silent, "true")
	w.observe(t, 4*time.Hour)
	last = w.reporter.calls[len(w.reporter.calls)-1]
	if last.id == report || !slices.Equal(last.jobs, []string{fourth}) {
		t.Fatalf("filed %+v after report %s was disposed of, want a new report of job %s alone", last, report, fourth)
	}
}

// Jobs that ended before the observer was first deployed are not judged.
func TestObserverStartsFromItsBaseline(t *testing.T) {
	w := newObserverWorld(t)
	old := w.run(t, "owner", w.silent, "true")
	w.start = time.Time{} // no Since: the first pass sets the baseline
	w.observe(t, 2*time.Hour)
	if v := w.verdict(t, old); v != nil || len(w.reporter.calls) != 0 {
		t.Fatalf("job %s from before the baseline was judged %+v", old, v)
	}
}

func runGit(dir string, args ...string) error {
	return exec.Command("git", append([]string{"-C", dir}, args...)...).Run()
}

func TestSupportRouteResolvesAndVerifiesTheLedger(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CV_SUPPORT_LEDGER", dir)
	if l := ResolveSupportLedger(); l.Found {
		t.Fatalf("a directory without bullseye.yaml resolved as found: %+v", l)
	}
	if out := supportRoute(); out.FileReport != nil || !strings.Contains(out.Summary, CVIssuesURL) {
		t.Fatalf("with no ledger, cv_support = %+v; want only GitHub Issues", out)
	}
	os.WriteFile(filepath.Join(dir, "bullseye.yaml"), []byte("targets: {}\n"), 0o644)
	if l := ResolveSupportLedger(); !l.Found || l.Verified || l.Cwd != dir {
		t.Fatalf("an unverified ledger = %+v; want found, not verified", l)
	}
	if err := runGit(dir, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(dir, "remote", "add", "origin", "git@github.com:marcelocantos/cv.git"); err != nil {
		t.Fatal(err)
	}
	l := ResolveSupportLedger()
	if !l.Found || !l.Verified || l.ResolvedBy != "CV_SUPPORT_LEDGER" {
		t.Fatalf("cv's checkout = %+v; want found and verified", l)
	}
	out := supportRoute()
	if out.FileReport == nil || out.FileReport.Tool != "bullseye_commit" || out.FileReport.Arguments["cwd"] != dir || out.FileReport.Arguments["op"] != "track" {
		t.Fatalf("file_report = %+v; want a bullseye_commit track call on %s", out.FileReport, dir)
	}
}

// The reporter files through a bullseye MCP server: a new report is a
// track that names it and takes its id from the result's `ids:` line; an
// update is a track of that id; a report is open until achieved or set
// aside.
func TestObserverFilesThroughBullseyeMCP(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "bullseye.yaml"), []byte("targets: {}\n"), 0o644)
	t.Setenv("CV_SUPPORT_LEDGER", dir)

	var commits []map[string]any
	srv := mcp.NewServer(&mcp.Implementation{Name: "bullseye", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "bullseye_commit", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			json.Unmarshal(req.Params.Arguments, &args)
			commits = append(commits, args)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "# result\nok: true\nop: track\nids: T42\nchanged: T42\n"}}}, nil
		})
	srv.AddTool(&mcp.Tool{Name: "bullseye_query", InputSchema: &jsonschema.Schema{Type: "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"id":"T42","target":{"status":"achieved"}}`}}}, nil
		})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer hs.Close()
	t.Setenv("CV_BULLSEYE_MCP_URL", hs.URL)

	r, err := newBullseyeReporter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	findings := []observedFinding{{JobID: "7", Evidence: "job 7: evidence"}}
	id, err := r.File(context.Background(), "", findingMissedDelivery, findings)
	if err != nil || id != "T42" {
		t.Fatalf("File = %q, %v; want T42", id, err)
	}
	created := commits[0]
	if created["cwd"] != dir || created["op"] != "track" || created["name"] == nil || !strings.Contains(created["context"].(string), "job 7: evidence") {
		t.Fatalf("the new report's call = %v", created)
	}
	if _, err := r.File(context.Background(), "T42", findingMissedDelivery, findings); err != nil {
		t.Fatal(err)
	}
	if updated := commits[1]; updated["id"] != "T42" || updated["name"] != nil {
		t.Fatalf("the update's call = %v; want a track of T42 that leaves its name alone", updated)
	}
	if open, err := r.Open(context.Background(), "T42"); err != nil || open {
		t.Fatalf("Open(achieved) = %v, %v; want false", open, err)
	}
}

// A dry run judges and prints, and leaves no state behind.
func TestObserverDryRunLeavesNoTrace(t *testing.T) {
	w := newObserverWorld(t)
	w.run(t, "owner", w.silent, "true")
	var out strings.Builder
	err := Observe(context.Background(), &ObserveArgs{
		StatePath: w.state, Since: w.start, Grace: time.Minute, DryRun: true, Out: &out,
		now: func() time.Time { return time.Now().Add(2 * time.Hour) }, threads: w.threads, reporter: w.reporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), findingMissedDelivery) {
		t.Fatalf("the dry run printed %q; want the missed delivery", out.String())
	}
	if _, err := os.Stat(w.state); !errors.Is(err, os.ErrNotExist) || len(w.reporter.calls) != 0 {
		t.Fatalf("the dry run left state (%v) or filed %v", err, w.reporter.calls)
	}
}
