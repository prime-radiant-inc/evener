package hubcore

import (
	"encoding/binary"
	"hash/fnv"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// rootFingerprintOfRows materializes rows and folds them: the reference the
// streamed rootFingerprint must reproduce field for field, byte for byte.
func rootFingerprintOfRows(rows []PastRow) uint64 {
	roots := fnv.New64a()
	var subagents uint64
	for n := range rows {
		r := &rows[n]
		if r.IsSubagent {
			h := fnv.New64a()
			writeHashString(h, r.ID)
			writeHashString(h, r.ParentSessionID)
			writeHashString(h, r.JobTreeRootSessionID)
			subagents += h.Sum64()
			continue
		}
		meta := r.Meta()
		v := reflect.ValueOf(&meta).Elem()
		writeHashString(roots, r.ID)
		for _, index := range shownMetaFieldIndexes {
			writeHashValue(roots, v.FieldByIndex(index))
		}
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], subagents)
	_, _ = roots.Write(b[:])
	return roots.Sum64()
}

// TestRootFingerprintStreamsTheMaterializedDigest pins that publishing the
// index hashes the same values as the materialized row projection: the
// streaming change must not move the digest, or every publish would look like
// a navigation change.
func TestRootFingerprintStreamsTheMaterializedDigest(t *testing.T) {
	base := time.Unix(1_700_000_000, 123456789).UTC()
	entries := []PastEntry{
		{row: rowFromMeta(schema.SessionMeta{
			ID: "root-a", Name: "root a", OriginalPrompt: "prompt a", ForkLabel: "fork",
			CreatedAt: base, UpdatedAt: base.Add(time.Minute), NameUpdatedAt: base,
			TurnCount: 3, AcceptedInputTurns: 2, Model: "model", LastMessage: "last",
			LastTurnEndedAt: base, Manager: true, MCPToolsEnabled: true,
			ObservedBy: []string{"observer-b", "observer-c"}, Origin: "test",
			WorktreePath: "/work/wt", WorktreeManaged: true, WorktreeRestoreRoot: "/work",
			ProjectDir:           "/work",
			EnvInfo:              schema.EnvironmentInfo{WorkingDir: "/work", GitBranch: "main"},
			JobTreeRootSessionID: "root-a",
		})},
		{row: rowFromMeta(schema.SessionMeta{
			ID: "root-b", Name: "root b", CreatedAt: base.Add(time.Second),
			UpdatedAt: base.Add(2 * time.Second),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/other", GitBranch: "topic"},
		})},
		{row: rowFromMeta(schema.SessionMeta{
			ID: "sub-a", Name: "sub a", IsSubagent: true,
			ParentSessionID: "root-a", JobTreeRootSessionID: "root-a",
			UpdatedAt: base.Add(3 * time.Second),
		})},
	}
	if got, want := rootFingerprint(entries), rootFingerprintOfRows(pastRows(entries)); got != want {
		t.Fatalf("streamed root fingerprint = %d, materialized path = %d", got, want)
	}

	// A subagent identity change must move both paths identically.
	entries[2].row.ParentSessionID = "root-b"
	if got, want := rootFingerprint(entries), rootFingerprintOfRows(pastRows(entries)); got != want {
		t.Fatalf("streamed root fingerprint after a subagent move = %d, materialized path = %d", got, want)
	}
}
