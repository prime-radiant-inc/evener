package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The hub hashes its own executable at startup. That file is far larger than
// everything an idle hub holds, so hashing it must not load it.
//
// Not parallel: it measures the process's allocations.
func TestLaunchBinaryDigestDoesNotLoadTheBinary(t *testing.T) {
	const size = 32 << 20
	content := make([]byte, size)
	content[size-1] = 1
	want := sha256.Sum256(content)
	path := filepath.Join(t.TempDir(), "evener")
	if err := os.WriteFile(path, content, 0o755); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	digest, err := launchBinaryDigest(path)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if digest != hex.EncodeToString(want[:]) {
		t.Errorf("digest = %s, want %s", digest, hex.EncodeToString(want[:]))
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/8 {
		t.Errorf("hashing a %d-byte binary allocated %d bytes", size, allocated)
	}
}
