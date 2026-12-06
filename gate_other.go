// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package cv

import "errors"

func checkRootOwned(string) error { return errors.New("a pinned gate owner key needs a Unix system") }
