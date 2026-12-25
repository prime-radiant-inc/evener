package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// The tests that need the real sandbox skip or fail without bubblewrap, so the
// action either leaves one that isolates or fails its job. The package lists
// the runner image carries can name a version the mirror has since dropped.
func TestEnforcingSandboxFetchesPackageListsOnlyWhenTheImagesAreStale(t *testing.T) {
	data, err := os.ReadFile(".github/actions/enforcing-sandbox/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	// apt-get installs when the lists are current: from the start, or once an
	// update that works has run. Everything else the action calls is a stub.
	const fake = `#!/bin/sh
case "${0##*/}" in
sudo) exec "$@" ;;
timeout) shift 2; exec "$@" ;;
sysctl) exit 0 ;;
bwrap) exit "$BWRAP" ;;
apt-get)
	echo "$1" >> "$FAKE/calls"
	case "$1" in
	update) [ "$UPDATE" = works ] && : > "$FAKE/current" ;;
	install) [ -e "$FAKE/current" ] ;;
	esac ;;
esac
`
	for _, tc := range []struct {
		name          string
		current       bool
		update, bwrap string
		wantCalls     string
		wantOK        bool
	}{
		{"the image's lists are current", true, "works", "0", "install\n", true},
		{"the image's lists are stale", false, "works", "0", "install\nupdate\ninstall\n", true},
		{"no list can be fetched", false, "fails", "0", "install\nupdate\n", false},
		{"the sandbox does not isolate", true, "works", "1", "install\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"sudo", "timeout", "sysctl", "bwrap", "apt-get"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(fake), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.current {
				if err := os.WriteFile(filepath.Join(dir, "current"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", action.Runs.Steps[0].Run)
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE="+dir, "UPDATE="+tc.update, "BWRAP="+tc.bwrap)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantOK {
				t.Errorf("the action succeeded = %t (%v), want %t\n%s", err == nil, err, tc.wantOK, out)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			if string(calls) != tc.wantCalls {
				t.Errorf("apt-get ran\n%swant\n%s", calls, tc.wantCalls)
			}
		})
	}
}
