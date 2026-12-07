package codemodewire_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

func TestBuildIdentity(t *testing.T) {
	t.Parallel()

	tmp := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(tmp, []byte("v1"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Stamped release builds use versionLong verbatim.
	releaseID := codemodewire.BuildIdentity("abc1234 (2026-11-28T00:00:00Z)", tmp)
	if releaseID != "abc1234 (2026-11-28T00:00:00Z)" {
		t.Fatalf("release identity = %q, want versionLong verbatim", releaseID)
	}

	// Unstamped dev builds include file size/mtime fingerprint and change on rebuild.
	dev1 := codemodewire.BuildIdentity("dev (no build info)", tmp)
	if !strings.Contains(dev1, "|size=2|mtime=") {
		t.Fatalf("dev identity %q missing size/mtime fingerprint", dev1)
	}
	if err := os.WriteFile(tmp, []byte("v2-longer"), 0o700); err != nil {
		t.Fatal(err)
	}
	dev2 := codemodewire.BuildIdentity("dev (no build info)", tmp)
	if dev1 == dev2 {
		t.Fatalf("expected dev identity to change after binary rewrite, both = %q", dev1)
	}

	// Empty or missing exePath falls back cleanly.
	fallbackEmpty := codemodewire.BuildIdentity("dev (no build info)", "")
	if fallbackEmpty != "dev (no build info)" {
		t.Fatalf("empty exePath fallback = %q", fallbackEmpty)
	}
	fallbackMissing := codemodewire.BuildIdentity("dev (no build info)", filepath.Join(t.TempDir(), "missing"))
	if fallbackMissing != "dev (no build info)" {
		t.Fatalf("missing exePath fallback = %q", fallbackMissing)
	}
}

func TestFrameReader_EnforcesMaxBytes(t *testing.T) {
	t.Parallel()

	oversized := bytes.Repeat([]byte("a"), 2048)
	var wire bytes.Buffer
	wire.WriteString(`{"type":"eval_cell","payload":{"code":"`)
	wire.Write(oversized)
	wire.WriteString(`"}}` + "\n")

	fr := codemodewire.NewFrameReader(&wire, 512)
	_, err := fr.ReadFrame()
	if !errors.Is(err, codemodewire.ErrFrameTooLarge) {
		t.Fatalf("ReadFrame err = %v, want ErrFrameTooLarge", err)
	}
}
