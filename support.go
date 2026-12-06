// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// cv's support route: where a problem with cv is reported. On a machine
// that has cv's own checkout, a report is a target in its bullseye ledger,
// filed through bullseye's MCP server; that wakes cv's product owner.
// Anywhere, a report can be a public GitHub issue.

const (
	// cvRepo is cv's GitHub repository, as it appears in a remote URL.
	cvRepo = "marcelocantos/cv"
	// CVIssuesURL is where anyone can report a problem with cv.
	CVIssuesURL = "https://github.com/" + cvRepo + "/issues"

	supportFileName = "support.yaml"
	// supportLedgerEnv names cv's ledger checkout, ahead of support.yaml.
	supportLedgerEnv = "CV_SUPPORT_LEDGER"
	ledgerFile       = "bullseye.yaml"
)

// SupportLedger is cv's bullseye ledger on this machine, as resolved.
type SupportLedger struct {
	Found bool `json:"found"`
	// Cwd is the directory to pass as bullseye's cwd; Path is its ledger.
	Cwd        string `json:"cwd,omitempty"`
	Path       string `json:"path,omitempty"`
	ResolvedBy string `json:"resolved_by" jsonschema:"how the ledger was found: CV_SUPPORT_LEDGER, support.yaml, or the conventional checkout"`
	// Verified is true when the checkout's origin is cv's repository.
	Verified bool   `json:"verified" jsonschema:"true when the checkout's git origin is github.com/marcelocantos/cv"`
	Note     string `json:"note,omitempty"`
}

// ResolveSupportLedger finds cv's ledger: $CV_SUPPORT_LEDGER, else
// `ledger:` in support.yaml beside pools.yaml, else the conventional
// checkout ~/work/github.com/marcelocantos/cv. The first that names a
// directory is used; it is found when that directory has bullseye.yaml.
func ResolveSupportLedger() SupportLedger {
	dir, by := os.Getenv(supportLedgerEnv), supportLedgerEnv
	if dir == "" {
		if d, err := supportFileLedger(); err != nil {
			return SupportLedger{ResolvedBy: "support.yaml", Note: err.Error()}
		} else if d != "" {
			dir, by = d, "support.yaml"
		}
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return SupportLedger{ResolvedBy: "conventional checkout", Note: err.Error()}
		}
		dir, by = filepath.Join(home, "work", "github.com", "marcelocantos", "cv"), "conventional checkout"
	}
	if strings.HasSuffix(dir, ledgerFile) {
		dir = filepath.Dir(dir)
	}
	l := SupportLedger{Cwd: dir, Path: filepath.Join(dir, ledgerFile), ResolvedBy: by}
	if !fileExists(l.Path) {
		l.Note = "no " + ledgerFile + " at " + dir + "; report through GitHub Issues instead"
		l.Cwd, l.Path = "", ""
		return l
	}
	l.Found = true
	out, err := exec.Command("git", "-C", dir, "config", "--get", "remote.origin.url").Output()
	origin := strings.TrimSuffix(strings.TrimSpace(string(out)), ".git")
	l.Verified = err == nil && (strings.HasSuffix(origin, "/"+cvRepo) || strings.HasSuffix(origin, ":"+cvRepo))
	if !l.Verified {
		l.Note = "the ledger's checkout does not have github.com/" + cvRepo + " as its origin"
	}
	return l
}

// supportFileLedger reads `ledger: <dir>` from support.yaml. A missing
// file, or one without the key, gives "".
func supportFileLedger() (string, error) {
	pools, err := PoolsFile()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(pools), supportFileName)
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || strings.TrimSpace(key) != "ledger" {
			continue
		}
		dir := strings.Trim(strings.TrimSpace(value), `"'`)
		if strings.HasPrefix(dir, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(home, dir[2:])
		}
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("%s:%d: ledger must be an absolute path, got %q", path, n, dir)
		}
		return dir, nil
	}
	return "", sc.Err()
}

// supportOutput is what cv_support returns.
type supportOutput struct {
	Summary      string        `json:"summary"`
	Ledger       SupportLedger `json:"ledger"`
	FileReport   *reportHowTo  `json:"file_report,omitempty" jsonschema:"how to file a report in cv's ledger; absent when there is none on this machine"`
	Evidence     []string      `json:"evidence" jsonschema:"what a useful report carries"`
	GitHubIssues issuesHowTo   `json:"github_issues"`
}

type reportHowTo struct {
	Server    string         `json:"server" jsonschema:"the MCP server and tool to call"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments" jsonschema:"the call, with placeholders in angle brackets to fill in"`
	ID        string         `json:"id" jsonschema:"where the new report's id appears"`
	Rules     []string       `json:"rules"`
}

type issuesHowTo struct {
	URL      string `json:"url"`
	NewIssue string `json:"new_issue"`
	When     string `json:"when"`
}

// supportRoute describes how to report a problem with cv from here.
func supportRoute() supportOutput {
	l := ResolveSupportLedger()
	out := supportOutput{
		Ledger: l,
		Evidence: []string{
			"cv -version, and the OS and architecture",
			"what you ran (the command or cvfile rule), what you expected, and what happened instead",
			"job ids, and what cv_job returns for each (state, exit status, history, log tail)",
			"the smallest cvfile or command that reproduces it, if you have one",
			"your repo and T3 thread, so the product owner can reach you",
		},
		GitHubIssues: issuesHowTo{
			URL:      CVIssuesURL,
			NewIssue: CVIssuesURL + "/new",
			When:     "From any machine, or when this machine has no cv ledger. Public: leave out secrets, private paths and tokens.",
		},
	}
	if !l.Found {
		out.Summary = "This machine has no cv ledger (" + l.Note + "). Report a cv problem as a GitHub issue at " + CVIssuesURL + "."
		return out
	}
	out.Summary = "Report a cv problem by filing a target in cv's bullseye ledger at " + l.Path +
		" with bullseye's MCP tool bullseye_commit, as file_report shows. It wakes cv's product owner, who records what will happen to it. Or open a GitHub issue."
	out.FileReport = &reportHowTo{
		Server: "bullseye (the bullseye MCP server on this machine)",
		Tool:   "bullseye_commit",
		Arguments: map[string]any{
			"cwd":                     l.Cwd,
			"op":                      "track",
			"name":                    "<the state cv should be in, as an assertion: e.g. \"cv -wait returns when a job's lease lapses\">",
			"acceptance":              []string{"<how anyone can check that it is fixed>"},
			"context":                 "<the evidence: what you ran, what happened, job ids and cv_job output, cv -version>",
			"tags":                    []string{"report", "from:<your repo>"},
			"origin":                  "<your repo and T3 thread id>",
			"adopt_model_preferences": false,
			"adopt_command_checks":    false,
		},
		ID: "The result's header has a line `ids: T<n>`: that is the report's id. Do not guess it from the file.",
		Rules: []string{
			"Write the name as the desired state, not a task: \"X works when Y\", not \"fix X\".",
			"File one target per problem. First look for an existing one: bullseye_query with view list, filter active, and the same cwd.",
			"Do not change, achieve or defer other targets in this ledger. cv's product owner decides what happens to a report and records it there.",
			"The ledger is cv's source code repository; keep secrets and tokens out of it.",
		},
	}
	return out
}
