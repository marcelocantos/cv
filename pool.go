// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Pools: a limit on how many recipes use a shared resource at once, held
// across every cv process on the machine.
//
// `-j` bounds one cv process. A device lab, a licence seat or a database
// is shared by all of them, so a rule names the resource with
// `[pool: <name>]` and cv takes one of the pool's slots before running the
// recipe. A slot is a lease in the machine's ledger (ledger.go): the cv
// process holding it renews it while the recipe runs, and a process that
// dies stops being counted when its lease runs out. As with detached jobs,
// there is no daemon keeping count.

package cv

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// A pool that the machine's pools file does not mention is exclusive.
	// A cvfile can then name a resource without every machine it runs on
	// being configured first, and the unconfigured case errs towards safety.
	defaultPoolSize = 1

	// How often a recipe waiting for a slot looks again, give or take
	// scheduleJitter.
	poolPollInterval = 200 * time.Millisecond

	poolsFileName = "pools.yaml"
)

const poolBackoffCap = 2 * time.Second

func nextPoolBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > poolBackoffCap {
		return poolBackoffCap
	}
	return d
}

var poolNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// validPoolName reports whether name can be a pool. The name becomes a
// path component for anything that keys state by pool, so it must not be
// able to name another directory.
func validPoolName(name string) bool {
	return poolNameRE.MatchString(name)
}

// PoolsFile returns the machine-wide file of pool sizes:
// $CV_CONFIG_HOME/pools.yaml, else $XDG_CONFIG_HOME/cv/pools.yaml, else
// ~/.config/cv/pools.yaml.
func PoolsFile() (string, error) {
	if d := os.Getenv("CV_CONFIG_HOME"); d != "" {
		return filepath.Join(d, poolsFileName), nil
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "cv", poolsFileName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating pools file: %w", err)
	}
	return filepath.Join(home, ".config", "cv", poolsFileName), nil
}

// LoadPoolSizes reads the pools file. A missing file is an empty map. The
// file is a flat YAML mapping of pool name to size, one per line:
//
//	lab: 1      # physical devices
//	unity: 2
//
// Nothing else YAML allows is accepted; a line that is not `name: size`
// is an error rather than a silently ignored limit.
func LoadPoolSizes() (map[string]int, error) {
	path, err := PoolsFile()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return map[string]int{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sizes := map[string]int{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" || line == "---" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		size, convErr := strconv.Atoi(strings.TrimSpace(value))
		if !ok || !validPoolName(name) || convErr != nil || size < 1 {
			return nil, fmt.Errorf("%s:%d: want `name: size` with size at least 1, got %q", path, n, sc.Text())
		}
		if _, dup := sizes[name]; dup {
			return nil, fmt.Errorf("%s:%d: pool %q is listed twice", path, n, name)
		}
		sizes[name] = size
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return sizes, nil
}
