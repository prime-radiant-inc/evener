package acpinstall

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestCodexRecipe(t *testing.T) {
	for _, os := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(os+"/"+arch, func(t *testing.T) {
				files := openCodex("codex", os, arch)
				if len(files) != 1 {
					t.Fatalf("got %d artifacts, want 1: %+v", len(files), files)
				}
				file := files[0]
				digest, err := hex.DecodeString(file.sha256)
				if file.name != "codex-acp" || err != nil || len(digest) != sha256.Size || file.version == "" || !strings.Contains(file.url, file.version) || file.member == "" || file.format != "tgz" {
					t.Fatalf("incomplete recipe: %+v", file)
				}
			})
		}
	}
}

func TestOpenCodexUnsupported(t *testing.T) {
	for _, args := range [][3]string{
		{"pi", "linux", "amd64"},
		{"opencode", "linux", "amd64"},
		{"antigravity", "linux", "amd64"},
		{"codex", "linux", "riscv64"},
	} {
		if files := openCodex(args[0], args[1], args[2]); files != nil {
			t.Errorf("unexpected recipe for %v: %+v", args, files)
		}
	}
}

// TestCatalogsCoverConnectorRecipes pins which harnesses Evener installs
// anything for: only the recipes whose ACP connector Evener ships. OpenCode and
// Antigravity speak ACP natively and have no connector.
func TestCatalogsCoverConnectorRecipes(t *testing.T) {
	if got, want := slices.Sorted(maps.Keys(catalogs)), []string{"claude", "codex", "pi"}; !slices.Equal(got, want) {
		t.Fatalf("catalogs = %v, want %v", got, want)
	}
}
