// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package cv

// requireWorkspaceFS has nothing to refuse where there is no WSL.
func requireWorkspaceFS(string) error { return nil }
