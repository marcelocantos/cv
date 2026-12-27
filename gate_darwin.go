// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The helper app that posts gate notifications (gate/macos): a command-line
// program cannot post one with buttons or a click action. Its URL scheme is
// cvgate.
const (
	gateAppName       = "CV Gate.app"
	gateAppExecutable = "Contents/MacOS/cv-gate"
	gateURLScheme     = "cvgate"
)

// gateApp finds the installed helper app.
func gateApp() (string, error) {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	dirs = append(dirs, "/Applications")
	for _, d := range dirs {
		app := filepath.Join(d, gateAppName)
		if fileExists(filepath.Join(app, gateAppExecutable)) {
			return app, nil
		}
	}
	return "", fmt.Errorf("%s is not installed in ~/Applications or /Applications (cv gate-app in cv's repository)", gateAppName)
}

// notifyGate asks the helper app to post a notification for rec. Clicking
// it opens the gate's page.
func notifyGate(rec *GateRecord) error {
	if _, err := gateApp(); err != nil {
		return err
	}
	u := gateURLScheme + "://notify?gate=" + url.QueryEscape(rec.ID)
	out, err := exec.Command("/usr/bin/open", "-g", u).CombinedOutput()
	if err != nil {
		return fmt.Errorf("open %s: %v: %s", u, err, strings.TrimSpace(string(out)))
	}
	return nil
}
