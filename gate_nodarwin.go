// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package cv

// notifyGate has no notifier off macOS: the gate is on its page.
func notifyGate(*GateRecord) error { return nil }
