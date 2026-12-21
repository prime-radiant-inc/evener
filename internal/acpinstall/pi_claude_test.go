package acpinstall

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestPiClaudeDistributions(t *testing.T) {
	for _, p := range []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"} {
		osName, arch, _ := strings.Cut(p, "/")
		t.Run(p, func(t *testing.T) {
			pi := piClaude("pi", osName, arch)
			if len(pi) != 1 {
				t.Fatalf("pi recipe = %+v, want one release", pi)
			}
			f := pi[0]
			if f.name != "pi-acp" || f.version != "0.1.23" ||
				f.url != "https://github.com/atrium-cloud/pi-acp/releases/download/v0.1.23/pi-acp.zip" ||
				f.sha256 != "fa6cb4db168a0f850f8416b2a13de9d0969aa1811f4ab6018cc21f26546889ef" ||
				f.member != "pi-acp" || f.format != "zip" {
				t.Fatalf("pi recipe = %+v", f)
			}
			claude := piClaude("claude", osName, arch)
			if len(claude) != 1 {
				t.Fatalf("claude recipe = %+v", claude)
			}
			c := claude[0]
			u, err := url.Parse(c.url)
			digest, digestErr := hex.DecodeString(c.sha256)
			if c.name != "claude-agent-acp" || c.version == "" || err != nil || u.Scheme != "https" || digestErr != nil || len(digest) != sha256.Size || c.member != "claude-agent-acp" || c.format == "" {
				t.Fatalf("claude recipe = %+v", c)
			}
		})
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

func TestDescribePiDisclosesOnlyRelease(t *testing.T) {
	for _, p := range []struct{ osName, arch string }{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
	} {
		h := platform{os: p.osName, arch: p.arch}
		r, ok := h.describe("pi")
		if !ok || !r.Supported ||
			!slices.Equal(r.Packages, []string{"pi-acp"}) ||
			!slices.Equal(r.Versions, []string{"0.1.23"}) ||
			!slices.Equal(r.Sources, []string{"https://github.com/atrium-cloud/pi-acp/releases/download/v0.1.23/pi-acp.zip"}) {
			t.Fatalf("describe(pi) on %s/%s = %+v, known=%v", p.osName, p.arch, r, ok)
		}
	}
}

func TestPiConnectorUsesOperatorNode(t *testing.T) {
	if !ConnectorNeedsNode("pi") {
		t.Fatal("pi connector no longer requires operator Node")
	}
	if ConnectorNeedsNode("claude") {
		t.Fatal("native claude connector requires Node")
	}
}
