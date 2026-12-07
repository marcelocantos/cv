// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestJobOriginComesFromTheSubmittingEnvironment(t *testing.T) {
	got := jobOriginFromEnv([]string{"T3CODE_THREAD_ID=t3", "CLAUDE_CODE_SESSION_ID=claude", "CODEX_THREAD_ID=codex", "CV_JOB_ID=12", "OTHER=x"})
	want := JobOrigin{T3Thread: "t3", ClaudeSession: "claude", CodexThread: "codex", ParentJob: "12"}
	if got == nil || *got != want {
		t.Errorf("origin = %+v, want %+v", got, want)
	}
	if o := jobOriginFromEnv([]string{"CV_JOB_ID=../1", "PATH=/bin"}); o != nil {
		t.Errorf("origin = %+v, want none: no harness variable, and a parent id that is not a job id", o)
	}
}

func TestJobMetaRefusesWhatItCannotShow(t *testing.T) {
	var m JobMeta
	for _, ok := range []string{"target=T19", "pr=", "url=https://x.test/a=b"} {
		if err := m.Set(ok); err != nil {
			t.Errorf("Set(%q): %v", ok, err)
		}
	}
	if m["url"] != "https://x.test/a=b" || m["pr"] != "" {
		t.Errorf("meta = %v", m)
	}
	for _, bad := range []string{"target=again", "noequals", "=v", "Key=v", "9k=v", "k=a\x07b", "k=" + strings.Repeat("v", maxJobMetaValueBytes+1)} {
		if err := m.Set(bad); err == nil {
			t.Errorf("Set(%q) succeeded; want it refused", bad)
		}
	}
	if err := ValidateJobMeta(map[string]string{"Bad": "x"}); err == nil {
		t.Error("ValidateJobMeta accepted an uppercase key")
	}
	if err := ValidateJobAbout("two\nlines\tand a tab"); err != nil {
		t.Errorf("ValidateJobAbout: %v", err)
	}
	if err := ValidateJobAbout("bell\x07"); err == nil {
		t.Error("ValidateJobAbout accepted a control character")
	}
}

// cv_jobs and cv_job show what a job is for and who started it, and
// cv_jobs filters on its metadata and its parent job. The job page shows
// its about text (escaped), metadata and parent job.
func TestMCPAndThePageShowAJobsMetadata(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	work := t.TempDir()
	start := func(env []string, about string, meta map[string]string) *JobStatus {
		t.Helper()
		job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: work, Args: []string{"--", "true"}, Env: env,
			About: about, Meta: meta, Submission: NewSubmissionKey()})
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
	parent := start(append(os.Environ(), "CLAUDE_CODE_SESSION_ID=session-9"), "Release <b>v1</b>", map[string]string{"target": "T19"})
	child := start(append(os.Environ(), "CV_JOB_ID="+parent.ID), "", map[string]string{"target": "T20"})

	cs := mcpSession(t)
	var byMeta jobsOutput
	callTool(t, cs, "cv_jobs", map[string]any{"meta": map[string]string{"target": "T19"}}, &byMeta)
	if len(byMeta.Jobs) != 1 || byMeta.Jobs[0].ID != parent.ID {
		t.Fatalf("cv_jobs meta target=T19 = %+v, want job %s", byMeta.Jobs, parent.ID)
	}
	j := byMeta.Jobs[0]
	if j.About != "Release <b>v1</b>" || j.Origin == nil || j.Origin.ClaudeSession != "session-9" {
		t.Errorf("job = %+v (origin %+v), want its about and Claude session", j, j.Origin)
	}
	var byParent jobsOutput
	callTool(t, cs, "cv_jobs", map[string]any{"parent_job": parent.ID}, &byParent)
	if len(byParent.Jobs) != 1 || byParent.Jobs[0].ID != child.ID || byParent.Jobs[0].Meta["target"] != "T20" {
		t.Fatalf("cv_jobs parent_job %s = %+v, want job %s", parent.ID, byParent.Jobs, child.ID)
	}
	var one jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": parent.ID}, &one)
	if one.Job.About != "Release <b>v1</b>" || one.Job.Meta["target"] != "T19" {
		t.Errorf("cv_job %s = %+v, want its about and meta", parent.ID, one.Job)
	}

	srv := httptest.NewServer(NewJobPageHandler())
	t.Cleanup(srv.Close)
	page := func(id string) string {
		t.Helper()
		resp, err := http.Get(srv.URL + "/jobs/" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if p := page(parent.ID); !strings.Contains(p, "Release &lt;b&gt;v1&lt;/b&gt;") || !strings.Contains(p, "<dt>target</dt><dd>T19</dd>") {
		t.Errorf("job %s page lacks its about or meta:\n%s", parent.ID, p)
	} else if strings.Contains(p, "session-9") {
		t.Errorf("job %s page shows the agent session that started it; that stays with the MCP interface:\n%s", parent.ID, p)
	}
	if p := page(child.ID); !strings.Contains(p, `<a href="/jobs/`+parent.ID+`">job `+parent.ID+`</a>`) {
		t.Errorf("job %s page does not link its parent job %s:\n%s", child.ID, parent.ID, p)
	}
}
