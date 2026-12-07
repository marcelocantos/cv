// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A job's metadata says what it is for and who started it, so another
// agent or tool asking cv what is going on gets an answer (🎯T19). The
// submitter supplies the description (-about) and key/value pairs
// (-meta); cv records the origin itself, from the environment the job was
// submitted from.
//
// All of it is the submitter's own text. Readers show it as data, never
// as instructions.

const (
	maxJobAboutBytes     = 4096
	maxJobMetaEntries    = 32
	maxJobMetaValueBytes = 1024
)

var jobMetaKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// JobOrigin is who started a job: the agent session or job it was
// submitted from. Each field is read from one environment variable that
// the session's harness, or cv, sets.
type JobOrigin struct {
	T3Thread      string `json:"t3_thread,omitempty"`      // T3CODE_THREAD_ID
	ClaudeSession string `json:"claude_session,omitempty"` // CLAUDE_CODE_SESSION_ID
	CodexThread   string `json:"codex_thread,omitempty"`   // CODEX_THREAD_ID
	ParentJob     string `json:"parent_job,omitempty"`     // the cv job the submitter ran in
}

// jobOriginFromEnv reads a job's origin from the environment it was
// submitted from. It returns nil when none of the variables is set.
func jobOriginFromEnv(env []string) *JobOrigin {
	o := &JobOrigin{
		T3Thread:      envValue(env, "T3CODE_THREAD_ID"),
		ClaudeSession: envValue(env, "CLAUDE_CODE_SESSION_ID"),
		CodexThread:   envValue(env, "CODEX_THREAD_ID"),
	}
	// Every recipe of a job runs with the job's id.
	if id := envValue(env, JobIDEnv); validJobID(id) {
		o.ParentJob = id
	}
	if *o == (JobOrigin{}) {
		return nil
	}
	return o
}

func validJobID(id string) bool {
	if id == "" || len(id) > 19 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ValidateJobAbout checks a job's -about text: at most 4 KiB of UTF-8,
// with no control characters but newlines and tabs.
func ValidateJobAbout(about string) error {
	if len(about) > maxJobAboutBytes {
		return fmt.Errorf("-about is %d bytes; at most %d", len(about), maxJobAboutBytes)
	}
	if !utf8.ValidString(about) {
		return fmt.Errorf("-about is not UTF-8")
	}
	for _, r := range about {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return fmt.Errorf("-about holds control character %U", r)
		}
	}
	return nil
}

// JobMeta is a job's -meta pairs. As a flag.Value it collects repeated
// -meta KEY=VALUE flags and refuses a malformed or repeated key.
type JobMeta map[string]string

func (m *JobMeta) String() string {
	if m == nil {
		return ""
	}
	var parts []string
	for k, v := range *m {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, " ")
}

func (m *JobMeta) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return fmt.Errorf("want KEY=VALUE, got %q", s)
	}
	if err := validateJobMetaPair(k, v); err != nil {
		return err
	}
	if *m == nil {
		*m = JobMeta{}
	}
	if _, dup := (*m)[k]; dup {
		return fmt.Errorf("key %q given twice", k)
	}
	if len(*m) >= maxJobMetaEntries {
		return fmt.Errorf("at most %d keys", maxJobMetaEntries)
	}
	(*m)[k] = v
	return nil
}

// ValidateJobMeta checks pairs that did not come through Set, such as a
// start request to cvd.
func ValidateJobMeta(m map[string]string) error {
	if len(m) > maxJobMetaEntries {
		return fmt.Errorf("-meta has %d keys; at most %d", len(m), maxJobMetaEntries)
	}
	for k, v := range m {
		if err := validateJobMetaPair(k, v); err != nil {
			return fmt.Errorf("-meta: %w", err)
		}
	}
	return nil
}

func validateJobMetaPair(k, v string) error {
	if !jobMetaKeyRE.MatchString(k) {
		return fmt.Errorf("key %q: a key is a lowercase letter, then up to 63 of a-z, 0-9, '_', '.' and '-'", k)
	}
	if len(v) > maxJobMetaValueBytes {
		return fmt.Errorf("key %q: the value is %d bytes; at most %d", k, len(v), maxJobMetaValueBytes)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("key %q: the value is not UTF-8", k)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("key %q: the value holds control character %U", k, r)
		}
	}
	return nil
}

// MatchesMeta reports whether the job's metadata holds every pair in want.
func (j *Job) MatchesMeta(want map[string]string) bool {
	for k, v := range want {
		if got, ok := j.Meta[k]; !ok || got != v {
			return false
		}
	}
	return true
}
