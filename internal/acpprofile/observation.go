package acpprofile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// Fingerprint identifies a resolved launch without exposing profile arguments or environment.
func (p Profile) Fingerprint() string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%#v", p)
	if info, err := os.Stat(p.Command); err == nil {
		_, _ = fmt.Fprintf(h, "/%d/%d", info.Size(), info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TurnObservation refers to the profile generation the vendor process actually opened.
// A running owner keeps this identity even if its executable or registration changes.
type TurnObservation struct{ marker string }

func (p Profile) TurnObservation(root string) TurnObservation {
	return TurnObservation{filepath.Join(root, "acp-turn-observations", p.Fingerprint())}
}

func (o TurnObservation) LoginRequired() bool {
	info, err := os.Lstat(o.marker)
	return err == nil && info.IsDir()
}

// RecordLoginRequired stores only the presence of a refusal. Settings observations
// are best effort: a storage failure must never change the outcome of a vendor turn.
func (o TurnObservation) RecordLoginRequired(required bool) {
	if o.marker == "" {
		return
	}
	if required {
		_ = os.MkdirAll(o.marker, 0700)
	} else {
		_ = os.Remove(o.marker)
	}
}
