// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package cv

import (
	"io/fs"
	"os"
	"time"
)

// inodeChange has no portable form. Without it no hash is remembered, so
// every snapshot reads every file.
func inodeChange(fs.FileInfo) (id fileID, changed time.Time, ok bool) {
	return fileID{}, time.Time{}, false
}

func directoryBirth(*os.Root) (int64, error) { return 0, nil }
