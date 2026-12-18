package acpprofile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func versionProbe(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent")
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersionProbesTheAgentStandardFlag(t *testing.T) {
	path := versionProbe(t, "#!/bin/sh\n[ \"$1\" = --version ] && printf 'cli 1.2.3\\nextra\\n'\n")
	if got := Version(t.Context(), path); got != "cli 1.2.3" {
		t.Fatalf("Version = %q", got)
	}
}

func TestVersionDegradesToNoVersion(t *testing.T) {
	for name, body := range map[string]string{
		"fails":  "#!/bin/sh\nexit 7\n",
		"silent": "#!/bin/sh\nexit 0\n",
		"slow":   "#!/bin/sh\nsleep 5\necho 1.0.0\n",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if got := Version(t.Context(), versionProbe(t, body)); got != "" {
				t.Fatalf("Version = %q, want no version", got)
			}
			if name == "slow" {
				if elapsed := time.Since(start); elapsed > 4*time.Second {
					t.Fatalf("version probe outlived its bound: %v", elapsed)
				}
			}
		})
	}
	if got := Version(t.Context(), filepath.Join(t.TempDir(), "absent")); got != "" {
		t.Fatalf("absent agent version = %q", got)
	}
}
