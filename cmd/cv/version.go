// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "runtime/debug"

// version is set at release with -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

// buildVersion is the version cv reports. A release build carries it in
// version; a `go install github.com/marcelocantos/cv/cmd/cv@vX.Y.Z` build
// has no ldflags but records the module version it was built from
// (🎯T2.11). A build from a checkout reports dev.
func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		return moduleVersion(info.Main.Version)
	}
	return version
}

// moduleVersion maps the module version Go recorded to the one to report.
func moduleVersion(v string) string {
	if v == "" || v == "(devel)" {
		return "dev"
	}
	return v
}
