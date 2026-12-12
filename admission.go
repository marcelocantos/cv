// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// The implicit pool (🎯T37): a detached ad-hoc command that names no pool
// takes the pool named in admission.yaml, so background work cannot pile
// up without limit.
//
// Replace admission.yaml atomically (write a new file and rename it over
// the old): a job reads it at any moment and must not see half a write. A
// job runs with the config home of the environment it was submitted from,
// so one submitted with a different HOME, XDG_CONFIG_HOME or CV_CONFIG_HOME
// reads a different file, and is unlimited if that has none.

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
	// implicitPoolValue is the only value the setting accepts. A half-written
	// file ("def") or another pool must not select an accidental pool.
	implicitPoolValue = "default"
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
// (`implicit_pool: default`, the only value accepted), else "". The setting applies only to the
// supervisor of a detached job that was not started from inside another
// job: a parent holding a slot while it waits for a child that asks for the
// same pool could wait for ever. The file is read on every call, so
// removing the line affects the next job with no restart.
func ImplicitAdhocPool(explicit string) (string, error) {
	if explicit != "" || currentJobID == "" || inheritedJobID != "" {
		return explicit, nil
	}
	return implicitPoolSetting()
}

// implicitPoolSetting reads admission.yaml: "default" when the setting is
// on, "" when it is off, and an error for a file it cannot make sense of.
func implicitPoolSetting() (string, error) {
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
		if !ok || key != implicitPoolKey || value != implicitPoolValue || pool != "" {
			return "", fmt.Errorf("%s:%d: want a single `%s: %s` line, got %q", path, n+1, implicitPoolKey, implicitPoolValue, line)
		}
		pool = value
	}
	return pool, nil
}

// ImplicitPoolOn reports whether the setting is on. Everything this feature
// adds beyond a job taking the pool (slot reuse, the possible-deadlock
// diagnostic) is active only while it is.
func ImplicitPoolOn() bool {
	pool, err := implicitPoolSetting()
	return err == nil && pool == implicitPoolValue
}

// implicitMarker, in a job's directory, says the job was put in the default
// pool by the setting rather than by -pool.
const implicitMarker = "implicit_pool"

// MarkImplicitPool records that this detached job took its pool from the
// setting.
func MarkImplicitPool() {
	if id := CurrentJobID(); id != "" {
		if dir, err := jobDir(id); err == nil {
			_ = os.WriteFile(filepath.Join(dir, implicitMarker), nil, 0o600)
		}
	}
}

func jobIsImplicit(id string) bool {
	dir, err := jobDir(id)
	return err == nil && fileExists(filepath.Join(dir, implicitMarker))
}

// PoolWaitNotice says, for a caller that is waiting for job id, that a job
// this feature put in the default pool is queued for a slot, so a caller whose own timeout is shorter
// than the queue knows the job is alive and will not resubmit it. It is ""
// while the job is not waiting for a pool.
func PoolWaitNotice(l *Ledger, id string) string {
	if !jobIsImplicit(id) {
		return "" // only a job this feature put in a pool; explicit pools print what they always did
	}
	leases, err := l.JobLeases()
	if err != nil {
		return ""
	}
	for _, lease := range leases[id] {
		if lease.State != leaseWaiting {
			continue
		}
		sizes, err := LoadPoolSizes()
		if err != nil {
			return ""
		}
		snaps, err := l.PoolSnapshots(sizes)
		if err != nil {
			return ""
		}
		for _, p := range snaps {
			if p.Name == lease.Pool {
				return fmt.Sprintf("cv: job %s is waiting for a slot in pool %s (%d of %d in use); cv -wait %s to keep waiting",
					id, p.Name, len(p.Holders), p.Size, id)
			}
		}
	}
	return ""
}
