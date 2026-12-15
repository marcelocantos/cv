// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A baseline loosens only with a logged reason, in a commit or in the
// working copy; it tightens freely.
func TestTheBaselineRatchets(t *testing.T) {
	dir := t.TempDir()
	cvfile := filepath.Join(dir, "cvfile")
	m := machineClass()
	v1 := `{"rules": {"gate": {"floor": "30s", "reason": "replays 3 fixtures", "typical": {"time": "2m", "machine": "` + m + `"}}}}`
	gitRepo(t, dir, map[string]string{"cvfile": "!gate:\n    x\n", "cvfile.baseline.json": v1})
	commit := func(body, msg string) {
		writeFile(t, cvfile+BaselineSuffix, body)
		gitIn(t, dir, "commit", "-qam", msg)
	}
	check := func(want ...string) {
		t.Helper()
		found, err := CheckBaseline(cvfile)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != len(want) {
			t.Fatalf("found %q; want %d finding(s) %q", found, len(want), want)
		}
		for i, w := range want {
			if !strings.Contains(found[i], w) {
				t.Fatalf("finding %q lacks %q", found[i], w)
			}
		}
	}
	check()

	commit(`{"rules": {"gate": {"floor": "20s", "reason": "replays 3 fixtures, cached", "typical": {"time": "1m", "machine": "`+m+`"}}}}`, "tighter")
	check()

	writeFile(t, cvfile+BaselineSuffix, `{"rules":{"gate":{"floor":"5m","reason":"it always takes this long","typical":{"time":"1m","machine":"`+m+`"}}}}`)
	check(`working copy: rule "gate": floor "20s" → "5m" without a matching change`)

	commit(`{"rules": {"gate": {"floor": "5m", "reason": "TLC liveness added", "typical": {"time": "6m", "machine": "`+m+`"},
		"changes": [
			{"at":"2026-12-16","field":"floor","from":"20s","to":"5m","reason":"TLC liveness added"},
			{"at":"2026-12-16","field":"typical","from":"1m on `+m+`","to":"6m on `+m+`","reason":"TLC liveness added"}
		]}}}`, "slower, with a reason")
	check()

	writeFile(t, cvfile+BaselineSuffix, `{"rules": {}}`)
	check("working copy: rule \"gate\" was removed")
}

func TestBaselineChecksPendingHistoryAndAmendments(t *testing.T) {
	const initial = `{"rules":{"gate":{"floor":"30s","reason":"three fixtures"}}}`
	const raised = `{"rules":{"gate":{"floor":"5m","reason":"usual time"}}}`
	for _, scenario := range []string{"earlier commit", "amended introduction", "attested tree after reflog expiry"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cvfile := filepath.Join(dir, "cvfile")
			gitRepo(t, dir, map[string]string{"cvfile": "!gate:\n    true\n", "cvfile.baseline.json": initial})
			tree := gitIn(t, dir, "rev-parse", "HEAD^{tree}")
			writeFile(t, cvfile+BaselineSuffix, raised)
			switch scenario {
			case "earlier commit":
				gitIn(t, dir, "commit", "-qam", "unexplained raise")
			case "amended introduction", "attested tree after reflog expiry":
				gitIn(t, dir, "commit", "-qa", "--amend", "--no-edit")
			}
			if scenario == "attested tree after reflog expiry" {
				writeFile(t, filepath.Join(dir, ".git", "gate-attestation"), "tree="+tree+"\ndirty=0\n")
				gitIn(t, dir, "reflog", "expire", "--expire=all", "--all")
			}
			gitIn(t, dir, "commit", "-qm", "unrelated follow-up", "--allow-empty")
			found, err := CheckBaseline(cvfile)
			if err != nil || len(found) != 1 || !strings.Contains(found[0], `floor "30s" → "5m"`) {
				t.Fatalf("checks for %s: %q, %v", scenario, found, err)
			}
		})
	}
}

func TestRewrittenAttestationAcceptsExactStepwiseChanges(t *testing.T) {
	for _, scenario := range []string{"amend then commit", "two amends"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cvfile := filepath.Join(dir, "cvfile")
			gitRepo(t, dir, map[string]string{
				"cvfile":               "!gate:\n    true\n",
				"cvfile.baseline.json": `{"rules":{"gate":{"floor":"30s","reason":"three fixtures"}}}`,
			})
			tree := gitIn(t, dir, "rev-parse", "HEAD^{tree}")
			writeFile(t, filepath.Join(dir, ".git", "gate-attestation"), "tree="+tree+"\ndirty=0\n")
			b, err := LoadBaseline(cvfile)
			if err != nil {
				t.Fatal(err)
			}
			r := b.rule("gate")
			for i, floor := range []string{"1m", "5m"} {
				r.Changes = append(r.Changes, BaselineChange{Field: "floor", From: r.Floor, To: floor, Reason: "more fixtures"})
				r.Floor = floor
				if err := writeBaseline(cvfile+BaselineSuffix, b); err != nil {
					t.Fatal(err)
				}
				if i == 0 || scenario == "two amends" {
					gitIn(t, dir, "commit", "-qa", "--amend", "--no-edit")
				} else {
					gitIn(t, dir, "commit", "-qam", "second reviewed step")
				}
			}
			found, err := CheckBaseline(cvfile)
			if err != nil || len(found) != 0 {
				t.Fatalf("rejected exact stepwise logs after rewriting the attested tree: %q, %v", found, err)
			}
		})
	}
}

func TestBaselineRejectsChangesWithoutCommittedSnapshots(t *testing.T) {
	for _, scenario := range []string{
		"word hop", "fictional second amend", "raise then revert on paper",
		"attested root rewrite", "rule removal", "unattested ref rewrite",
	} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cvfile := filepath.Join(dir, "cvfile")
			gitRepo(t, dir, map[string]string{
				"cvfile":               "!gate:\n    true\n",
				"cvfile.baseline.json": `{"rules":{"gate":{"floor":"30s","reason":"three fixtures"}}}`,
			})
			b, err := LoadBaseline(cvfile)
			if err != nil {
				t.Fatal(err)
			}
			r := b.rule("gate")
			change := func(field, from, to string) BaselineChange {
				return BaselineChange{Field: field, From: from, To: to, Reason: "reviewed the claim"}
			}
			write := func() {
				t.Helper()
				if err := writeBaseline(cvfile+BaselineSuffix, b); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "attested root rewrite" {
				tree := gitIn(t, dir, "rev-parse", "HEAD^{tree}")
				writeFile(t, filepath.Join(dir, ".git", "gate-attestation"), "tree="+tree+"\ndirty=0\n")
			}
			r.Floor = "5m"
			switch scenario {
			case "word hop", "attested root rewrite":
				r.Changes = []BaselineChange{change("floor", "30s", "nope"), change("floor", "nope", "5m")}
			case "fictional second amend":
				r.Floor, r.Changes = "1m", []BaselineChange{change("floor", "30s", "1m")}
				write()
				gitIn(t, dir, "commit", "-qa", "--amend", "--no-edit")
				r.Floor = "10m"
				r.Changes = append(r.Changes, change("floor", "1m", "2m"), change("floor", "2m", "10m"))
			case "raise then revert on paper":
				r.Changes = []BaselineChange{change("floor", "30s", "10m"), change("floor", "10m", "5m")}
			case "rule removal":
				r.Floor = "30s"
				prior, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				delete(b.Rules, "gate")
				b.Changes = []BaselineChange{change("rule:gate", string(prior), "nope"), change("rule:gate", "nope", "none")}
			}
			write()
			switch scenario {
			case "attested root rewrite", "unattested ref rewrite":
				gitIn(t, dir, "add", "cvfile.baseline.json")
				tree := gitIn(t, dir, "write-tree")
				replacement := gitIn(t, dir, "commit-tree", tree, "-m", "replace the introducing commit")
				gitIn(t, dir, "update-ref", "HEAD", replacement)
				if scenario == "attested root rewrite" {
					gitIn(t, dir, "reflog", "expire", "--expire=all", "--all")
				}
			default:
				gitIn(t, dir, "commit", "-qa", "--amend", "--no-edit")
			}
			found, err := CheckBaseline(cvfile)
			want := "without a matching change"
			if scenario == "rule removal" {
				want = "was removed"
			}
			if err != nil || len(found) != 1 || !strings.Contains(found[0], want) {
				t.Fatalf("want one undocumented transition, got %q, %v", found, err)
			}
		})
	}
}

func TestBaselineGitFailureIsAnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cvfile.baseline.json")
	gitRepo(t, dir, map[string]string{"cvfile": "!gate:\n    true\n"})
	if b, err := baselineAt(path, "HEAD"); b != nil || err != nil {
		t.Fatalf("absent file: %v, %v", b, err)
	}
	if _, err := baselineAt(path, "no-such-revision"); err == nil {
		t.Fatal("a failed Git lookup passed as an absent baseline")
	}
	writeFile(t, filepath.Join(dir, ".git", "gate-attestation"), "tree=no-such-tree\ndirty=0\n")
	if _, err := CheckBaseline(filepath.Join(dir, "cvfile")); err == nil {
		t.Fatal("the checker accepted an unreadable attested tree")
	}
	parent := t.TempDir()
	gitIn(t, parent, "clone", "--depth=1", "--no-local", dir, "shallow")
	shallow := filepath.Join(parent, "shallow")
	if found, err := CheckBaseline(filepath.Join(shallow, "cvfile")); err != nil || len(found) != 0 {
		t.Fatalf("shallow checkout with its upstream present: %q, %v", found, err)
	}
	gitIn(t, shallow, "checkout", "--detach")
	if _, err := CheckBaseline(filepath.Join(shallow, "cvfile")); err == nil || !strings.Contains(err.Error(), "shallow checkout") {
		t.Fatalf("shallow checkout without a known predecessor: %v", err)
	}
}

func TestBaselineRejectsMachineRewritesAndVolumeChanges(t *testing.T) {
	old := &Baseline{Rules: map[string]*BaselineRule{
		"gate": {
			Best:    &Timing{Time: "15s", Machine: "here", Volume: 100},
			Typical: &Timing{Time: "30s", Machine: "here", Volume: 100},
			Volume:  &VolumeSpec{Measure: "test", Command: "echo 100"},
		},
	}}
	for _, tc := range []struct {
		name   string
		edit   func(*BaselineRule)
		change BaselineChange
	}{
		{"best machine", func(r *BaselineRule) { r.Best.Machine = "other" }, BaselineChange{Field: "best", From: "15s on here", To: "15s on other"}},
		{"typical machine and time", func(r *BaselineRule) { r.Typical.Machine, r.Typical.Time = "other", "2h" }, BaselineChange{Field: "typical", From: "30s on here", To: "2h on other"}},
		{"volume command", func(r *BaselineRule) { r.Volume.Command = "echo 100000" }, BaselineChange{Field: "volume.command", From: "echo 100", To: "echo 100000"}},
		{"volume measure", func(r *BaselineRule) { r.Volume.Measure = "suite" }, BaselineChange{Field: "volume.measure", From: "test", To: "suite"}},
		{"typical volume", func(r *BaselineRule) { r.Typical.Volume = 1 }, BaselineChange{Field: "typical.volume", From: "100", To: "1"}},
		{"best volume", func(r *BaselineRule) { r.Best.Volume = 0 }, BaselineChange{Field: "best.volume", From: "100", To: "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			cur, err := ParseBaseline(data)
			if err != nil {
				t.Fatal(err)
			}
			r := cur.rule("gate")
			tc.edit(r)
			if found := loosenings(old, cur); len(found) != 1 || !strings.Contains(found[0], tc.change.Field) {
				t.Fatalf("undocumented change: %q", found)
			}
			change := tc.change
			change.Reason = "comparable measurements were reviewed"
			r.Changes = []BaselineChange{change}
			if found := loosenings(old, cur); len(found) != 0 {
				t.Fatalf("documented change: %q", found)
			}
		})
	}
}

func TestBaselineRequiresExactNewChangeAndKeepsTheAuditLog(t *testing.T) {
	first := BaselineChange{Field: "floor", From: "10s", To: "20s", Reason: "another fixture"}
	old := &Baseline{Rules: map[string]*BaselineRule{"job": {Floor: "20s", Reason: "fixtures", Changes: []BaselineChange{first}}}}
	rule := &BaselineRule{Floor: "30s", Reason: "fixtures", Changes: []BaselineChange{first}}
	cur := &Baseline{Rules: map[string]*BaselineRule{"job": rule}}
	for _, wrong := range []BaselineChange{
		{Field: "floor", From: "10s", To: "30s", Reason: "wrong predecessor"},
		{Field: "floor", From: "20s", To: "60s", Reason: "wrong successor"},
		first,
	} {
		rule.Changes = []BaselineChange{first, wrong}
		if found := loosenings(old, cur); len(found) != 1 || !strings.Contains(found[0], "without a matching change") {
			t.Fatalf("accepted mismatched or reused entry %+v: %q", wrong, found)
		}
	}
	exact := BaselineChange{Field: "floor", From: "20s", To: "30s", Reason: "new measurements"}
	rule.Changes = []BaselineChange{first, exact}
	if found := loosenings(old, cur); len(found) != 0 {
		t.Fatalf("rejected exact entry: %q", found)
	}
	rule.Changes[0].Reason = "rewritten history"
	if found := loosenings(old, cur); len(found) == 0 || !strings.Contains(found[0], "kept intact") {
		t.Fatalf("rewriting the previous log passed: %q", found)
	}
}

func TestBaselineRequiresARecordToRemoveAnyRule(t *testing.T) {
	prior := &BaselineRule{Best: &Timing{Time: "15s", Machine: "here"}}
	old := &Baseline{Rules: map[string]*BaselineRule{"best-only": prior}}
	cur := &Baseline{}
	if found := loosenings(old, cur); len(found) != 1 || !strings.Contains(found[0], "was removed") {
		t.Fatalf("removed best-only rule: %q", found)
	}
	data, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	cur.Changes = []BaselineChange{{Field: "rule:best-only", From: string(data), To: "none", Reason: "rule retired"}}
	if found := loosenings(old, cur); len(found) != 0 {
		t.Fatalf("documented removal: %q", found)
	}
}

// fakeRun records a finished detached job of `cv rule` in dir, as cv's
// history reads it.
func fakeRun(t *testing.T, home string, id int, dir, rule string, start time.Time, took time.Duration, exit int) {
	t.Helper()
	jd := filepath.Join(home, strconv.Itoa(id))
	if err := os.MkdirAll(jd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(jd, "job.json"), &Job{ID: strconv.Itoa(id), Dir: dir, Args: []string{rule}, Created: start, Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(jd, "result"), &jobResult{ExitCode: exit, Finished: start.Add(took)}); err != nil {
		t.Fatal(err)
	}
}

// cv -baseline writes the machine's measurements: faster goes in, slower
// is held back without a reason and logged with one.
func TestUpdateBaselineTightensFreelyAndLoosensWithAReason(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	t.Setenv("CV_CONFIG_HOME", t.TempDir())
	home := filepath.Join(state, "jobs")
	dir := t.TempDir()
	cvfile := filepath.Join(dir, "cvfile")
	writeFile(t, cvfile, "!test:\n    x\n")
	writeFile(t, cvfile+BaselineSuffix, `{"rules": {"test": {"floor": "10s", "reason": "412 unit tests, no network", "volume": {"measure": "test", "command": "echo 412 tests"}}}}`)
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.Local)
	update := func(reason string) string {
		var out bytes.Buffer
		if err := UpdateBaseline(&BaselineUpdateArgs{CVFile: cvfile, Reason: reason, Now: now, Out: &out}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	id := 1
	runs := func(took ...time.Duration) {
		for _, d := range took {
			fakeRun(t, home, id, dir, "test", now.Add(-time.Duration(100-id)*time.Hour), d, 0)
			id++
		}
	}

	runs(20*time.Second, 15*time.Second, 18*time.Second)
	if out := update(""); !strings.Contains(out, "best 15s") || !strings.Contains(out, "typical 18s over 3 runs") {
		t.Fatalf("first update:\n%s", out)
	}
	b, _ := LoadBaseline(cvfile)
	if r := b.Rules["test"]; r.Typical.Volume != 412 || r.Typical.Machine != machineClass() || r.Best.Time != "15s" || r.Best.Volume != 0 || r.Floor != "10s" {
		t.Fatalf("baseline after the first update: %+v %+v", r.Typical, r.Best)
	}

	runs(12*time.Second, 12*time.Second, 13*time.Second)
	if out := update(""); !strings.Contains(out, "best 15s → 12s") || !strings.Contains(out, "typical 18s → 13s") {
		t.Fatalf("faster runs went in without a reason? update said:\n%s", out)
	}

	runs(5*time.Minute, 5*time.Minute, 5*time.Minute, 5*time.Minute, 5*time.Minute)
	if out := update(""); !strings.Contains(out, "typical held back: 13s → 5m needs a reason") {
		t.Fatalf("a slower typical went in with no reason:\n%s", out)
	}
	if b, _ := LoadBaseline(cvfile); b.Rules["test"].Typical.Time != "13s" {
		t.Fatalf("typical is %s; want it held at 13s", b.Rules["test"].Typical.Time)
	}
	if out := update("moved the integration tests in"); !strings.Contains(out, "logged with your reason") {
		t.Fatalf("with a reason:\n%s", out)
	}
	b, _ = LoadBaseline(cvfile)
	if r := b.Rules["test"]; r.Typical.Time != "5m" || len(r.Changes) != 1 || r.Changes[0].Reason != "moved the integration tests in" || r.Changes[0].Field != "typical" {
		t.Fatalf("baseline after accepting the slower time: %+v, changes %+v", r.Typical, r.Changes)
	}
}

func TestDriftUsesBestWhenTypicalIsMissingAndSeesShortRules(t *testing.T) {
	cfg := defaultImpatienceConfig()
	timing := &Timing{Time: "15s", Machine: machineClass()}
	for _, tc := range []struct {
		ref  string
		rule BaselineRule
		time time.Duration
	}{
		{"best", BaselineRule{Best: timing}, 90 * time.Second},
		{"typical", BaselineRule{Typical: timing}, 40 * time.Second},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			var runs []*pastRun
			for i := 0; i < cfg.TrendRuns; i++ {
				start := time.Unix(int64(i), 0)
				runs = append(runs, &pastRun{ended: true, attempts: 1, created: start, finished: start.Add(tc.time)})
			}
			d := driftFrom(cfg, &tc.rule, "cvfile.baseline.json", runs, 0)
			if d == nil || !d.totalUp || d.reference != tc.ref {
				t.Fatalf("%s baseline missed the slowdown: %+v", tc.ref, d)
			}
		})
	}
}

// Time per unit catches code that got slower; total time catches the cost
// to progress, which more units do not excuse.
func TestDriftTellsUnitCostFromTotalTime(t *testing.T) {
	cfg := defaultImpatienceConfig()
	m := machineClass()
	base := &BaselineRule{Volume: &VolumeSpec{Measure: "test", Command: "x"}, Typical: &Timing{Time: "15s", Volume: 100, Machine: m, Commit: "abc1234", At: "2026-11-01"}, Best: &Timing{Time: "12s"}}
	w := &jobWatch{id: "9", job: Job{Dir: "/repo", Args: []string{"test"}}, cfg: cfg}
	recent := func(took time.Duration, volume int64) []*pastRun {
		var runs []*pastRun
		for i := 0; i < 5; i++ {
			runs = append(runs, &pastRun{ended: true, attempts: 1, created: time.Unix(0, 0), finished: time.Unix(0, 0).Add(took), record: &JobImpatience{Volume: volume}})
		}
		return runs
	}

	slower := driftFrom(cfg, base, "cvfile.baseline.json", recent(5*time.Minute, 100), 0)
	if slower == nil || !slower.unitUp {
		t.Fatalf("same tests, 20× the time: %+v", slower)
	}
	if text := w.baselineText(slower); !strings.Contains(text, "Time per unit of work rose from 150ms to 3.0s per test") || !strings.Contains(text, "typical 15s at abc1234 on 2026-11-01; best 12s") {
		t.Fatalf("unit text:\n%s", text)
	}

	grown := driftFrom(cfg, base, "cvfile.baseline.json", recent(5*time.Minute, 2000), 0)
	if grown == nil || grown.unitUp || !grown.totalUp || !grown.volumeUp {
		t.Fatalf("20× the tests, 20× the time: %+v", grown)
	}
	text := w.baselineText(grown)
	for _, want := range []string{"Time per test is flat", "the volume grew from 100 to 2000", "More tests do not excuse more time", "Do the new tests earn their time?", "slower tier", "cv -baseline -reason"} {
		if !strings.Contains(text, want) {
			t.Errorf("volume text lacks %q:\n%s", want, text)
		}
	}

	if d := driftFrom(cfg, base, "cvfile.baseline.json", recent(16*time.Second, 100), 0); d != nil {
		t.Fatalf("a run near its baseline drifted: %+v", d)
	}
	other := *base
	other.Typical = &Timing{Time: "15s", Volume: 100, Machine: "plan9/mips, 1 cores"}
	if d := driftFrom(cfg, &other, "cvfile.baseline.json", recent(5*time.Minute, 100), 0); d != nil {
		t.Fatalf("a baseline from another kind of machine was compared: %+v", d)
	}
}
