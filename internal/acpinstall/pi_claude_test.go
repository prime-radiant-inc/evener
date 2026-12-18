package acpinstall

import (
	"encoding/hex"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiClaudeDistributions(t *testing.T) {
	for _, osName := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			for id, want := range map[string][]string{"pi": {"pi-acp"}, "claude": {"claude-agent-acp"}} {
				files := piClaude(id, osName, arch)
				if len(files) != len(want) {
					t.Fatalf("%s/%s/%s: %v", id, osName, arch, files)
				}
				for i, f := range files {
					u, err := url.Parse(f.url)
					h, digestErr := hex.DecodeString(f.sha256)
					if f.name != want[i] || f.version == "" || err != nil || u.Scheme != "https" || digestErr != nil || len(h) != 32 {
						t.Fatalf("%s: %+v", id, f)
					}
				}
			}
		}
	}
	for _, id := range []string{"pi", "claude"} {
		if piClaude(id, "linux", "386") != nil || piClaude(id, "freebsd", "amd64") != nil {
			t.Fatal(id)
		}
	}
	if piClaude("custom", "linux", "amd64") != nil {
		t.Fatal("custom recipe")
	}
}

func TestPiAdapterDependencyIntegrity(t *testing.T) {
	for _, p := range piAdapterPackages {
		a := piPackage(p)
		u, err := url.Parse(a.url)
		digest, hashErr := hex.DecodeString(a.sha256)
		if err != nil || u.Host != "registry.npmjs.org" || u.Scheme != "https" || hashErr != nil || len(digest) != 32 || a.version == "" {
			t.Fatal(a)
		}
	}
	if len(piAdapterPackages) != 9 {
		t.Fatalf("unexpected dependency count: %d", len(piAdapterPackages))
	}
}

// TestPiLauncherRunsAdapterOnOperatorNode pins the connector boundary: the
// launcher is a thin shim that runs the pinned adapter on whatever node the
// operator's PATH provides, never on a runtime shipped beside it.
func TestPiLauncherRunsAdapterOnOperatorNode(t *testing.T) {
	bin := t.TempDir()
	entry := filepath.Join(bin, "node_modules", "pi-acp", "dist", "index.js")
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, nil, 0600); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(bin, "pi-acp")
	if err := os.WriteFile(launcher, []byte(piLauncher), 0700); err != nil {
		t.Fatal(err)
	}
	nodeDir := t.TempDir()
	trace := filepath.Join(nodeDir, "trace")
	if err := os.WriteFile(filepath.Join(nodeDir, "node"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$PI_TRACE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(launcher, "one", "two")
	cmd.Env = []string{"PATH=" + nodeDir, "PI_TRACE=" + trace}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("launcher: %v: %s", err, out)
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join([]string{entry, "one", "two"}, "\n") + "\n"; string(data) != want {
		t.Fatalf("node argv = %q, want %q", data, want)
	}
}
