// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CheckBaseline checks every pending first-parent change of the baseline,
// any amended predecessor still visible locally, and the working copy.
// A clean gate attestation also anchors a tree that history was rewritten
// away from. Missing Git data is an error rather than an empty baseline.
func CheckBaseline(cvfile string) ([]string, error) {
	path := absPath(cvfile + BaselineSuffix)
	work, err := LoadBaseline(cvfile)
	if err != nil {
		return nil, err
	}
	head, err := baselineGit(path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, err
	}
	branch, err := baselineGit(path, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return nil, err
	}
	rangeArgs := []string{head}
	var upstream string
	if strings.HasPrefix(branch, "refs/heads/") {
		upstream, err = baselineGit(path, "for-each-ref", "--format=%(upstream)", branch)
		if err != nil {
			return nil, err
		}
		if upstream != "" {
			rangeArgs = append(rangeArgs, "^"+upstream)
		}
	}
	shallow, err := baselineGit(path, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return nil, err
	}
	if shallow == "true" {
		// At a shallow boundary Git presents the first visible commit
		// as a root. Trust it only when it is part of the upstream
		// history we would exclude anyway.
		knownBase := false
		if upstream != "" {
			base, err := baselineGit(path, "rev-parse", "--verify", upstream)
			if err != nil {
				return nil, err
			}
			chain, err := baselineGit(path, "rev-list", "--first-parent", head)
			if err != nil {
				return nil, err
			}
			knownBase = slices.Contains(strings.Fields(chain), base)
		}
		if !knownBase {
			return nil, errors.New("baseline check needs history through its upstream in a shallow checkout")
		}
	}
	log, err := baselineGit(path, append(append([]string{"log", "--first-parent", "--full-history", "--format=%H %P"}, rangeArgs...), "--", filepath.Base(path))...)
	if err != nil {
		return nil, err
	}

	var found []string
	versions := map[string]*Baseline{"": {}}
	read := func(rev string) (*Baseline, error) {
		if b, ok := versions[rev]; ok {
			return b, nil
		}
		b, err := baselineAt(path, rev)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", filepath.Base(path), rev, err)
		}
		versions[rev] = orEmpty(b)
		return versions[rev], nil
	}
	check := func(old, cur *Baseline, label string, allowChain bool) {
		for _, problem := range baselineLoosenings(old, cur, allowChain) {
			found = append(found, label+": "+problem)
		}
	}
	compare := func(from, to, label string, allowChain bool) error {
		a, err := read(from)
		if err != nil {
			return err
		}
		b, err := read(to)
		if err != nil {
			return err
		}
		check(a, b, label, allowChain)
		return nil
	}
	for _, line := range strings.Split(log, "\n") {
		commit, parents, _ := strings.Cut(line, " ")
		if commit == "" {
			continue
		}
		parent, _, _ := strings.Cut(parents, " ")
		if err := compare(parent, commit, "commit "+shortCommit(commit), false); err != nil {
			return nil, err
		}
	}

	attested, err := attestedBaselineTree(path)
	if err != nil {
		return nil, err
	}
	if attested != "" {
		trees, err := baselineGit(path, "log", "--first-parent", "--format=%T", head)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(strings.Fields(trees), attested) {
			if err := compare(attested, head, "since attested tree "+shortCommit(attested), true); err != nil {
				return nil, err
			}
		}
	}
	// Git preserves the prior version of an amended commit in the
	// reflog. Check it even if it introduced a baseline with no parent
	// version, or the amendment takes the file out of the commit.
	reflog, err := baselineGit(path, "reflog", "show", "--format=%H%x09%gs")
	if err != nil {
		return nil, err
	}
	if strings.Contains(reflog, "\tcommit (amend):") {
		pending, err := baselineGit(path, append([]string{"rev-list", "--first-parent"}, rangeArgs...)...)
		if err != nil {
			return nil, err
		}
		local := map[string]bool{}
		for _, commit := range strings.Fields(pending) {
			local[commit] = true
		}
		lines := strings.Split(reflog, "\n")
		for i, line := range lines[:len(lines)-1] {
			commit, action, _ := strings.Cut(line, "\t")
			if !local[commit] || !strings.HasPrefix(action, "commit (amend):") {
				continue
			}
			older := i + 1
			for older < len(lines)-1 {
				_, action, _ := strings.Cut(lines[older], "\t")
				if !strings.HasPrefix(action, "commit (amend):") {
					break
				}
				older++
			}
			previous, _, _ := strings.Cut(lines[older], "\t")
			if err := compare(previous, commit, "amended commit "+shortCommit(commit), true); err != nil {
				return nil, err
			}
		}
	}
	committed, err := read(head)
	if err != nil {
		return nil, err
	}
	check(committed, orEmpty(work), "working copy", false)
	return found, nil
}

func attestedBaselineTree(path string) (string, error) {
	record, err := baselineGit(path, "rev-parse", "--path-format=absolute", "--git-path", "gate-attestation")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(record)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var tree string
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "tree="); ok {
			tree = value
		}
		if line == "dirty=0" {
			if tree != "" {
				return baselineGit(path, "rev-parse", "--verify", tree+"^{tree}")
			}
			return "", fmt.Errorf("%s has no attested tree", record)
		}
	}
	return "", nil // a dirty attestation did not certify a committed tree
}
