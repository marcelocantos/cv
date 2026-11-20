// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Pools: a limit on how many recipes use a shared resource at once, held
// across every cv process on the machine.
//
// `-j` bounds one cv process. A device lab, a licence seat or a database
// is shared by all of them, so a rule names the resource with
// `[pool: <name>]` and cv takes one of the pool's slots before running the
// recipe. A slot is a file under PoolsHome, and holding it is holding a
// file lock on it, so a slot is released when its recipe ends or when the
// cv process holding it dies, however it dies. As with detached jobs,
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

	// How often a recipe waiting for a slot looks again.
	poolPollInterval = 200 * time.Millisecond

	poolsFileName = "pools.yaml"
)

var poolNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// validPoolName reports whether name can be a pool. The name becomes a
// directory name, so it must not be able to leave PoolsHome.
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

// PoolsHome returns the directory holding one subdirectory of slot files
// per pool. It sits beside JobsHome.
func PoolsHome() (string, error) {
	jobs, err := JobsHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(jobs), "pools"), nil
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

// acquirePoolSlot blocks until one of the pool's size slots is free, takes
// it, and returns a function that gives it back. waiting is called once,
// and only if no slot was free on the first look.
func acquirePoolSlot(name string, size int, waiting func()) (release func(), err error) {
	home, err := PoolsHome()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("pool %q: %w", name, err)
	}

	for announced := false; ; {
		for slot := 0; slot < size; slot++ {
			// Each attempt opens the slot file afresh: the lock belongs
			// to the open file, so two recipes in one cv process exclude
			// each other exactly as two cv processes do. Go opens files
			// close-on-exec, so the recipe does not inherit the lock.
			f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(slot)), os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				return nil, fmt.Errorf("pool %q: %w", name, err)
			}
			held, err := tryLockFile(f)
			if err != nil {
				f.Close()
				return nil, fmt.Errorf("pool %q: %w", name, err)
			}
			if held {
				return func() { f.Close() }, nil
			}
			f.Close()
		}
		if !announced {
			announced = true
			waiting()
		}
		time.Sleep(poolPollInterval)
	}
}
