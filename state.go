// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const stateDir = ".cv"

// StateFile returns the state file path for the given config suffix.
// Empty suffix uses the base state file.
func StateFile(configSuffix string) string {
	if configSuffix == "" {
		return filepath.Join(stateDir, "state.json")
	}
	return filepath.Join(stateDir, "state-"+configSuffix+".json")
}

// BuildState tracks build artifacts for content-based staleness detection.
type BuildState struct {
	refused error // preserved by the legacy single-return LoadState API
	mu      sync.RWMutex
	saveMu  sync.Mutex              // one writer of the state file at a time
	Targets map[string]*TargetState `json:"targets"`
}

// TargetState records the state of a target at its last successful build.
type TargetState struct {
	RecipeHash      string            `json:"recipe_hash"`
	InputHashes     map[string]string `json:"input_hashes"` // prereq path → content hash
	OutputHash      string            `json:"output_hash"`
	FingerprintHash string            `json:"fingerprint_hash,omitempty"` // hash of fingerprint command output
	Prereqs         []string          `json:"prereqs"`

	// RunStamp identifies one successful run of a [once] task. It stands
	// in for a content hash where a downstream rule lists the task as a
	// prerequisite: a new stamp means the task ran again.
	RunStamp string `json:"run_stamp,omitempty"`

	// Discovered prerequisites — soft edges learned from the recipe's
	// actual reads (e.g., a depfile). Tracked only for staleness, never
	// for scheduling: a vanished member counts as "changed" rather than
	// "missing input," and the set is wholesale-replaced on each
	// successful run. See DESIGN.md §11.
	DiscoveredPrereqs     []string          `json:"discovered_prereqs,omitempty"`
	DiscoveredInputHashes map[string]string `json:"discovered_input_hashes,omitempty"`

	// Discovered outputs — paths the recipe wrote that weren't statically
	// declared (DESIGN.md §11 dynamic outputs). Stored only when the rule
	// has a [writes: …] annotation.
	DiscoveredOutputs      []string          `json:"discovered_outputs,omitempty"`
	DiscoveredOutputHashes map[string]string `json:"discovered_output_hashes,omitempty"`

	// A [scan: …] rule's last scan (🎯T1.4): a hash of its command and
	// format, the content of what it read (the rule's prerequisites and
	// the paths it found), and what it found. A stale rule whose scan
	// inputs are unchanged reuses ScanResult instead of scanning again.
	ScanHash        string            `json:"scan_hash,omitempty"`
	ScanInputHashes map[string]string `json:"scan_input_hashes,omitempty"`
	ScanResult      []string          `json:"scan_result,omitempty"`
}

// LoadState retains its original signature. BuildGraph and Save return
// any read error. New callers can handle it immediately with ReadState.
func LoadState(configSuffix string) *BuildState {
	s, err := ReadState(configSuffix)
	if err != nil {
		return &BuildState{refused: err, Targets: make(map[string]*TargetState)}
	}
	return s
}

// ReadState reads the build database. A missing file is an empty
// database. A file that exists and is not the shape cv writes is an
// error, and the file is left in place.
func ReadState(configSuffix string) (*BuildState, error) {
	s := &BuildState{Targets: make(map[string]*TargetState)}
	path := StateFile(configSuffix)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("reading state file %s: %w", path, err)
	}
	// Decode each entry separately so even a type error identifies the target.
	var raw struct {
		Targets map[string]json.RawMessage `json:"targets"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", path, err)
	}
	if raw.Targets == nil {
		return nil, fmt.Errorf("corrupt state file %s: targets must be an object", path)
	}
	for name, record := range raw.Targets {
		ts, err := readTargetState(record)
		if err != nil {
			return nil, fmt.Errorf("corrupt state file %s: target %q: %w", path, name, err)
		}
		s.Targets[name] = ts
	}
	return s, nil
}

// Even targets without a file have an output_hash (possibly empty) and
// a prereqs field (possibly null). A missing record must not replay [once].
func readTargetState(record []byte) (*TargetState, error) {
	var data struct {
		TargetState
		Output *string         `json:"output_hash"`
		Inputs json.RawMessage `json:"prereqs"`
	}
	if err := json.Unmarshal(record, &data); err != nil {
		return nil, err
	}
	ts := &data.TargetState
	if data.Output == nil || data.Inputs == nil || ts.InputHashes == nil {
		return nil, fmt.Errorf("incomplete build record")
	}
	ts.OutputHash = *data.Output
	if err := json.Unmarshal(data.Inputs, &ts.Prereqs); err != nil {
		return nil, err
	}
	if !validDigest(ts.RecipeHash) {
		return nil, fmt.Errorf("invalid recipe_hash")
	}
	for _, digest := range []string{ts.OutputHash, ts.FingerprintHash, ts.ScanHash} {
		if digest != "" && !validDigest(digest) {
			return nil, fmt.Errorf("invalid recorded hash")
		}
	}
	for _, hashes := range []map[string]string{ts.InputHashes, ts.DiscoveredInputHashes, ts.DiscoveredOutputHashes, ts.ScanInputHashes} {
		for path, h := range hashes {
			if stamp, ok := strings.CutPrefix(h, "run:"); ok && stamp != "" {
				continue
			}
			if !validDigest(strings.TrimPrefix(h, "fp:")) {
				return nil, fmt.Errorf("invalid hash for %q", path)
			}
		}
	}
	return ts, nil
}

func validDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Save writes the build database. It is safe to call while recipes are
// still running, and it replaces the file by rename, so a cv process killed
// mid-save leaves the previous database intact.
func (s *BuildState) Save(configSuffix string) error {
	if s.refused != nil {
		return s.refused
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	// In a guarded job the guard decides whether this folder may be
	// written, as it would for a command (guard.go).
	if err := ownFolder(stateDir); err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	s.mu.RLock()
	data, err := json.MarshalIndent(s, "", "  ")
	s.mu.RUnlock()
	if err != nil {
		return err
	}

	path := StateFile(configSuffix)
	tmp, err := os.CreateTemp(stateDir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), 0o644)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		os.Remove(tmp.Name())
	}
	return werr
}

// GetTarget returns the recorded state for a target, or nil if not found.
func (s *BuildState) GetTarget(name string) *TargetState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Targets[name]
}

// IsStale determines if any of the targets need rebuilding.
// Only normal prereqs (not order-only) affect staleness.
// If fingerprint is non-empty, it is a shell command whose output replaces
// the file-stat check for the target. Prerequisite changes still rebuild.
func (s *BuildState) IsStale(targets []string, prereqs []string, recipeText, fingerprint string, once bool, cache *HashCache) bool {
	return len(s.staleness(targets, prereqs, recipeText, fingerprint, once, cache, false)) > 0
}

// WhyStale returns human-readable reasons why any of the targets are stale.
func (s *BuildState) WhyStale(targets []string, prereqs []string, recipeText, fingerprint string, once bool, cache *HashCache) []string {
	return s.staleness(targets, prereqs, recipeText, fingerprint, once, cache, true)
}

// staleness is the one staleness policy behind IsStale and WhyStale
// (🎯T2.5): it returns the reasons the targets are stale, stopping at the
// first unless all is set.
func (s *BuildState) staleness(targets []string, prereqs []string, recipeText, fingerprint string, once bool, cache *HashCache, all bool) []string {
	// Snapshot state under read lock, then release before I/O.
	s.mu.RLock()
	snapshots := make([]*TargetState, len(targets))
	for i, t := range targets {
		snapshots[i] = s.Targets[t]
	}
	s.mu.RUnlock()

	var reasons []string
	stale := func(format string, args ...any) bool {
		reasons = append(reasons, fmt.Sprintf(format, args...))
		return !all
	}

	for i, ts := range snapshots {
		target := targets[i]
		if ts == nil {
			if stale("%s: no previous build recorded", target) {
				return reasons
			}
			continue
		}

		if ts.RecipeHash != hashString(recipeText) {
			if stale("recipe has changed") {
				return reasons
			}
		}

		if fingerprint != "" {
			// The fingerprint is the output's identity (an image id, a
			// schema version). It replaces the target-file check, not
			// the prerequisite check: a changed input rebuilds even
			// while the fingerprint is still the previous one (🎯T47).
			fph, err := runFingerprint(fingerprint)
			if err != nil {
				if stale("%s: fingerprint command failed: %v", target, err) {
					return reasons
				}
			} else if ts.FingerprintHash != fph {
				if stale("%s: fingerprint has changed", target) {
					return reasons
				}
			}
		} else if !once {
			// File mode. A [once] task produces no file, so its record
			// alone stands for it. A file target must exist and hold
			// what the build wrote: one changed outside the build is
			// rebuilt (🎯T2.1). A target with no recorded hash (a
			// directory, or a record from before outputs were hashed)
			// is checked for existence only.
			if _, err := os.Stat(target); os.IsNotExist(err) {
				if stale("%s: target file does not exist", target) {
					return reasons
				}
			} else if ts.OutputHash != "" {
				if h, err := cache.Hash(target); err != nil || h != ts.OutputHash {
					if stale("%s: target was changed outside the build", target) {
						return reasons
					}
				}
			}
		}

		sortedPrereqs := slices.Sorted(slices.Values(prereqs))
		sortedOld := slices.Sorted(slices.Values(ts.Prereqs))
		if !stringSliceEqual(sortedPrereqs, sortedOld) {
			if stale("prerequisite set has changed") {
				return reasons
			}
		}

		for _, p := range prereqs {
			h, err := s.inputHash(p, cache)
			if err != nil {
				if stale("cannot hash prerequisite %q: %v", p, err) {
					return reasons
				}
				continue
			}
			if ts.InputHashes[p] != h {
				if stale("prerequisite %q has changed", p) {
					return reasons
				}
			}
		}

		// Discovered prerequisites (DESIGN.md §11). A discovered path
		// that has vanished counts as "changed", never "missing input",
		// and triggers a rebuild that records a fresh set without it.
		for _, p := range slices.Sorted(maps.Keys(ts.DiscoveredInputHashes)) {
			h, err := cache.Hash(p)
			if err != nil {
				if stale("discovered prerequisite %q is gone", p) {
					return reasons
				}
				continue
			}
			if h != ts.DiscoveredInputHashes[p] {
				if stale("discovered prerequisite %q has changed", p) {
					return reasons
				}
			}
		}

		// Discovered outputs: missing or modified outside the build, as
		// for the declared target.
		for _, p := range slices.Sorted(maps.Keys(ts.DiscoveredOutputHashes)) {
			h, err := cache.Hash(p)
			if err != nil {
				if stale("discovered output %q is gone", p) {
					return reasons
				}
				continue
			}
			if h != ts.DiscoveredOutputHashes[p] {
				if stale("discovered output %q was changed outside the build", p) {
					return reasons
				}
			}
		}
	}
	return reasons
}

// Record records a successful build for all targets.
//
// discovered is the set of prerequisites the recipe actually read, learned
// post-run (e.g., from a depfile). discoveredOutputs is the set of outputs
// the recipe wrote beyond the declared targets ([writes: …]). Both are
// recorded wholesale — never unioned with prior state — so the recorded
// sets always reflect the most recent run's actual reads/writes
// (DESIGN.md §11).
func (s *BuildState) Record(targets []string, prereqs []string, recipeText, fingerprint string, once bool, discovered, discoveredOutputs []string, cache *HashCache) {
	// Build TargetState objects (I/O: hashing) without holding the lock.
	states := make(map[string]*TargetState, len(targets))
	for _, target := range targets {
		ts := &TargetState{
			RecipeHash:  hashString(recipeText),
			InputHashes: make(map[string]string),
			Prereqs:     prereqs,
		}
		for _, p := range prereqs {
			h, err := s.inputHash(p, cache)
			if err == nil {
				ts.InputHashes[p] = h
			}
		}
		if once {
			ts.RunStamp = newRunStamp()
		}
		if len(discovered) > 0 {
			ts.DiscoveredPrereqs = discovered
			ts.DiscoveredInputHashes = make(map[string]string, len(discovered))
			for _, p := range discovered {
				h, err := cache.Hash(p)
				if err == nil {
					ts.DiscoveredInputHashes[p] = h
				}
			}
		}
		if len(discoveredOutputs) > 0 {
			ts.DiscoveredOutputs = discoveredOutputs
			ts.DiscoveredOutputHashes = make(map[string]string, len(discoveredOutputs))
			for _, p := range discoveredOutputs {
				h, err := cache.Hash(p)
				if err == nil {
					ts.DiscoveredOutputHashes[p] = h
				}
			}
		}
		if fingerprint != "" {
			if fph, err := runFingerprint(fingerprint); err == nil {
				ts.FingerprintHash = fph
			}
		} else if !once {
			if h, err := cache.Hash(target); err == nil {
				ts.OutputHash = h
			}
		}
		states[target] = ts
	}

	// Write to map under lock.
	s.mu.Lock()
	for target, ts := range states {
		s.Targets[target] = ts
	}
	s.mu.Unlock()
}

// inputHash returns the value that stands for prerequisite p in staleness
// checks: the content hash of the file, or, where p is a [once] task with
// no file, the stamp of its last successful run. A plain task has neither,
// so anything downstream of it is always stale.
func (s *BuildState) inputHash(p string, cache *HashCache) (string, error) {
	if cache.graph != nil {
		if name, configs, ok := cache.graph.configuredRequest(p); ok {
			view, err := cache.graph.configured(configs)
			if err != nil {
				return "", err
			}
			s, p = view.state, name
		}
	}
	// A prerequisite that records a fingerprint is that fingerprint,
	// whether or not a file of the same name exists. A placeholder file
	// must not hide a changed image id, and a missing file must not make
	// every downstream rule look stale.
	if ts := s.GetTarget(p); ts != nil && ts.FingerprintHash != "" {
		return "fp:" + ts.FingerprintHash, nil
	}
	h, err := cache.Hash(p)
	if err == nil {
		return h, nil
	}
	if ts := s.GetTarget(p); ts != nil && ts.RunStamp != "" {
		return "run:" + ts.RunStamp, nil
	}
	return "", err
}

// RecordScan stores a scan's record on targets, after Record has written
// their build.
func (s *BuildState) RecordScan(targets []string, scan *scanRecord) {
	if scan == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range targets {
		if ts := s.Targets[t]; ts != nil {
			ts.ScanHash, ts.ScanInputHashes, ts.ScanResult = scan.hash, scan.inputs, scan.result
		}
	}
}

// newRunStamp returns a value unique to one run of a [once] task.
func newRunStamp() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d-%x", time.Now().UnixNano(), b)
}

// runFingerprint executes the fingerprint command and returns the hash of its output.
func runFingerprint(command string) (string, error) {
	cmd := shellCommand(command)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("fingerprint command %q: %w", command, err)
	}
	return hashString(out.String()), nil
}

// HashCache caches file content hashes using (path, mtime, size) as cache key.
// Thread-safe for concurrent use.
type HashCache struct {
	graph   *Graph // resolves configured inputs to the state that owns their fingerprints
	mu      sync.Mutex
	entries map[string]cacheEntry
}

type cacheEntry struct {
	mtime time.Time
	size  int64
	hash  string
}

func NewHashCache() *HashCache {
	return &HashCache{entries: make(map[string]cacheEntry)}
}

// Hash returns the content hash of the file at path, using the cache
// when the file's mtime and size haven't changed.
func (c *HashCache) Hash(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	mtime := info.ModTime()
	size := info.Size()

	c.mu.Lock()
	if e, ok := c.entries[path]; ok && e.mtime.Equal(mtime) && e.size == size {
		c.mu.Unlock()
		return e.hash, nil
	}
	c.mu.Unlock()

	h, err := hashFile(path)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	c.entries[path] = cacheEntry{mtime: mtime, size: size, hash: h}
	c.mu.Unlock()

	return h, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// CleanPath normalizes paths for consistent state tracking.
func CleanPath(p string) string {
	return filepath.Clean(p)
}
