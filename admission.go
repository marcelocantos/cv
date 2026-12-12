// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// The implicit pool (🎯T37): a detached ad-hoc command that names no pool
// takes the pool named in admission.yaml, so background work cannot pile
// up without limit.

package cv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	admissionFileName = "admission.yaml"
	implicitPoolKey   = "implicit_pool"
)

// inheritedJobID is the CV_JOB_ID a detached job's supervisor inherited
// from whoever submitted it: the job that submitter ran in, or "". EnterJob
// records it before it overwrites the variable with the job's own id. It
// is the environment the submitter had when it ran `cv -d`, so it names the
// parent job whether or not that parent is still alive.
var inheritedJobID string

// AdmissionFile returns the machine-wide settings file next to pools.yaml.
// It is separate from pools.yaml because an older cv reads every key there
// as a pool.
func AdmissionFile() (string, error) {
	pools, err := PoolsFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(pools), admissionFileName), nil
}

// ImplicitAdhocPool returns the pool a detached ad-hoc command runs in:
// explicit when one was given, else the pool admission.yaml names
// (`implicit_pool: default`), else "". The setting applies only to the
// supervisor of a detached job that was not started from inside another
// job: a parent holding a slot while it waits for a child that asks for the
// same pool could wait for ever. The file is read on every call, so
// removing the line affects the next job with no restart.
func ImplicitAdhocPool(explicit string) (string, error) {
	if explicit != "" || currentJobID == "" || inheritedJobID != "" {
		return explicit, nil
	}
	path, err := AdmissionFile()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	pool := ""
	for n, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" || line == "---" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key != implicitPoolKey || !validPoolName(value) || pool != "" {
			return "", fmt.Errorf("%s:%d: want a single `%s: <pool>` line, got %q", path, n+1, implicitPoolKey, line)
		}
		pool = value
	}
	return pool, nil
}
