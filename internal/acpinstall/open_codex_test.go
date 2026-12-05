package acpinstall

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestOpenCodexRecipes(t *testing.T) {
	for _, os := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			for id, names := range map[string][]string{"opencode": {"opencode"}, "codex": {"codex-acp", "codex", "node"}} {
				t.Run(id+"/"+os+"/"+arch, func(t *testing.T) {
					files := openCodex(id, os, arch)
					if len(files) != len(names) {
						t.Fatalf("got %d executables, want %d", len(files), len(names))
					}
					for i, file := range files {
						digest, err := hex.DecodeString(file.sha256)
						if file.name != names[i] || err != nil || len(digest) != sha256.Size || file.version == "" || !strings.Contains(file.url, file.version) || file.member == "" || (file.format != "tgz" && file.format != "zip") {
							t.Fatalf("incomplete recipe for %s: %+v", names[i], file)
						}
					}
				})
			}
		}
	}
}

func TestOpenCodexUnsupported(t *testing.T) {
	for _, args := range [][3]string{{"pi", "linux", "amd64"}, {"opencode", "solaris", "amd64"}, {"codex", "linux", "riscv64"}} {
		if files := openCodex(args[0], args[1], args[2]); files != nil {
			t.Errorf("unexpected recipe for %v: %+v", args, files)
		}
	}
}
