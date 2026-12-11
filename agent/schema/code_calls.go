package schema

import (
	"encoding/json"
	"sort"

	"primeradiant.com/evener/agent/internal/runetrim"
)

const (
	// MaxCodeCallArgsPreviewBytes caps each nested tool call's ArgsPreview in UTF-8 bytes.
	MaxCodeCallArgsPreviewBytes = 256
	// MaxCodeCallsTurnBytes caps the total serialized JSON size of Turn.CodeCalls.
	MaxCodeCallsTurnBytes = 64 << 10

	codeCallErrorTailCapBytes = 128
)

// BoundCodeCallsEvidence returns a deep-copied, bounded projection of in:
//   - Every CodeToolCallRecord.ArgsPreview is capped to <= MaxCodeCallArgsPreviewBytes UTF-8 bytes.
//   - The serialized JSON of the returned slice is guaranteed <= MaxCodeCallsTurnBytes (64 KiB).
//     When over budget, it strips oldest ArgsPreview and WorkspaceManifest previews first,
//     then drops oldest individual Phases/ToolCalls/AgentCalls/LLMCalls records
//     while incrementing OmittedCalls and preserving header fields.
//
// The input slice and its nested slices are never mutated.
func BoundCodeCallsEvidence(in []CodeCallEvidence) []CodeCallEvidence {
	if len(in) == 0 {
		return nil
	}
	out := CloneCodeCallEvidences(in)
	for i := range out {
		for j := range out[i].ToolCalls {
			out[i].ToolCalls[j].ArgsPreview = runetrim.Cut(out[i].ToolCalls[j].ArgsPreview, MaxCodeCallArgsPreviewBytes)
		}
	}
	if marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes {
		return out
	}

	// Phase 1: strip oldest detail previews (ArgsPreview, WorkspaceManifest, LLM error tails).
	if stripOldestArgsPreviews(out) {
		return out
	}
	for i := range out {
		if out[i].WorkspaceManifest == "" {
			continue
		}
		out[i].WorkspaceManifest = ""
		if marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes {
			return out
		}
	}
	if stripOldestLLMErrorTails(out, codeCallErrorTailCapBytes) {
		return out
	}
	if stripOldestLLMErrorTails(out, 0) {
		return out
	}

	// Phase 2: drop oldest individual records while incrementing OmittedCalls.
	for i := range out {
		if trimOldestSlice(out, i,
			func(e *CodeCallEvidence) []CodePhaseRecord { return e.Phases },
			func(e *CodeCallEvidence, v []CodePhaseRecord) { e.Phases = v },
		) {
			return out
		}
		if trimOldestSlice(out, i,
			func(e *CodeCallEvidence) []CodeToolCallRecord { return e.ToolCalls },
			func(e *CodeCallEvidence, v []CodeToolCallRecord) { e.ToolCalls = v },
		) {
			return out
		}
		if trimOldestSlice(out, i,
			func(e *CodeCallEvidence) []CodeAgentCallRecord { return e.AgentCalls },
			func(e *CodeCallEvidence, v []CodeAgentCallRecord) { e.AgentCalls = v },
		) {
			return out
		}
		if trimOldestSlice(out, i,
			func(e *CodeCallEvidence) []CodeLLMCallRecord { return e.LLMCalls },
			func(e *CodeCallEvidence, v []CodeLLMCallRecord) { e.LLMCalls = v },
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
		out[0].Status = runetrim.Cut(out[0].Status, headerCap)
		out[0].CellID = runetrim.Cut(out[0].CellID, headerCap)
		out[0].WorkspaceGenID = runetrim.Cut(out[0].WorkspaceGenID, headerCap)
		out[0].OuterCallID = runetrim.Cut(out[0].OuterCallID, headerCap)
	}
	return out
}

func stripOldestArgsPreviews(out []CodeCallEvidence) bool {
	for i := range out {
		tc := out[i].ToolCalls
		hasAny := false
		for j := range tc {
			if tc[j].ArgsPreview != "" {
				hasAny = true
				break
			}
		}
		if !hasAny {
			continue
		}
		saved := make([]string, len(tc))
		for j := range tc {
			saved[j] = tc[j].ArgsPreview
			tc[j].ArgsPreview = ""
		}
		if marshaledCodeCallsLen(out) > MaxCodeCallsTurnBytes {
			continue
		}
		k := sort.Search(len(tc), func(m int) bool {
			for j := range tc {
				if j <= m {
					tc[j].ArgsPreview = ""
				} else {
					tc[j].ArgsPreview = saved[j]
				}
			}
			return marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes
		})
		for j := range tc {
			if j <= k {
				tc[j].ArgsPreview = ""
			} else {
				tc[j].ArgsPreview = saved[j]
			}
		}
		return true
	}
	return marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes
}

func stripOldestLLMErrorTails(out []CodeCallEvidence, maxBytes int) bool {
	for i := range out {
		changed := false
		for j := range out[i].LLMCalls {
			if len(out[i].LLMCalls[j].Error) > maxBytes {
				out[i].LLMCalls[j].Error = runetrim.Cut(out[i].LLMCalls[j].Error, maxBytes)
				changed = true
			}
		}
		if changed && marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes {
			return true
		}
	}
	return marshaledCodeCallsLen(out) <= MaxCodeCallsTurnBytes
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
