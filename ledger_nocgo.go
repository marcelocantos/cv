// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !cgo

package cv

// cv's ledger is SQLite itself, the C library, linked through cgo. Built
// without cgo, the SQLite driver compiles to a stub that fails the first
// time a rule uses a pool. This line makes that a build failure instead:
// the name below is deliberately undefined, and is the error message.
var _ = cv_needs_cgo__build_with_CGO_ENABLED_1_and_a_C_compiler
