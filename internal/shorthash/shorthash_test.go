package shorthash

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestSum(t *testing.T) {
	t.Parallel()
	// The first two rows are the canonical SHA-256 test vectors, written as
	// literals so the table pins the exact output rather than echoing the
	// implementation; the rest are checked against SHA-256 itself.
	want := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:8])
	}
	for _, tc := range []struct {
		name string
		in   []byte
		want string
	}{
		{"empty", []byte{}, "e3b0c44298fc1c14"},
		{"abc", []byte("abc"), "ba7816bf8f01cfea"},
		{"high bytes", []byte{0x00, 0x80, 0x96, 0xff}, "73a98fc6d2c930d2"},
		{"1 MiB", make([]byte, 1<<20), want(make([]byte, 1<<20))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Sum(tc.in); got != tc.want {
				t.Fatalf("Sum(%d bytes) = %q, want %q", len(tc.in), got, tc.want)
			}
		})
	}
}

func TestSumSeparatesDistinctContent(t *testing.T) {
	t.Parallel()
	// A shared signature would merge distinct tool calls or cache entries;
	// the literal vectors in TestSum pin the exact, stable output.
	if Sum([]byte("tool:read")) == Sum([]byte("tool:edit")) {
		t.Fatal("distinct content shared a signature")
	}
}
