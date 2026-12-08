package schema

import (
	"encoding/json"
	"sort"

	"primeradiant.com/evener/agent/internal/runetrim"
)

const (
	// MaxCodeCallsTurnBytes caps the total serialized JSON size of Turn.CodeCalls.
	MaxCodeCallsTurnBytes = 64 << 10
)

// BoundCodeCallsEvidence returns a deep-copied, bounded projection of in whose
// serialized JSON is guaranteed <= MaxCodeCallsTurnBytes (64 KiB). When over
// budget, it clears WorkspaceManifest previews first, then drops oldest Phases
// while incrementing OmittedCalls and preserving header fields.
//
// The input slice and its nested slices are never mutated.
func BoundCodeCallsEvidence(in []CodeCallEvidence) []CodeCallEvidence {
	if len(in) == 0 {
		return nil
	}
	out := CloneCodeCallEvidences(in)
	if marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes {
		return out
	}

	// Phase 1: strip oldest WorkspaceManifest previews.
	for i := range out {
		if out[i].WorkspaceManifest == "" {
			continue
		}
		out[i].WorkspaceManifest = ""
		if marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes {
			return out
		}
	}

	// Phase 2: drop oldest individual phase records while incrementing OmittedCalls.
	for i := range out {
		if trimOldestPhases(out, i) {
			return out
		}
	}

	// Phase 3: extreme fallback if header records alone exceed MaxCodeCallsTurnBytes.
	for len(out) > 1 && marshaledCodeCallsLen(out) > MaxCodeCallsTurnBytes {
		dropped := 1 + out[0].OmittedCalls
		out = out[1:]
		out[0].OmittedCalls += dropped
	}
	if len(out) == 1 && marshaledCodeCallsLen(out) > MaxCodeCallsTurnBytes {
		const headerCap = 1024
		out[0].Status = runetrim.Cut(out[0].Status, headerCap)
		out[0].CellID = runetrim.Cut(out[0].CellID, headerCap)
		out[0].WorkspaceGenID = runetrim.Cut(out[0].WorkspaceGenID, headerCap)
		out[0].OuterCallID = runetrim.Cut(out[0].OuterCallID, headerCap)
	}
	return out
}

func trimOldestPhases(out []CodeCallEvidence, idx int) bool {
	orig := out[idx].Phases
	if len(orig) == 0 {
		return false
	}
	origOmitted := out[idx].OmittedCalls
	out[idx].Phases = nil
	out[idx].OmittedCalls = origOmitted + len(orig)
	if marshaledCodeCallsLen(out) > MaxCodeCallsTurnBytes {
		return false
	}
	k := sort.Search(len(orig), func(m int) bool {
		drop := m + 1
		out[idx].Phases = orig[drop:]
		out[idx].OmittedCalls = origOmitted + drop
		return marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes
	}) + 1
	if k >= len(orig) {
		out[idx].Phases = nil
		out[idx].OmittedCalls = origOmitted + len(orig)
	} else {
		out[idx].Phases = orig[k:]
		out[idx].OmittedCalls = origOmitted + k
	}
	return true
}

type jsonByteCounter int

func (c *jsonByteCounter) Write(p []byte) (int, error) {
	*c += jsonByteCounter(len(p))
	return len(p), nil
}

func marshaledCodeCallsLen(v []CodeCallEvidence) int {
	var n jsonByteCounter
	if err := json.NewEncoder(&n).Encode(v); err != nil {
		return MaxCodeCallsTurnBytes + 1
	}
	// json.Encoder.Encode appends one trailing '\n' that json.Marshal omits.
	return max(int(n)-1, 0)
}
