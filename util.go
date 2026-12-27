// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

func runShellCapture(cmd string) (string, error) {
	out, err := shellCommand(cmd).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}
