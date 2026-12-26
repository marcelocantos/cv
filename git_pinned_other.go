// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package cv

// statInode prints the inode of the shell's working directory.
const statInode = "stat -c %i ."
