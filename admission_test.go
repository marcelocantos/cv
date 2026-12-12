// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"testing"
)

// withAdmissionSetting points the config home at a fresh directory holding
// admission.yaml with content (no file when content is empty) and makes
// this process look like a detached job started from inheritedFrom ("" for
// one started outside every job).
func withAdmissionSetting(t *testing.T, content, inheritedFrom string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", dir)
	if content != "" {
		if err := os.WriteFile(filepath.Join(dir, "admission.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldCur, oldInh := currentJobID, inheritedJobID
	currentJobID, inheritedJobID = "42", inheritedFrom
	t.Cleanup(func() { currentJobID, inheritedJobID = oldCur, oldInh })
}

func TestImplicitAdhocPool(t *testing.T) {
	const on = "# comment\nimplicit_pool: default   # six slots\n"
	cases := []struct {
		name      string
		setting   string
		inherited string
		explicit  string
		detached  bool
		want      string
	}{
		{"on, top-level detached job", on, "", "", true, "default"},
		{"no file means off", "", "", "", true, ""},
		{"file without the key means off", "# nothing\n", "", "", true, ""},
		{"nested job is exempt", on, "7", "", true, ""},
		{"explicit pool wins", on, "", "lab", true, "lab"},
		{"explicit default is unchanged", on, "", "default", true, "default"},
		{"explicit pool of a nested job is unchanged", on, "7", "lab", true, "lab"},
		{"not a detached job", on, "", "", false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withAdmissionSetting(t, c.setting, c.inherited)
			if !c.detached {
				currentJobID = ""
			}
			got, err := ImplicitAdhocPool(c.explicit)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("ImplicitAdhocPool(%q) = %q, want %q", c.explicit, got, c.want)
			}
		})
	}
}

func TestImplicitAdhocPoolRejectsABadSettingsFile(t *testing.T) {
	for _, content := range []string{
		"implicit_pool: ../etc\n",
		"implicit_pool: def\n", // half a write must not select a one-slot pool
		"implicit_pool: lab\n", // only default is accepted
		"implicit_pool\n",
		"implicit_pools: default\n", // a typo must not silently mean "off"
		"implicit_pool: a\nimplicit_pool: b\n",
	} {
		withAdmissionSetting(t, content, "")
		if got, err := ImplicitAdhocPool(""); err == nil {
			t.Errorf("%q: got pool %q, want an error", content, got)
		}
	}
}

func TestRemovingTheSettingTakesEffectForTheNextCall(t *testing.T) {
	withAdmissionSetting(t, "implicit_pool: default\n", "")
	if got, _ := ImplicitAdhocPool(""); got != "default" {
		t.Fatalf("with the setting: %q", got)
	}
	path, _ := AdmissionFile()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got, _ := ImplicitAdhocPool(""); got != "" {
		t.Fatalf("after removing it: %q", got)
	}
}
