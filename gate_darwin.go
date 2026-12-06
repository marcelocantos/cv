// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// GateOwnerKeyFile is where the owner's public key is pinned. Only an
// administrator can write it.
const GateOwnerKeyFile = "/Library/Application Support/cv/gate-owner.pem"

// The helper app that posts gate notifications and signs the owner's
// answers after Touch ID (gate/macos). Its URL scheme is cvgate.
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
	return "", fmt.Errorf("%s is not installed in ~/Applications or /Applications (make gate-app)", gateAppName)
}

// notifyGate asks the helper app to post a notification for rec. Clicking
// it opens the gate's page.
func notifyGate(rec *GateRecord) error {
	if _, err := gateApp(); err != nil {
		return err
	}
	u := gateURLScheme + "://notify?gate=" + url.QueryEscape(rec.ID)
	out, err := exec.Command("open", "-g", u).CombinedOutput()
	if err != nil {
		return fmt.Errorf("open %s: %v: %s", u, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// EnrollGateOwner makes the owner's gate key: the helper app creates a
// Secure Enclave key that signs only after Touch ID, and its public key
// is pinned in GateOwnerKeyFile with an administrator's approval.
func EnrollGateOwner() error {
	app, err := gateApp()
	if err != nil {
		return err
	}
	var out, errOut bytes.Buffer
	cmd := exec.Command(filepath.Join(app, gateAppExecutable), "enroll")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s enroll: %v: %s", gateAppName, err, strings.TrimSpace(errOut.String()))
	}
	if _, err := ParseGateOwnerKey(out.Bytes()); err != nil {
		return fmt.Errorf("%s enroll printed no public key: %v", gateAppName, err)
	}
	tmp, err := os.CreateTemp("", "cv-gate-owner-*.pem")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()

	dir := filepath.Dir(GateOwnerKeyFile)
	shell := fmt.Sprintf("install -d -o root -g wheel -m 755 %s && install -o root -g wheel -m 644 %s %s",
		shellQuote(dir), shellQuote(tmp.Name()), shellQuote(GateOwnerKeyFile))
	script := fmt.Sprintf("do shell script %s with administrator privileges with prompt %s",
		appleScriptString(shell), appleScriptString("cv wants to pin your Touch ID gate key, so only you can answer cv's human gates."))
	if out, err := exec.Command("osascript", "-e", script).CombinedOutput(); err != nil {
		return fmt.Errorf("pinning the key: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if _, err := loadGateOwnerKey(); err != nil {
		return fmt.Errorf("the pinned key does not load: %w", err)
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func appleScriptString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
