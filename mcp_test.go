// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpSession connects the SDK's own client to the interface over
// Streamable HTTP, as a coordinating agent would.
func mcpSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(NewMCPHandler(&MCPArgs{Version: "test"}))
	t.Cleanup(srv.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "cv-test", Version: "test"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// callTool calls a tool and returns its raw structured result, failing the
// test if the call errs or the result is a tool error.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	if res.IsError {
		t.Fatalf("%s %v: tool error %+v", name, args, res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, raw)
	}
	return string(raw)
}

// runJob starts a detached job and waits for it to end.
func runJob(t *testing.T, cv, dir string, env, args []string) *JobStatus {
	t.Helper()
	job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: dir, Args: args, Env: env, Label: "probe", Submission: NewSubmissionKey()})
	if err != nil {
		t.Fatal(err)
	}
	if cmd != nil {
		cmd.Wait()
	}
	st, err := WaitJob(cv, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// setT3LookupTimeout changes the lookup's bound until the test ends. Call
// it before mcpSession, so the server is closed before it is restored.
func setT3LookupTimeout(t *testing.T, d time.Duration) {
	old := t3LookupTimeout
	t.Cleanup(func() { t3LookupTimeout = old })
	t3LookupTimeout = d
}

// A lookup that does not answer is reported, not shown as a thread with no
// link; the answer waits for one such lookup only, and the next asks again.
func TestMCPSaysWhyAThreadLinkIsMissing(t *testing.T) {
	dir := t.TempDir()
	cli, sleepers := filepath.Join(dir, "t3"), filepath.Join(dir, "sleepers")
	script := func(body string) {
		if err := os.WriteFile(cli, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // the sleepers this test started, by pid
		data, _ := os.ReadFile(sleepers)
		for _, f := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
				if p, err := os.FindProcess(pid); err == nil {
					p.Kill()
				}
			}
		}
	})
	t.Setenv("T3CODE_CLI_PATH", cli)
	r := &t3Resolver{cache: map[string]t3Entry{}}
	ask := func() []mcpJob {
		jobs := []mcpJob{{T3Thread: &mcpT3Thread{ID: "a"}}, {T3Thread: &mcpT3Thread{ID: "b"}}}
		r.fill(context.Background(), jobs)
		return jobs
	}

	// Never answers, and leaves a child holding its output open.
	script("sleep 600 & echo $! >>'" + sleepers + "'\nwait")
	setT3LookupTimeout(t, time.Second)
	start := time.Now()
	jobs := ask()
	if took := time.Since(start); took > testWaitLimit {
		t.Fatalf("a lookup with a 1s bound took %v", took)
	}
	if a, b := jobs[0].T3Thread, jobs[1].T3Thread; a.Link != "" || !strings.Contains(a.LinkError, "did not answer within 1s") || !strings.Contains(b.LinkError, "not looked up") {
		t.Fatalf("threads = %+v, %+v; want a timeout, then no second lookup", a, b)
	}

	t3LookupTimeout = testWaitLimit
	script("exit 1")
	if a := ask()[0].T3Thread; !strings.Contains(a.LinkError, "exit status 1") {
		t.Fatalf("thread = %+v; want the failure", a)
	}
	r.cache = map[string]t3Entry{}
	script(`echo '{"thread":{"title":"Owner","link":"https://example.test/x"}}'`)
	if a := ask()[0].T3Thread; a.Link == "" || a.LinkError != "" {
		t.Fatalf("thread = %+v; want its link", a)
	}
}

// The two questions: which jobs need attention, and what happened to this
// one. A failed job that a later run of the same command recovered needs
// none; one nothing recovered does. Nothing private reaches a response.
func TestMCPAnswersWhichJobsNeedAttentionAndWhatHappened(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	fakeT3 := filepath.Join(t.TempDir(), "t3")
	if err := os.WriteFile(fakeT3, []byte("#!/bin/sh\necho '{\"thread\":{\"title\":\"Owner\",\"link\":\"https://example.test/threads/'\"$3\"'\"}}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("T3CODE_CLI_PATH", fakeT3)
	// This test wants the answer, however long a loaded machine takes.
	setT3LookupTimeout(t, testWaitLimit)

	const secret = "s3cr3t-env-value"
	env := append(os.Environ(), "T3CODE_THREAD_ID=thread-owner", "CV_PROBE_SECRET="+secret)
	work := t.TempDir()
	check := []string{"-pool", "probe", "--", "sh", "-c", "test -f ok || { echo missing ok; exit 3; }"}

	failed := runJob(t, cv, work, env, check)
	if err := os.WriteFile(filepath.Join(work, "ok"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	retried := runJob(t, cv, work, env, check)
	broken := runJob(t, cv, work, env, []string{"--", "sh", "-c", "echo broken; exit 5"})
	if failed.State != JobFailed || retried.State != JobDone || broken.State != JobFailed {
		t.Fatalf("setup: jobs ended %s, %s, %s; want failed, done, failed", failed.State, retried.State, broken.State)
	}

	cs := mcpSession(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.OutputSchema == nil {
			t.Errorf("tool %s: want read-only, with an output schema", tool.Name)
		}
		for _, schema := range []any{tool.InputSchema, tool.OutputSchema} {
			if raw, _ := json.Marshal(schema); strings.Contains(string(raw), `"null"`) {
				t.Errorf("tool %s: a schema allows null, which no response sends:\n%s", tool.Name, raw)
			}
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"cv_job", "cv_jobs", "cv_support"}) {
		t.Fatalf("tools = %v, want cv_job, cv_jobs and cv_support", names)
	}

	var raws []string
	var attention jobsOutput
	raws = append(raws, callTool(t, cs, "cv_jobs", map[string]any{"attention": true}, &attention))
	if len(attention.Jobs) != 1 || attention.Jobs[0].ID != broken.ID {
		t.Fatalf("jobs needing attention = %+v, want only job %s", attention.Jobs, broken.ID)
	}

	var all jobsOutput
	raws = append(raws, callTool(t, cs, "cv_jobs", map[string]any{"limit": 2}, &all))
	if all.Matched != 3 || !all.Truncated || len(all.Jobs) != 2 || all.Jobs[0].ID != broken.ID || all.Jobs[1].ID != retried.ID {
		t.Fatalf("cv_jobs limit 2 = %+v, want the newest two of three, %s then %s", all, broken.ID, retried.ID)
	}

	var byPool jobsOutput
	raws = append(raws, callTool(t, cs, "cv_jobs", map[string]any{"pool": "probe", "states": []string{"failed"}}, &byPool))
	if len(byPool.Jobs) != 1 || byPool.Jobs[0].ID != failed.ID {
		t.Fatalf("failed jobs in pool probe = %+v, want job %s", byPool.Jobs, failed.ID)
	}
	j := byPool.Jobs[0]
	if j.ExitCode == nil || *j.ExitCode != 3 || j.RecoveredBy != retried.ID || j.NeedsAttention || j.Label != "probe" || j.Pool != "probe" {
		t.Fatalf("failed job = %+v, want exit 3, pool probe, recovered by %s, needing no attention", j, retried.ID)
	}
	if j.T3Thread == nil || j.T3Thread.ID != "thread-owner" || j.T3Thread.Link != "https://example.test/threads/thread-owner" {
		t.Fatalf("failed job's thread = %+v, want thread-owner with its link", j.T3Thread)
	}
	if !slices.Equal(j.Command, check[3:]) {
		t.Fatalf("command = %q, want %q", j.Command, check[3:])
	}

	var what jobOutput
	raws = append(raws, callTool(t, cs, "cv_job", map[string]any{"id": failed.ID}, &what))
	if what.Job.State != "failed" || len(what.History) != 1 || what.History[0].Outcome != "exited" {
		t.Fatalf("cv_job %s = %+v, want failed after one launch that exited", failed.ID, what)
	}
	// A CI runner may itself run throttled, and then the job's log starts
	// with cv's priority warning (🎯T31); this test is about the rest.
	lines := slices.DeleteFunc(slices.Clone(what.Log.Lines), func(l string) bool { return strings.HasPrefix(l, throttleWarning) })
	if !slices.Equal(lines, []string{"missing ok"}) || what.Log.Truncated {
		t.Fatalf("log = %+v, want the one line the job wrote", what.Log)
	}
	// Ids are numbers, and a client may send one as a number.
	numeric, err := strconv.Atoi(retried.ID)
	if err != nil {
		t.Fatal(err)
	}
	var fixed jobOutput
	raws = append(raws, callTool(t, cs, "cv_job", map[string]any{"id": numeric}, &fixed))
	if fixed.Job.State != "done" || fixed.Job.ExitCode == nil || *fixed.Job.ExitCode != 0 || !slices.Equal(fixed.Recovers, []string{failed.ID}) {
		t.Fatalf("cv_job %s = %+v, want done, exit 0, recovering %s", retried.ID, fixed, failed.ID)
	}

	for _, private := range []string{secret, "CV_PROBE_SECRET", failed.Token, failed.Submission, "\"env\""} {
		for _, raw := range raws {
			if strings.Contains(raw, private) {
				t.Fatalf("a response carries %q:\n%s", private, raw)
			}
		}
	}

	for _, bad := range []struct {
		tool string
		args map[string]any
	}{
		{"cv_job", map[string]any{"id": "999"}},
		{"cv_job", map[string]any{"id": "../1"}},
		{"cv_jobs", map[string]any{"states": []string{"bogus"}}},
		{"cv_job", map[string]any{"id": true}},
	} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: bad.tool, Arguments: bad.args})
		if err != nil {
			t.Fatalf("%s %v: %v", bad.tool, bad.args, err)
		}
		if !res.IsError {
			t.Errorf("%s %v succeeded; want a tool error", bad.tool, bad.args)
		}
	}
}

// A job whose first launch was interrupted and which was resumed shows
// both launches, the interrupted one and the one that finished it.
func TestMCPShowsAnInterruptedLaunchAndTheResumeThatFinishedIt(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dieAfterClaiming(t, &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "true"},
		Env:        os.Environ(),
		Submission: NewSubmissionKey(),
	})
	id := onlyJob(t).ID
	cs := mcpSession(t)

	var never jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": id}, &never)
	if never.Job.State != "interrupted" || !never.Job.NeedsAttention || len(never.History) != 0 {
		t.Fatalf("a job never launched = %+v, want interrupted, needing attention, with no launches", never)
	}

	// Its first launch dies: the lease lapses without a result.
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	first, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool(id), JobID: id, Attempt: 1})
	if err == nil {
		err = l.MarkLapsed(first)
	}
	l.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := ResumeJob(cv, id, false); err != nil {
		t.Fatal(err)
	}
	if st, err := WaitJob(cv, id); err != nil || st.State != JobDone {
		t.Fatalf("the resumed job = %v, %v; want done", st, err)
	}

	var resumed jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": id}, &resumed)
	var outcomes []string
	for _, a := range resumed.History {
		outcomes = append(outcomes, a.Outcome)
	}
	if resumed.Job.State != "done" || resumed.Job.NeedsAttention || resumed.Job.Attempts != 2 || !slices.Equal(outcomes, []string{"interrupted", "exited"}) {
		t.Fatalf("the resumed job = %+v, history %v; want done after 2 attempts, interrupted then exited", resumed.Job, outcomes)
	}
}

func TestMCPListensOnlyOnLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "192.0.2.1:0", ":0", "example.com:0"} {
		if ln, err := ListenMCP(addr); err == nil {
			ln.Close()
			t.Errorf("ListenMCP(%q) succeeded; want a refusal", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "localhost:0"} {
		ln, err := ListenMCP(addr)
		if err != nil {
			t.Errorf("ListenMCP(%q): %v", addr, err)
			continue
		}
		ln.Close()
	}
}

// Only -pool, -needs and the command survive; every other flag and its
// value is dropped, a token among them.
func TestMCPDescribesArgsFromAnAllowlist(t *testing.T) {
	pool, needs, cmd := describeArgs([]string{"-webhook-token", "tok", "-pool=lab", "-needs", "mem=8G", "-v", "--", "make", "-j8"})
	if pool != "lab" || needs != "mem=8G" || !slices.Equal(cmd, []string{"make", "-j8"}) {
		t.Fatalf("describeArgs = %q, %q, %q", pool, needs, cmd)
	}
	_, _, targets := describeArgs([]string{"-webhook", "https://x/hook", "-f", "cvfile", "gate", "test"})
	if !slices.Equal(targets, []string{"gate", "test"}) {
		t.Fatalf("targets = %q, want gate test", targets)
	}
}

func TestMCPLogTailIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	long := strings.Repeat("x", maxLogTailBytes) + "\nlast\n"
	if err := os.WriteFile(path, []byte("first\n"+long), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := tailLog(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || got.Lines[len(got.Lines)-1] != "last" || slices.Contains(got.Lines, "first") {
		t.Fatalf("tail = %d lines, truncated %v; want the end only, truncated", len(got.Lines), got.Truncated)
	}
	total := 0
	for _, l := range got.Lines {
		total += len(l)
	}
	if total > maxLogTailBytes {
		t.Fatalf("tail holds %d bytes, over the %d limit", total, maxLogTailBytes)
	}
}
