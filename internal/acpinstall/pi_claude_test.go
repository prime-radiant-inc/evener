package acpinstall

import (
	"encoding/hex"
	"net/url"
	"testing"
)

func TestPiClaudeDistributions(t *testing.T) {
	for _, osName := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			for id, want := range map[string][]string{"pi": {"pi-acp", "pi", "node"}, "claude": {"claude-agent-acp", "claude"}} {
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
