// Package shorthash provides the compact content signature shared by the
// agent's cache and tool-call deduplication keys.
package shorthash

import (
	"crypto/sha256"
	"encoding/hex"
)

// Sum returns the first 8 bytes of SHA256(b) as hex: a 16-character content
// signature for deduplication and cache keys. It is deliberately unrelated to
// identifier.Project identity.
func Sum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
