package launchconfig

import (
	"errors"
	"io"
	"testing"
)

func TestCanonicalHash_StableAcrossWhitespace(t *testing.T) {
	a := `model = "x"
skills_dirs = ["/a"]
`
	b := `

model = "x"


skills_dirs = ["/a"]
`
	ha, err := CanonicalHashTOML([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	hb, err := CanonicalHashTOML([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Errorf("hash should be whitespace-stable: %q vs %q", ha, hb)
	}
}

func TestCanonicalHash_DetectsSemanticChange(t *testing.T) {
	a := `model = "x"`
	b := `model = "y"`
	ha, _ := CanonicalHashTOML([]byte(a))
	hb, _ := CanonicalHashTOML([]byte(b))
	if ha == hb {
		t.Errorf("hashes should differ for different content")
	}
}

func TestCanonicalHash_DistinguishesExplicitEmptyModelFallbacks(t *testing.T) {
	absent := `model = "openai/gpt-5.2"`
	explicitEmpty := `model = "openai/gpt-5.2"
model_fallbacks = []
`
	ha, err := CanonicalHashTOML([]byte(absent))
	if err != nil {
		t.Fatal(err)
	}
	hb, err := CanonicalHashTOML([]byte(explicitEmpty))
	if err != nil {
		t.Fatal(err)
	}
	if ha == hb {
		t.Fatalf("hashes should differ when model_fallbacks is explicitly empty: %q", ha)
	}
}

func TestComputeTrustState(t *testing.T) {
	// File absent.
	if got := ComputeTrustState("", MetaTrust{}); got != TrustAbsent {
		t.Errorf("absent: got %q, want %q", got, TrustAbsent)
	}
	// File present, no recorded decision → untrusted.
	if got := ComputeTrustState("hash-1", MetaTrust{}); got != TrustUntrusted {
		t.Errorf("untrusted: got %q, want %q", got, TrustUntrusted)
	}
	// File present, hash matches trusted record.
	meta := Meta{Trust: MetaTrust{Hashes: []string{"hash-1"}, Decision: "trusted"}}
	if got := ComputeTrustState("hash-1", meta.Trust); got != TrustTrusted {
		t.Errorf("trusted: got %q, want %q", got, TrustTrusted)
	}
	// File present, hash differs from recorded hash → changed.
	if got := ComputeTrustState("hash-2", meta.Trust); got != TrustChanged {
		t.Errorf("changed: got %q, want %q", got, TrustChanged)
	}
	// File present, explicitly rejected.
	rejected := Meta{Trust: MetaTrust{Hashes: []string{"hash-1"}, Decision: "rejected"}}
	if got := ComputeTrustState("hash-1", rejected.Trust); got != TrustRejected {
		t.Errorf("rejected: got %q, want %q", got, TrustRejected)
	}

	// Multi-hash set: hash-1 and hash-2 both trusted.
	multiTrusted := Meta{Trust: MetaTrust{Hashes: []string{"hash-1", "hash-2"}, Decision: "trusted"}}
	if got := ComputeTrustState("hash-1", multiTrusted.Trust); got != TrustTrusted {
		t.Errorf("multi trusted hash-1: got %q, want %q", got, TrustTrusted)
	}
	if got := ComputeTrustState("hash-2", multiTrusted.Trust); got != TrustTrusted {
		t.Errorf("multi trusted hash-2: got %q, want %q", got, TrustTrusted)
	}
	// Hash not in the set → changed (prompt again).
	if got := ComputeTrustState("hash-3", multiTrusted.Trust); got != TrustChanged {
		t.Errorf("multi changed hash-3: got %q, want %q", got, TrustChanged)
	}
}

func TestCanonicalHashEncodeError(t *testing.T) {
	sentinel := errors.New("encode failed")
	_, err := canonicalHashTOML([]byte("model = \"x\""), func(io.Writer, Layer) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("canonicalHashTOML error = %v, want the encode failure", err)
	}
}

func TestComputeTrustStateUnknownDecision(t *testing.T) {
	meta := Meta{Trust: MetaTrust{Hashes: []string{"hash"}, Decision: "pending"}}
	if got := ComputeTrustState("hash", meta.Trust); got != TrustUntrusted {
		t.Fatalf("ComputeTrustState = %q, want %q", got, TrustUntrusted)
	}
}
