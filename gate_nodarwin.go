// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package cv

import "errors"

// GateOwnerKeyFile is where the owner's public key is pinned. Only root
// can write it.
const GateOwnerKeyFile = "/etc/cv/gate-owner.pem"

// notifyGate has no notifier off macOS: the gate is on its page.
func notifyGate(*GateRecord) error { return nil }

// EnrollGateOwner needs the macOS helper app and its Touch ID key.
func EnrollGateOwner() error {
	return errors.New("enrolling a gate owner needs macOS and Touch ID; on this system a gate passes by its [until:] check or not at all")
}
