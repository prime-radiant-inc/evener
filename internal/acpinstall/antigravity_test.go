package acpinstall

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestAntigravityRelease(t *testing.T) {
	for _, os := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(os+"/"+arch, func(t *testing.T) {
				files := antigravity("antigravity", os, arch)
				if len(files) != 1 {
					t.Fatalf("got %d artifacts", len(files))
				}
				a := files[0]
				digest, err := hex.DecodeString(a.sha256)
				if err != nil || len(digest) != 32 || !strings.HasPrefix(a.url, "https://storage.googleapis.com/antigravity-public/antigravity-cli/"+a.version+"-") || a.member != "antigravity" || a.format != "tgz" || a.name != "agy" {
					t.Fatalf("invalid Antigravity release: %+v", a)
				}
			})
		}
	}
	for _, args := range [][3]string{{"other", "linux", "amd64"}, {"antigravity", "freebsd", "amd64"}, {"antigravity", "linux", "386"}} {
		if got := antigravity(args[0], args[1], args[2]); got != nil {
			t.Fatalf("unexpected recipe for %v: %+v", args, got)
		}
	}
}
