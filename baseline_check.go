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
// any rewritten predecessor still in the reflog, and the working copy.
// If a clean gate attestation falls outside those histories, compare its
// tree directly with HEAD. Every comparison uses the actual snapshots.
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
	ref := "HEAD"
	if strings.HasPrefix(branch, "refs/heads/") {
		ref = branch
		upstream, err = baselineGit(path, "for-each-ref", "--format=%(upstream)", branch)
		if err != nil {
			return nil, err
		}
		if upstream != "" {
			upstream, err = baselineGit(path, "rev-parse", "--verify", upstream)
			if err != nil {
				return nil, err
			}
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
			chain, err := baselineGit(path, "rev-list", "--first-parent", head)
			if err != nil {
				return nil, err
			}
			knownBase = slices.Contains(strings.Fields(chain), upstream)
		}
		if !knownBase {
			return nil, errors.New("baseline check needs history through its upstream in a shallow checkout")
		}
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
	check := func(old, cur *Baseline, label string) {
		for _, problem := range loosenings(old, cur) {
			found = append(found, label+": "+problem)
		}
	}
	compare := func(from, to, label string) error {
		a, err := read(from)
		if err != nil {
			return err
		}
		b, err := read(to)
		if err != nil {
			return err
		}
		check(a, b, label)
		return nil
	}
	checkHistory := func(revisions ...string) error {
		args := append([]string{"log", "--first-parent", "--full-history", "--format=%H %P"}, revisions...)
		log, err := baselineGit(path, append(args, "--", filepath.Base(path))...)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(log, "\n") {
			commit, parents, _ := strings.Cut(line, " ")
			if commit == "" {
				continue
			}
			parent, _, _ := strings.Cut(parents, " ")
			if err := compare(parent, commit, "commit "+shortCommit(commit)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := checkHistory(rangeArgs...); err != nil {
		return nil, err
	}

	attested, err := attestedBaselineTree(path)
	if err != nil {
		return nil, err
	}
	// The branch reflog records ref updates regardless of their message.
	// Its snapshots also preserve intermediate states of successive rewrites.
	reflog, err := baselineGit(path, "reflog", "show", "--format=%H %T %P", ref)
	if err != nil {
		return nil, err
	}
	anchored := false
	lines := strings.Split(reflog, "\n")
	if len(lines) > 1 {
		pending, err := baselineGit(path, append([]string{"rev-list", "--first-parent"}, rangeArgs...)...)
		if err != nil {
			return nil, err
		}
		local := map[string]bool{}
		for _, commit := range strings.Fields(pending) {
			local[commit] = true
		}
		replaced := map[string]bool{}
		for i, line := range lines[:len(lines)-1] {
			cur, prev := strings.Fields(line), strings.Fields(lines[i+1])
			if len(cur) < 2 || len(prev) < 2 {
				return nil, fmt.Errorf("incomplete Git reflog snapshots for %s", ref)
			}
			commit, previous := cur[0], prev[0]
			if commit == previous || (!local[commit] && !replaced[commit]) {
				continue
			}
			directParent := len(cur) > 2 && cur[2] == previous
			forward := directParent
			if !directParent {
				ancestors, err := baselineGit(path, "rev-list", "--first-parent", commit)
				if err != nil {
					return nil, err
				}
				forward = slices.Contains(strings.Fields(ancestors), previous)
			}
			switch {
			case forward && local[commit]:
				continue // the pending first-parent walk checked this advance
			case forward && !directParent:
				if err := checkHistory(commit, "^"+previous); err != nil {
					return nil, err
				}
			default:
				if err := compare(previous, commit, "reflog "+shortCommit(previous)+" → "+shortCommit(commit)); err != nil {
					return nil, err
				}
			}
			if prev[1] == attested {
				anchored = true
			} else if previous != upstream && !local[previous] {
				replaced[previous] = true
			}
		}
	}
	if attested != "" && !anchored {
		trees, err := baselineGit(path, "log", "--first-parent", "--format=%T", head)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(strings.Fields(trees), attested) {
			if err := compare(attested, head, "since attested tree "+shortCommit(attested)); err != nil {
				return nil, err
			}
		}
	}
	committed, err := read(head)
	if err != nil {
		return nil, err
	}
	check(committed, orEmpty(work), "working copy")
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
