// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The checklist comes from the job's output: each ::step completes the one
// before it, the job's end settles the last, and ::plan names steps still
// to come. A resumed job starts its list again.
func TestJobStepsComeFromTheJobsOutput(t *testing.T) {
	log := strings.Join([]string{
		"::plan Quit the app",
		"::plan Install",
		"::plan Relaunch",
		"::step Old attempt",
		"cv: job 7 resumed (attempt 2)",
		"::plan Quit the app",
		"::plan Install",
		"::plan Relaunch",
		"::step Quit the app",
		"noise ::step not at the start",
		"[recipe] ::step Recipe step",
		"::step   Install  \r",
		"::step ",
		"::step " + strings.Repeat("x", maxStepLineBytes), // overlong: not a step
		"",
	}, "\n")
	started, planned, err := parseSteps(strings.NewReader(log), "7")
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ text, state string }
	got := func(state JobState) []row {
		var rows []row
		for _, s := range checklist(started, planned, state) {
			rows = append(rows, row{s.Text, s.State})
		}
		return rows
	}
	for _, c := range []struct {
		state JobState
		want  []row
	}{
		{JobRunning, []row{{"Quit the app", "done"}, {"Recipe step", "done"}, {"Install", "current"}, {"Relaunch", "pending"}}},
		{JobDone, []row{{"Quit the app", "done"}, {"Recipe step", "done"}, {"Install", "done"}, {"Relaunch", "pending"}}},
		{JobFailed, []row{{"Quit the app", "done"}, {"Recipe step", "done"}, {"Install", "failed"}, {"Relaunch", "pending"}}},
		{JobInterrupted, []row{{"Quit the app", "done"}, {"Recipe step", "done"}, {"Install", "failed"}, {"Relaunch", "pending"}}},
	} {
		if rows := got(c.state); !slices.Equal(rows, c.want) {
			t.Errorf("%s: steps = %v, want %v", c.state, rows, c.want)
		}
	}
	if rows := checklist(nil, nil, JobDone); len(rows) != 0 {
		t.Errorf("a job with no step lines has steps %v", rows)
	}
}

// The page follows a real job while it runs and shows how it ended, for a
// job that succeeded and one that failed. Nothing from the job's saved
// environment reaches the page or its JSON.
func TestJobPageFollowsARunningJobToItsEnd(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	const secret = "s3cr3t-env-value"
	env := append(os.Environ(), "CV_PROBE_SECRET="+secret, "T3CODE_THREAD_ID=thread-owner")

	srv := httptest.NewServer(NewJobPageHandler())
	t.Cleanup(srv.Close)
	var bodies []string
	get := func(path string, want int) string {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("GET %s: HTTP %d, want %d\n%s", path, resp.StatusCode, want, b)
		}
		bodies = append(bodies, string(b))
		return string(b)
	}
	status := func(id string) jobPageData {
		t.Helper()
		var d jobPageData
		if err := json.Unmarshal([]byte(get("/jobs/"+id+"/status.json", http.StatusOK)), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	waitFor := func(id string, what string, ok func(jobPageData) bool) jobPageData {
		t.Helper()
		deadline := time.Now().Add(testWaitLimit)
		for {
			d := status(id)
			if ok(d) {
				return d
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %s: gave up waiting for %s; last %+v", id, what, d)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	states := func(d jobPageData) string {
		var s []string
		for _, st := range d.Steps {
			s = append(s, st.Text+"="+st.State)
		}
		return strings.Join(s, ",")
	}

	work := t.TempDir()
	script := `echo "::plan Relaunch"
echo "::step Quit the app"
echo "::step Install"
while [ ! -f go ]; do sleep 0.02; done
echo "::step Relaunch"
echo "relaunched <ok> & done"
while [ ! -f end ]; do sleep 0.02; done`
	job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: work, Args: []string{"--", "sh", "-c", script}, Env: env, Label: "installer", Submission: NewSubmissionKey()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.WriteFile(filepath.Join(work, "go"), nil, 0o644)
		os.WriteFile(filepath.Join(work, "end"), nil, 0o644)
		if cmd != nil {
			cmd.Wait()
		}
	})

	running := waitFor(job.ID, "two steps", func(d jobPageData) bool { return len(d.Steps) == 3 && d.Steps[1].State == "current" })
	if got := states(running); got != "Quit the app=done,Install=current,Relaunch=pending" || running.State != "running" || !running.Live || running.ExitCode != nil {
		t.Fatalf("running job = %s (%+v); want Quit done, Install current, Relaunch pending, live", got, running)
	}
	if running.Steps[0].Started == nil {
		t.Errorf("the first step has no start time; want the job's start")
	}
	page := get("/jobs/"+job.ID, http.StatusOK)
	for _, want := range []string{`http-equiv="refresh" content="2"`, "Job " + job.ID + ": installer", "Quit the app", "▸", "○", work, "<code>sh -c "} {
		if !strings.Contains(page, want) {
			t.Errorf("running page lacks %q:\n%s", want, page)
		}
	}

	if err := os.WriteFile(filepath.Join(work, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	third := waitFor(job.ID, "the third step", func(d jobPageData) bool { return len(d.Steps) == 3 && d.Steps[2].State == "current" })
	if third.Steps[2].Started == nil {
		t.Errorf("a step first seen after the first look has no start time")
	}
	if err := os.WriteFile(filepath.Join(work, "end"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err := WaitJob(cv, job.ID); err != nil || st.State != JobDone {
		t.Fatalf("job = %v, %v; want done", st, err)
	}
	done := status(job.ID)
	if got := states(done); got != "Quit the app=done,Install=done,Relaunch=done" || done.Live || done.ExitCode == nil || *done.ExitCode != 0 || done.Finished == nil {
		t.Fatalf("finished job = %s (%+v); want every step done, exit 0, not live", got, done)
	}
	page = get("/jobs/"+job.ID, http.StatusOK)
	if strings.Contains(page, "http-equiv") {
		t.Errorf("a finished job's page still refreshes:\n%s", page)
	}
	if !strings.Contains(page, "relaunched &lt;ok&gt; &amp; done") {
		t.Errorf("the log tail is missing or not escaped:\n%s", page)
	}

	failed := runJob(t, cv, t.TempDir(), env, []string{"--", "sh", "-c", `echo "::step Build"; echo "::step Sign"; echo "no identity"; exit 4`})
	if failed.State != JobFailed {
		t.Fatalf("setup: job ended %s, want failed", failed.State)
	}
	f := status(failed.ID)
	if got := states(f); got != "Build=done,Sign=failed" || f.ExitCode == nil || *f.ExitCode != 4 || f.Live {
		t.Fatalf("failed job = %s (%+v); want Build done, Sign failed, exit 4", got, f)
	}
	page = get("/jobs/"+failed.ID, http.StatusOK)
	for _, want := range []string{"failed, exit status 4", "✗", "no identity"} {
		if !strings.Contains(page, want) {
			t.Errorf("failed page lacks %q:\n%s", want, page)
		}
	}

	list := get("/jobs", http.StatusOK)
	if !strings.Contains(list, `href="/jobs/`+failed.ID+`"`) || !strings.Contains(list, `href="/jobs/`+job.ID+`"`) {
		t.Errorf("the job list does not link both jobs:\n%s", list)
	}
	get("/jobs/999", http.StatusNotFound)
	get("/jobs/..%2F1", http.StatusNotFound)

	for _, private := range []string{secret, "CV_PROBE_SECRET", "thread-owner", job.Token, job.Submission, failed.Token, failed.Submission, `"env"`} {
		for _, b := range bodies {
			if strings.Contains(b, private) {
				t.Fatalf("a response carries %q:\n%s", private, b)
			}
		}
	}

	// A browser page on another site that resolves its own name to
	// 127.0.0.1 sends that name as Host, and is refused.
	req, _ := http.NewRequest("GET", srv.URL+"/jobs/"+job.ID, nil)
	req.Host = "rebind.example:18748"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a request for Host rebind.example got HTTP %d, want 403", resp.StatusCode)
	}
}

// Recipes of a local cvfile job mark steps, serial or parallel, though cv
// prefixes their output. A runner job's log is the runner's word: no steps.
func TestRecipeStepLines(t *testing.T) {
	cv := buildCV(t)
	for _, jobs := range []string{"1", "4"} {
		t.Run("-j"+jobs, func(t *testing.T) {
			state, work := t.TempDir(), t.TempDir()
			t.Setenv("CV_STATE_HOME", state)
			if err := os.WriteFile(filepath.Join(work, "cvfile"), []byte("!t:\n    echo '::plan Ship'\n    echo '::step Build'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			job := runJob(t, cv, work, os.Environ(), []string{"-j", jobs, "t"})
			d, _, err := (&jobPages{times: &stepTimes{jobs: map[string]*seenSteps{}}}).data(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, step := range d.Steps {
				got = append(got, step.Text+"="+step.State)
			}
			if want := []string{"Build=done", "Ship=pending"}; !slices.Equal(got, want) {
				t.Fatalf("steps %v, want %v; log %v", got, want, d.Log)
			}
			dir, err := jobDir(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			var stored Job
			if err := readJSONFile(filepath.Join(dir, "job.json"), &stored); err != nil {
				t.Fatal(err)
			}
			stored.Runner = "r"
			if err := writeJSONFile(filepath.Join(dir, "job.json"), &stored); err != nil {
				t.Fatal(err)
			}
			d, _, err = (&jobPages{times: &stepTimes{jobs: map[string]*seenSteps{}}}).data(job.ID)
			if err != nil || len(d.Steps) != 0 {
				t.Fatalf("runner job steps %v, %v", d.Steps, err)
			}
		})
	}
}
