// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A job's record (job.json) is kept for as long as the job is listed, and
// what is kept is backed up. The environment a job was submitted from holds
// credentials: session tokens, passwords, connection strings. So the record
// keeps every variable that is not a secret, and only the names of the ones
// that are (Job.Withheld). Their values live in one file per job outside the
// registry, in the user's cache directory, which backups leave out, and only
// until the job ends: a job interrupted by a restart is resumed with them,
// and a job that has ended and is started again gets them from whoever
// resumes it, or is told in its log which ones it runs without.

// secretNameParts mark a variable as a secret wherever they appear in its
// name.
var secretNameParts = []string{
	"ACCOUNTKEY", "SHAREDACCESSKEY", "PASSWORD", "PASSWD", "PASSPHRASE", "SECRET", "TOKEN", "CREDENTIAL", "APIKEY",
}

// secretNameWords mark a variable as a secret when they are a whole word
// of its name (words are separated by anything that is not a letter or a
// digit): KEY in API_KEY, not in KEYBOARD_LAYOUT.
var secretNameWords = map[string]bool{
	"KEY": true, "KEYS": true, "PASS": true, "AUTH": true, "AUTHORIZATION": true,
	"OAUTH": true, "OAUTH2": true, "COOKIE": true, "COOKIES": true, "CSRF": true,
	"WEBHOOK": true, "DSN": true, "XSRF": true, "BEARER": true, "PRIVATE": true, "CREDS": true,
}

// plainEnvNames are variables whose names look like secrets and whose
// values are not: a socket path, ids cv itself reads back from the record
// (jobOriginFromEnv, deadlock.go), and cv's own process markers.
var plainEnvNames = map[string]bool{
	"SSH_AUTH_SOCK":          true,
	"T3CODE_THREAD_ID":       true,
	"CLAUDE_CODE_SESSION_ID": true,
	"CODEX_THREAD_ID":        true,
	JobIDEnv:                 true,
	jobTokenEnv:              true,
	submitGroupEnv:           true,
	heldLeasesEnv:            true,
	"CV_LEASE_TOKEN":         true,
}

// gitConfigKey: GIT_CONFIG_KEY_<n> names a git setting. Git refuses to run
// when GIT_CONFIG_COUNT counts one that is missing. Its value, in
// GIT_CONFIG_VALUE_<n>, is judged like any other.
var gitConfigKey = regexp.MustCompile(`^GIT_CONFIG_KEY_[0-9]+$`)

// secretValue matches a value that is a credential or carries one,
// whatever the variable is called: a URL with a password in it, a token
// with a well-known prefix, a private key, an Authorization header, or a
// secret-named assignment inside a longer value (MAKEFLAGS carries the
// variables given on make's command line; JAVA_TOOL_OPTIONS and connection
// strings carry -Dpassword=… and ?password=…).
var secretValue = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`https?://(hooks\.[^/\s]+/|[^/\s]+/([^/\s]+/)*webhooks?/)`,
	`(accountkey|sharedaccesskey)=[^\s;]`,
	`[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`,
	`\b(sk|pk|rk)-[a-z0-9_-]{16,}`,
	`\bgh[pousr]_[a-z0-9]{20,}`,
	`\bgithub_pat_[a-z0-9_]{20,}`,
	`\bglpat-[a-z0-9_-]{16,}`,
	`\bxox[abprs]-[a-z0-9-]{10,}`,
	`\b(AKIA|ASIA)[0-9A-Z]{16}\b`,
	`\bAIza[0-9a-z_-]{30,}`,
	`\beyJ[a-z0-9_-]{8,}\.eyJ[a-z0-9_-]{8,}`,
	`-----BEGIN [A-Z ]*PRIVATE KEY`,
	`\b(bearer|basic)\s+[a-z0-9._~+/=-]{8,}`,
	`\bauthorization\s*[:=]`,
	`[a-z0-9_.-]*(password|passwd|passphrase|secret|token|credential|api[_-]?key)[a-z0-9_.-]*=[^\s&;]`,
}, "|"))

// secretEnvEntry reports whether an environment entry ("NAME=value") is
// one whose value the job record must not keep.
func secretEnvEntry(kv string) bool {
	name, value, ok := strings.Cut(kv, "=")
	if !ok || value == "" || plainEnvNames[name] || gitConfigKey.MatchString(name) {
		return false
	}
	switch strings.ToLower(value) {
	case "0", "1", "true", "false", "yes", "no", "on", "off":
		return false // a switch named after what it switches
	}
	if option, ok := strings.CutPrefix(name, "--"); ok {
		switch strings.ToLower(option) {
		case "key":
			if len(value) <= 2 && strings.Trim(value, "0123456789") == "" {
				return false // a short numeric selector
			}
		case "max-tokens":
			if strings.Trim(value, "0123456789") == "" {
				return false // a numeric token budget
			}
		case "auth":
			if strings.EqualFold(value, "none") {
				return false
			}
		case "pass-through":
			if strings.EqualFold(value, "all") {
				return false
			}
		}
	}
	upper := strings.ToUpper(name)
	if upper == "SORT_KEY" {
		return secretValue.MatchString(value)
	}
	if strings.HasSuffix(upper, "_PWD") || upper == "FASTLANE_SESSION" || upper == "UNITY_SERIAL" {
		return true
	}
	for _, part := range secretNameParts {
		if strings.Contains(upper, part) {
			return true
		}
	}
	for _, word := range strings.FieldsFunc(upper, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		if secretNameWords[word] {
			return true
		}
	}
	return secretValue.MatchString(value)
}

// splitSecretEnv divides an environment into the entries a job record
// keeps and the ones it does not, each in the order given.
func splitSecretEnv(env []string) (kept, secret []string) {
	kept = make([]string, 0, len(env))
	for _, kv := range env {
		if secretEnvEntry(kv) {
			secret = append(secret, kv)
		} else {
			kept = append(kept, kv)
		}
	}
	return kept, secret
}

// SecretEnv returns the entries of env that a job record would withhold.
// A resume sends them to cvd, which uses the ones the job is missing.
func SecretEnv(env []string) []string {
	_, secret := splitSecretEnv(env)
	return secret
}

// envNames returns the variable names in the entries, with more, sorted
// and without repeats.
func envNames(entries []string, more ...string) []string {
	seen := map[string]bool{}
	for _, name := range more {
		seen[name] = true
	}
	for _, kv := range entries {
		name, _, _ := strings.Cut(kv, "=")
		seen[name] = true
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// jobSecretsHome is the directory of the files that hold withheld values,
// one per job: the user's cache directory (~/Library/Caches/cv/job-secrets,
// $XDG_CACHE_HOME/cv/job-secrets), which Time Machine and the usual backup
// rules leave out. An explicit CV_STATE_HOME or XDG_STATE_HOME holds them
// beside its jobs: whoever moved cv's state there keeps all of it there.
func jobSecretsHome() (string, error) {
	if d := jobStateOverride(); d != "" {
		return filepath.Join(d, "job-secrets"), nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locating the job secrets directory: %w", err)
	}
	return filepath.Join(cache, "cv", "job-secrets"), nil
}

// jobSecrets is the file of one job's withheld values.
type jobSecrets struct {
	// UID is Job.UID: values kept for another job that had this id are
	// not this job's.
	UID  string   `json:"uid"`
	Env  []string `json:"env"`
	Args []string `json:"args,omitempty"`
}

func jobSecretsPath(id string) (string, error) {
	if !validJobID(id) {
		return "", fmt.Errorf("invalid job id %q", id)
	}
	home, err := jobSecretsHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, id+".json"), nil
}

// writeJobSecrets keeps a job's withheld environment and arguments. With none, it keeps no
// file.
func writeJobSecrets(id, uid string, env, args []string) error {
	path, err := jobSecretsPath(id)
	if err != nil {
		return err
	}
	if len(env) == 0 && len(args) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeJSONFile(path, &jobSecrets{UID: uid, Env: env, Args: args})
}

// readJobSecrets returns the values kept for the job, or none.
func readJobSecrets(id, uid string) jobSecrets {
	path, err := jobSecretsPath(id)
	var s jobSecrets
	if err != nil || readJSONFile(path, &s) != nil || s.UID != uid {
		return jobSecrets{}
	}
	return s
}

// removeJobSecrets forgets a job's withheld values: the job has ended, or
// its record is gone.
func removeJobSecrets(id string) {
	if path, err := jobSecretsPath(id); err == nil {
		_ = os.Remove(path)
	}
}

// jobHasEnded reports whether a job in this state has ended: it will not be
// resumed on its own, so nothing needs its withheld values any more.
func jobHasEnded(st *JobStatus) bool {
	return st.unreadable == "" && (st.State == JobDone || st.State == JobFailed || st.State == JobCancelled)
}

// sweepJobSecrets forgets the values of jobs that have ended or whose
// records are gone: a job killed outright, or removed by hand, never said
// so itself. jobs is every job that could be read.
func sweepJobSecrets(ledger *Ledger, jobs []*JobStatus) {
	home, err := jobSecretsHome()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) == 0 {
		return
	}
	jobsHome, err := JobsHome()
	if err != nil {
		return
	}
	byID := make(map[string]*JobStatus, len(jobs))
	for _, st := range jobs {
		byID[st.ID] = st
	}
	for _, e := range entries {
		id, isJSON := strings.CutSuffix(e.Name(), ".json")
		if !isJSON || !validJobID(id) {
			continue
		}
		if st := byID[id]; st != nil {
			if jobHasEnded(st) {
				// A resumer may have supplied fresh secrets since the list
				// was read. Check again under the lock used for preparation.
				dir := filepath.Join(jobsHome, id)
				lock, err := lockRecord(dir)
				if err == nil {
					current, err := readJobStatusWithLedger(ledger, dir)
					if err == nil && jobHasEnded(current) {
						removeJobSecrets(id)
					}
					lock.Close()
				}
			}
			continue
		}
		// Not listed: gone, or a record that cannot be read yet (a job
		// being created). Only the first is forgotten.
		if _, err := os.Stat(filepath.Join(jobsHome, id)); errors.Is(err, os.ErrNotExist) {
			removeJobSecrets(id)
		}
	}
}

// withholdJobEnv takes the secrets out of the job's environment, leaving
// their names in job.Withheld, and returns them. The caller keeps them
// (writeJobSecrets) before it writes the record.
func withholdJobEnv(job *Job) (secret []string) {
	job.Env, secret = splitSecretEnv(job.Env)
	if len(secret) > 0 {
		job.Withheld = envNames(secret, job.Withheld...)
	}
	return secret
}

// jobLaunchEnv returns the environment one launch of the job runs in:
// what its record keeps and its withheld values. Values come from the
// record itself (one written before cv withheld any: they are moved out
// here, and the launch writes the record without them), from the job's
// secrets file, and for names still missing from offered, the environment
// of whoever asked for the launch. missing names the withheld variables
// nobody had a value for.
func jobLaunchEnv(job *Job, offered []string) (env, missing []string, err error) {
	values := map[string]string{}
	take := func(entries []string, onlyMissing bool) (took bool) {
		for _, kv := range entries {
			name, _, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			if _, have := values[name]; have && onlyMissing {
				continue
			}
			values[name] = kv
			took = true
		}
		return took
	}
	saved := readJobSecrets(job.ID, job.UID)
	take(saved.Env, false)
	scrubFields(job)
	if job.secretArgs == nil {
		job.secretArgs = saved.Args
	}
	if job.secretArgs == nil {
		for _, arg := range job.Args {
			if strings.HasSuffix(arg, "="+redacted) {
				return nil, nil, errors.New("secret arguments no longer available; submit the job again")
			}
		}
	}
	changed := take(withholdJobEnv(job), false)
	withheld := map[string]bool{}
	for _, name := range job.Withheld {
		withheld[name] = true
	}
	var fromOffer []string
	for _, kv := range offered {
		if name, _, ok := strings.Cut(kv, "="); ok && withheld[name] {
			fromOffer = append(fromOffer, kv)
		}
	}
	if take(fromOffer, true) {
		changed = true
	}
	secret := make([]string, 0, len(values))
	for _, name := range job.Withheld {
		if kv, ok := values[name]; ok {
			secret = append(secret, kv)
		} else {
			missing = append(missing, name)
		}
	}
	if changed || (len(job.secretArgs) > 0 && len(saved.Args) == 0) {
		if err := writeJobSecrets(job.ID, job.UID, secret, job.secretArgs); err != nil {
			return nil, nil, fmt.Errorf("keeping job %s's withheld environment: %w", job.ID, err)
		}
	}
	return append(append([]string{}, job.Env...), secret...), missing, nil
}

// RedactedJobs counts what RedactJobRecords did.
type RedactedJobs struct {
	Records int // records rewritten
	Values  int // secret values taken out of them
	Clean   int // records that held none
	Running int // records left alone because their jobs are running
	Kept    int // of Records, jobs that can still be resumed: their values moved to the secrets file
}

// RedactJobRecords cleans old records and literal copies in their logs.
// Check the state again under the same lock as resume. Never rewrite a
// live log or take a launch lease just to do maintenance.
func RedactJobRecords() (RedactedJobs, error) {
	var n RedactedJobs
	jobs, err := listJobs(false)
	if err != nil || len(jobs) == 0 {
		return n, err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return n, err
	}
	defer ledger.Close()
	for _, st := range jobs {
		if st.State == JobRunning {
			n.Running++
			continue
		}
		if !slices.ContainsFunc(st.Env, secretEnvEntry) && len(scrubFields(&st.Job)) == 0 {
			n.Clean++
			continue
		}
		if err := n.redact(ledger, st.ID); err != nil {
			return n, fmt.Errorf("job %s: %w", st.ID, err)
		}
	}
	return n, nil
}

func (n *RedactedJobs) redact(ledger *Ledger, id string) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	lock, err := lockRecord(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := readJobStatusWithLedger(ledger, dir)
	if err != nil {
		return err
	}
	if st.State == JobRunning {
		n.Running++
		return nil
	}
	path := filepath.Join(dir, "job.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, secret, err := redactJobRecord(data)
	if err != nil {
		return err
	}
	fields := scrubFields(&st.Job)
	if len(fields)+len(secret) == 0 {
		n.Clean++
		return nil
	}
	if len(fields) > 0 {
		out, err = replaceFields(out, st.Job)
		if err != nil {
			return err
		}
	}
	if (len(secret) > 0 || st.secretArgs != nil) && !jobHasEnded(st) {
		saved := readJobSecrets(id, st.UID)
		if st.secretArgs != nil {
			saved.Args = st.secretArgs
		}
		kept := append(saved.Env, secret...)
		if err := writeJobSecrets(id, st.UID, kept, saved.Args); err != nil {
			return err
		}
		n.Kept++
	}
	// The record is the only source of the literals. Scrub the log first
	// so a failed write can always be retried.
	count := len(fields) + len(secret)
	for _, kv := range secret {
		_, v, _ := strings.Cut(kv, "=")
		fields = append(fields, v)
	}
	if err := scrubLog(filepath.Join(dir, "log"), fields); err != nil {
		return err
	}
	if err := rewritePrivate(path, func(w io.Writer) error { _, err := w.Write(out); return err }); err != nil {
		return err
	}
	n.Records++
	n.Values += count
	return nil
}

const redacted = "<withheld>"

var assignment = regexp.MustCompile(`(?:--)?[A-Za-z_][A-Za-z0-9_.-]*=`)

// Treat the entire suffix as sensitive. An argv element can include
// whitespace, quotes and additional equals signs inside its value.
func scrubFields(job *Job) (values []string) {
	scrub := func(s string) string {
		for _, loc := range assignment.FindAllStringIndex(s, -1) {
			name := s[loc[0] : loc[1]-1]
			value := s[loc[1]:]
			if value != redacted && secretEnvEntry(name+"="+value) {
				values = append(values, value)
				return s[:loc[1]] + redacted
			}
		}
		return s
	}
	for i, arg := range job.Args {
		if clean := scrub(arg); clean != arg {
			if job.secretArgs == nil {
				job.secretArgs = slices.Clone(job.Args)
			}
			job.Args[i] = clean
		}
	}
	job.Label = scrub(job.Label)
	job.About = scrub(job.About)
	for k, v := range job.Meta {
		if v != redacted && secretEnvEntry(k+"="+v) {
			values = append(values, v)
			job.Meta[k] = redacted
		} else {
			job.Meta[k] = scrub(v)
		}
	}
	return values
}

// Keep unknown fields and the original formatting of unrelated values.
func replaceFields(data []byte, job Job) ([]byte, error) {
	replacements := map[string]any{"args": job.Args, "label": job.Label, "about": job.About, "meta": job.Meta}
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	last := 0
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		if v, ok := replacements[key.(string)]; ok {
			b, err := json.MarshalIndent(v, "  ", "  ")
			if err != nil {
				return nil, err
			}
			end := int(dec.InputOffset())
			out.Write(data[last : end-len(raw)])
			out.Write(b)
			last = end
		}
	}
	out.Write(data[last:])
	return out.Bytes(), nil
}

func rewritePrivate(path string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".redact-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = write(tmp)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Bound memory by the longest literal, even for a log with no newlines.
// Look ahead across buffer and line boundaries and prefer longer matches.
func scrubLog(path string, values []string) error {
	// Short literals can match ordinary words and numbers throughout the
	// log. The record still withholds them by name.
	const minLogLiteralRunes = 8
	values = slices.DeleteFunc(values, func(v string) bool {
		return utf8.RuneCountInString(strings.TrimSpace(v)) < minLogLiteralRunes
	})
	if len(values) == 0 {
		return nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	var starts [256][]string
	for _, v := range values {
		starts[v[0]] = append(starts[v[0]], v)
	}
	r := bufio.NewReaderSize(f, max(32768, len(values[0])))
	return rewritePrivate(path, func(dst io.Writer) error {
		w := bufio.NewWriter(dst)
		for {
			b, err := r.ReadByte()
			if err == io.EOF {
				return w.Flush()
			}
			if err != nil {
				return err
			}
			matched := false
			for _, v := range starts[b] {
				tail, err := r.Peek(len(v) - 1)
				if err != nil && err != io.EOF {
					return err
				}
				if string(tail) == v[1:] {
					if _, err := r.Discard(len(tail)); err != nil {
						return err
					}
					if _, err := w.WriteString(redacted); err != nil {
						return err
					}
					matched = true
					break
				}
			}
			if !matched {
				if err := w.WriteByte(b); err != nil {
					return err
				}
			}
		}
	})
}

// redactJobRecord returns a job record without the secret entries of its
// "env", their names added to "env_withheld", and the entries taken out.
// Every other byte of the record is as it was, including fields this cv
// does not know.
func redactJobRecord(data []byte) (out []byte, secret []string, err error) {
	type span struct{ start, end int }
	var envAt, withheldAt *span
	var env, withheld []string

	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, errors.New("job record is not a JSON object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := t.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, nil, err
		}
		end := int(dec.InputOffset())
		at := &span{end - len(raw), end}
		switch key {
		case "env":
			if err := json.Unmarshal(raw, &env); err != nil {
				return nil, nil, fmt.Errorf("env: %w", err)
			}
			envAt = at
		case "env_withheld":
			if err := json.Unmarshal(raw, &withheld); err != nil {
				return nil, nil, fmt.Errorf("env_withheld: %w", err)
			}
			withheldAt = at
		}
	}
	kept, secret := splitSecretEnv(env)
	if len(secret) == 0 || envAt == nil {
		return data, nil, nil
	}
	// As writeJSONFile lays a record out: two spaces a level.
	list := func(v []string) []byte {
		b, _ := json.MarshalIndent(v, "  ", "  ")
		return b
	}
	newEnv := list(kept)
	newWithheld := list(envNames(secret, withheld...))

	type edit struct {
		span
		text []byte
	}
	edits := []edit{{*envAt, newEnv}}
	if withheldAt != nil {
		edits = append(edits, edit{*withheldAt, newWithheld})
	} else {
		edits[0].text = append(append(newEnv, []byte(",\n  \"env_withheld\": ")...), newWithheld...)
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	out = append([]byte{}, data...)
	for _, e := range edits {
		out = append(out[:e.start:e.start], append(append([]byte{}, e.text...), out[e.end:]...)...)
	}
	// The result must read back as the same record, less the secrets.
	var check struct {
		Env      []string `json:"env"`
		Withheld []string `json:"env_withheld"`
	}
	if err := json.Unmarshal(out, &check); err != nil {
		return nil, nil, fmt.Errorf("redacted record does not parse: %w", err)
	}
	if len(check.Env) != len(kept) || len(SecretEnv(check.Env)) != 0 {
		return nil, nil, errors.New("redacted record still holds " + strconv.Itoa(len(SecretEnv(check.Env))) + " secret values")
	}
	return out, secret, nil
}
