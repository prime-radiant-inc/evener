package launchconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/BurntSushi/toml"
)

// CanonicalHashTOML returns sha256-hex of the canonicalized TOML — parsed
// into a Layer, re-encoded with sorted keys via the toml library — so
// whitespace edits and key reorderings produce a stable hash but semantic
// changes break it.
func CanonicalHashTOML(data []byte) (string, error) {
	return canonicalHashTOML(data, writeLayer)
}

func writeLayer(w io.Writer, l Layer) error {
	return toml.NewEncoder(w).Encode(l)
}

func canonicalHashTOML(data []byte, encode func(io.Writer, Layer) error) (string, error) {
	var l Layer
	if _, err := toml.Decode(string(data), &l); err != nil {
		return "", fmt.Errorf("canonical hash: parse: %w", err)
	}
	return hashLayer(l, encode)
}

// hashLayer fingerprints decoded settings. A caller that goes on to use the
// settings must hash the same value: decoding the file again can resolve keys
// that differ only in case another way.
func hashLayer(l Layer, encode func(io.Writer, Layer) error) (string, error) {
	var buf bytes.Buffer
	if err := encode(&buf, l); err != nil {
		return "", fmt.Errorf("canonical hash: encode: %w", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// trustHashes returns the deduplicated set of recorded hashes from a
// MetaTrust.
func trustHashes(t MetaTrust) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range t.Hashes {
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// ComputeTrustState evaluates the current TrustState from the on-disk
// hash and the decision recorded for that file.
//
//   - hash == ""                              → file is absent
//   - hash != "", no recorded hashes          → untrusted (first contact)
//   - hash != "", hash in set, decision trusted  → trusted
//   - hash != "", hash in set, decision rejected → rejected
//   - hash != "", hash not in set             → changed (new content)
func ComputeTrustState(hash string, trust MetaTrust) TrustState {
	if hash == "" {
		return TrustAbsent
	}
	hashes := trustHashes(trust)
	if len(hashes) == 0 {
		return TrustUntrusted
	}
	inSet := slices.Contains(hashes, hash)
	if !inSet {
		return TrustChanged
	}
	switch trust.Decision {
	case "trusted":
		return TrustTrusted
	case "rejected":
		return TrustRejected
	default:
		return TrustUntrusted
	}
}

// Approve returns trust with hash added to the approved set. Earlier approvals
// are kept, so switching branches does not ask again about content already
// approved. Rejected hashes are dropped: they must not become approved by a
// decision about different content.
func (t MetaTrust) Approve(hash string, at time.Time) MetaTrust {
	var hashes []string
	if t.Decision == "trusted" {
		hashes = trustHashes(t)
	}
	if !slices.Contains(hashes, hash) {
		hashes = append(hashes, hash)
	}
	return MetaTrust{Hashes: hashes, Decision: "trusted", DecidedAt: at}
}
