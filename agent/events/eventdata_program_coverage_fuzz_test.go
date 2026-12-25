//go:build evenerfuzz

package events

import (
	"reflect"
	"testing"
)

// assertEverySealedPayloadHasACase is the completeness guard for
// FuzzEventDataProgram, whose doc claims it "runs every member of the sealed
// event payload set" -- a claim nothing enforced. TurnStartedData and
// ModelRetryData were both absent while that sentence stood.
//
// A literal length assertion cannot catch the next omission: adding a payload
// without adding a row leaves the row count unchanged, so the assertion passes.
// This derives the expected set from the marker methods themselves, so the set
// grows exactly when the sealed set grows.
//
// It is called FROM the fuzz target rather than standing as its own Test.
// This file is behind the evenerfuzz tag, and the gate that builds with that tag
// runs `go test -run '^Fuzz'` (Makefile FUZZ_SEED_REPLAY) -- which selects no
// Test function at all. As a standalone test it could never fail, which is the
// same defect it exists to prevent.
func assertEverySealedPayloadHasACase(t testing.TB) {
	t.Helper()
	covered := map[string]bool{}
	for _, tc := range eventDataProgramCases("x", 1, true) {
		covered[reflect.TypeOf(tc.data).Name()] = true
	}

	var missing []string
	for _, declared := range declaredPayloadKinds(t) {
		if !covered[declared.payload] {
			missing = append(missing, declared.payload)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("%d sealed payload(s) never reach FuzzEventDataProgram: %v\nadd a row to eventDataProgramCases for each", len(missing), missing)
	}
}
