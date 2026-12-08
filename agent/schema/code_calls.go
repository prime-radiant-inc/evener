package schema

import (
	"encoding/json"
	"sort"
	"unicode/utf8"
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
		if trimOldestSlice(out, i,
			func(e *CodeCallEvidence) []CodePhaseRecord { return e.Phases },
			func(e *CodeCallEvidence, v []CodePhaseRecord) { e.Phases = v },
		) {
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
		out[0].Status = truncateUTF8Bytes(out[0].Status, headerCap)
		out[0].CellID = truncateUTF8Bytes(out[0].CellID, headerCap)
		out[0].WorkspaceGenID = truncateUTF8Bytes(out[0].WorkspaceGenID, headerCap)
		out[0].OuterCallID = truncateUTF8Bytes(out[0].OuterCallID, headerCap)
	}
	return out
}

func trimOldestSlice[T any](out []CodeCallEvidence, idx int, get func(*CodeCallEvidence) []T, set func(*CodeCallEvidence, []T)) bool {
	orig := get(&out[idx])
	if len(orig) == 0 {
		return false
	}
	origOmitted := out[idx].OmittedCalls
	set(&out[idx], nil)
	out[idx].OmittedCalls = origOmitted + len(orig)
	if marshaledCodeCallsLen(out) > MaxCodeCallsTurnBytes {
		return false
	}
	k := sort.Search(len(orig), func(m int) bool {
		drop := m + 1
		set(&out[idx], orig[drop:])
		out[idx].OmittedCalls = origOmitted + drop
		return marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes
	}) + 1
	if k >= len(orig) {
		set(&out[idx], nil)
		out[idx].OmittedCalls = origOmitted + len(orig)
	} else {
		set(&out[idx], orig[k:])
		out[idx].OmittedCalls = origOmitted + k
	}
	return true
}

func marshaledCodeCallsLen(v []CodeCallEvidence) int {
	b, err := json.Marshal(v)
	if err != nil {
		return MaxCodeCallsTurnBytes + 1
	}
	return len(b)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
