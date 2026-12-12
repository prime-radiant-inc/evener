package hubcore

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
)

const (
	cacheRootID = "02wMz5Txv1C3Hut0M8GCeB"
	cacheSubID  = "02wMz5Txv1C3Hut0M8GCeC"
)

// cacheFixture is a projects root with one project holding a root session and
// a subagent of it.
func cacheFixture(t *testing.T) (idx *PastIndex, project string) {
	t.Helper()
	root := t.TempDir()
	project = filepath.Join(root, "projects", "project-x-0123456789")
	if err := os.MkdirAll(schema.SessionsDir(project), 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0).UTC()
	writeMeta(t, project, schema.SessionMeta{ID: cacheRootID, Name: "root", UpdatedAt: base})
	writeMeta(t, project, schema.SessionMeta{
		ID: cacheSubID, Name: "sub", UpdatedAt: base.Add(time.Minute),
		IsSubagent: true, ParentSessionID: cacheRootID, JobTreeRootSessionID: cacheRootID,
	})
	return closeOnCleanup(t, NewPastIndex(filepath.Join(root, "projects", "*"))), project
}

// countRebuildDecodes replaces Rebuild's meta loader with a counting wrapper
// and returns the counter. Rebuild is the only caller while it is installed.
func countRebuildDecodes(t *testing.T) *atomic.Int64 {
	t.Helper()
	var decodes atomic.Int64
	previous := loadSessionMetaForRebuild
	loadSessionMetaForRebuild = func(stateDir, id string) (schema.SessionMeta, error) {
		decodes.Add(1)
		return schema.LoadSessionMeta(stateDir, id)
	}
	t.Cleanup(func() { loadSessionMetaForRebuild = previous })
	return &decodes
}

func metaIdentitiesLen(idx *PastIndex) int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.metaIdentities)
}

// TestRebuildReusesUnchangedRowsWithoutReadingThem is the cache's contract: a
// rebuild over a tree no writer touched decodes nothing and serves the same
// rows. The first rebuild proves the tree is actually read.
func TestRebuildReusesUnchangedRowsWithoutReadingThem(t *testing.T) {
	idx, _ := cacheFixture(t)
	decodes := countRebuildDecodes(t)

	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load(); got != 2 {
		t.Fatalf("first rebuild decoded %d metas, want 2", got)
	}
	before := idx.Rows()
	if got := metaIdentitiesLen(idx); got != 2 {
		t.Fatalf("first rebuild recorded %d identities, want 2", got)
	}

	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load() - 2; got != 0 {
		t.Fatalf("unchanged rebuild decoded %d metas, want 0", got)
	}
	after := idx.Rows()
	if len(after) != len(before) {
		t.Fatalf("unchanged rebuild changed row count: %d -> %d", len(before), len(after))
	}
	for n := range before {
		if before[n].ID != after[n].ID || before[n].Name != after[n].Name {
			t.Fatalf("unchanged rebuild changed row %d: %+v -> %+v", n, before[n], after[n])
		}
	}
}

// TestRebuildDecodesAChangedMeta pins the invalidation side: a rewritten meta
// is decoded on the next rebuild, and its unchanged siblings are not.
func TestRebuildDecodesAChangedMeta(t *testing.T) {
	idx, project := cacheFixture(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	decodes := countRebuildDecodes(t)

	writeMeta(t, project, schema.SessionMeta{
		ID: cacheRootID, Name: "renamed", UpdatedAt: time.Unix(1_700_000_100, 0).UTC(),
	})
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load(); got != 1 {
		t.Fatalf("rebuild after one meta changed decoded %d metas, want 1", got)
	}
	entry, ok := idx.Lookup(cacheRootID)
	if !ok || entry.Row().Name != "renamed" {
		t.Fatalf("changed meta did not land: found=%v name=%q", ok, entry.Row().Name)
	}
}

// TestRebuildDropsARemovedRow pins that a removed meta leaves the index and
// that re-creating it decodes rather than trusting the pruned identity.
func TestRebuildDropsARemovedRow(t *testing.T) {
	idx, project := cacheFixture(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(schema.SessionMetaPath(project, cacheRootID)); err != nil {
		t.Fatal(err)
	}
	fires := 0
	idx.SetOnRootChange(func() { fires++ })
	changed, err := idx.Rebuild()
	if err != nil {
		t.Fatal(err)
	}
	if !changed || fires != 1 {
		t.Fatal("a removed root did not report a root change")
	}
	if _, ok := idx.Lookup(cacheRootID); ok {
		t.Fatal("a removed meta is still indexed")
	}
	if got := metaIdentitiesLen(idx); got != 1 {
		t.Fatalf("cache kept %d identities after a removal, want 1 (the surviving row)", got)
	}

	decodes := countRebuildDecodes(t)
	writeMeta(t, project, schema.SessionMeta{ID: cacheRootID, Name: "back", UpdatedAt: time.Unix(1_700_000_100, 0).UTC()})
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load(); got != 1 {
		t.Fatalf("a re-created meta decoded %d times, want 1 (its old identity must not be trusted)", got)
	}
}

// TestRebuildDecodesAcrossAModeChange pins that the identity includes the
// file mode: a chmod moves no content, but the cached row is not reused.
func TestRebuildDecodesAcrossAModeChange(t *testing.T) {
	idx, project := cacheFixture(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	path := schema.SessionMetaPath(project, cacheRootID)
	// Toggle the owner execute bit from whatever mode the fixture's umask
	// produced: chmod to a fixed mode is a no-op when the umask already created
	// that mode, which would leave the identity unchanged and the test's
	// premise untested.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, before.Mode().Perm()|0o100); err != nil {
		t.Fatal(err)
	}
	decodes := countRebuildDecodes(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load(); got != 1 {
		t.Fatalf("rebuild after a chmod decoded %d metas, want 1", got)
	}
}

// TestRebuildFailedListingRecordsNothing pins that a project whose listing
// fails contributes no trusted identities: the rows drop (existing discipline),
// coverage stays false, and the next successful scan decodes every meta again.
func TestRebuildFailedListingRecordsNothing(t *testing.T) {
	testperm.RequireUnreadablePathEnforced(t)
	idx, project := cacheFixture(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	sessions := schema.SessionsDir(project)
	if err := os.Chmod(sessions, 0o311); err != nil {
		t.Skipf("chmod: %v", err)
	}
	defer func() { _ = os.Chmod(sessions, 0o755) }()

	out := captureSkipReport(t, func() {
		if _, err := idx.Rebuild(); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
	})
	if !strings.Contains(out, sessions) {
		t.Fatalf("the failed listing was not reported:\n%s", out)
	}
	if idx.RebuildCoveredTree() {
		t.Fatal("a rebuild whose listing failed reported the tree covered")
	}
	if got := metaIdentitiesLen(idx); got != 0 {
		t.Fatalf("a failed listing left %d trusted identities, want 0", got)
	}
	if all := idx.All(); len(all) != 0 {
		t.Fatalf("a skipped project left %d rows indexed, want 0", len(all))
	}

	if err := os.Chmod(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	decodes := countRebuildDecodes(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := decodes.Load(); got != 2 {
		t.Fatalf("the first rebuild after a failed listing decoded %d metas, want 2", got)
	}
	if !idx.RebuildCoveredTree() {
		t.Fatal("the restored rebuild did not cover the tree")
	}
}

// TestRebuildDoesNotCacheAStatThatMovedDuringTheRead pins the torn-read guard:
// when the file is replaced while its meta is being read, the identity taken
// after the read differs from the listing, so the row is never memoized and
// the next rebuild re-reads the new content.
func TestRebuildDoesNotCacheAStatThatMovedDuringTheRead(t *testing.T) {
	idx, _ := cacheFixture(t)
	previous := loadSessionMetaForRebuild
	var loads atomic.Int64
	var rewritten atomic.Bool
	loadSessionMetaForRebuild = func(stateDir, id string) (schema.SessionMeta, error) {
		loads.Add(1)
		meta, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			return meta, err
		}
		if id == cacheRootID && rewritten.CompareAndSwap(false, true) {
			meta.Name = "written during the read"
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				return schema.SessionMeta{}, err
			}
		}
		return meta, nil
	}
	t.Cleanup(func() { loadSessionMetaForRebuild = previous })

	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	// Only the untouched subagent's identity may be recorded; the root moved
	// across its own read.
	if got := metaIdentitiesLen(idx); got != 1 {
		t.Fatalf("a meta that moved during its read was recorded (%d identities)", got)
	}

	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	entry, ok := idx.Lookup(cacheRootID)
	if !ok || entry.Row().Name != "written during the read" {
		t.Fatalf("the next rebuild trusted a moved identity: found=%v name=%q", ok, entry.Row().Name)
	}
	if got := loads.Load(); got != 3 {
		t.Fatalf("decodes = %d, want 3 (the subagent once, the moved meta twice)", got)
	}
}

// TestRebuildUnchangedKeepsRootFingerprintAndSignal is the design's payoff:
// an unchanged rebuild reuses every row, so the root fingerprint holds, the
// root hook does not fire, and navigation keeps its retained snapshot.
func TestRebuildUnchangedKeepsRootFingerprintAndSignal(t *testing.T) {
	idx, _ := cacheFixture(t)
	if _, err := idx.Rebuild(); err != nil {
		t.Fatal(err)
	}
	var fires int
	idx.SetOnRootChange(func() { fires++ })
	idx.mu.RLock()
	before := idx.rootFingerprint
	idx.mu.RUnlock()
	decodes := countRebuildDecodes(t)

	changed, err := idx.Rebuild()
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("an unchanged rebuild reported a root change")
	}
	if fires != 0 {
		t.Fatalf("unchanged rebuild fired the root hook %d times, want 0", fires)
	}
	idx.mu.RLock()
	after := idx.rootFingerprint
	idx.mu.RUnlock()
	if after != before {
		t.Fatalf("unchanged rebuild moved the root fingerprint: %d -> %d", before, after)
	}
	if got := decodes.Load(); got != 0 {
		t.Fatalf("unchanged rebuild decoded %d metas, want 0", got)
	}
}
