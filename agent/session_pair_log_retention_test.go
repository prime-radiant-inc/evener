package agent

// Retention regression for the append/write pair log.
//
// recordTurn stores the live turn in history and its persisted form in the
// pair log, the forms publishFoldTransaction re-appends after a fold's
// compaction markers. Between fold publications that log exists to identify
// the pairs — entry ordinal, recorded model, tombstone state — not to hold
// their forms: the durable transcript already holds every recorded form, and
// the publication reads it back when it rebuilds the rewrite tail. Retaining
// the full forms instead keeps a second transcript-shaped copy of every pair
// since the last compaction fold resident in the session daemon, unbounded
// for a session that never reaches its context window.
//
// This test records real pairs whose persisted forms are far larger than
// their live forms through the real write doors, then requires the retained
// heap to stay near a couple of forms (the writer's serialization buffer)
// rather than all of them. The forms are built in closures so the test's own
// frame cannot pin them, and the measurement is the settled heap after GC,
// not allocation totals: the forms are allocated on either side of the fix,
// and only their retention distinguishes the two.
//
// Not parallel: it measures process-global heap statistics.

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// pairLogRetentionForms is the fixture's pair count. Each pair's persisted
// form is pairLogRetentionFormBytes of text, so a form-retaining pair log
// holds pairLogRetentionForms × pairLogRetentionFormBytes across the
// fixture; a metadata-only log holds a few dozen bytes per pair instead.
const (
	pairLogRetentionForms     = 32
	pairLogRetentionFormBytes = 4 << 20
	pairLogRetentionCeiling   = 16 << 20 // four forms; the form-retaining log measures near 32
)

// settledHeapAlloc returns the process heap after a full collection, with
// the collector run twice so finalizers and sweep debt cannot inflate the
// reading.
func settledHeapAlloc(t *testing.T) uint64 {
	t.Helper()
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func TestPairLogDoesNotRetainPersistedForms(t *testing.T) {
	// Serial: process-global heap statistics.
	stateDir := t.TempDir()
	sess := newSession(t, withDir(stateDir), withConfig(SessionConfig{
		StateDir:      stateDir,
		AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"),
	}))

	baseline := settledHeapAlloc(t)
	for i := range pairLogRetentionForms {
		func() {
			live := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("live-%02d", i)))
			persisted := schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat(
				fmt.Sprintf("private-evidence-%02d-", i), pairLogRetentionFormBytes/22)))
			sess.recordTurn(live, persisted)
		}()
	}
	// Signed: the settled heap can legitimately land below the baseline when
	// unrelated allocations from earlier tests settle between the readings; a
	// negative delta is less retention, which passes the ceiling. A uint64
	// delta would wrap that to near 2^64 and trip the ceiling spuriously.
	retained := int64(settledHeapAlloc(t)) - int64(baseline)
	t.Logf("retained heap across %d %d-byte pairs: %d bytes (ceiling %d)",
		pairLogRetentionForms, pairLogRetentionFormBytes, retained, pairLogRetentionCeiling)
	if retained >= pairLogRetentionCeiling {
		t.Fatalf("retained heap %d bytes exceeds the %d-byte ceiling: the pair log is retaining persisted forms",
			retained, pairLogRetentionCeiling)
	}
}
