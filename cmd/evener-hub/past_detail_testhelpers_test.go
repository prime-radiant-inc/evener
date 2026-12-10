package hub

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// pastEntryWithDetail persists meta under dir and returns the index entry for
// it. A detail read loads meta.json from that directory, so the fixture is the
// disk state, not a field on the entry.
func pastEntryWithDetail(t *testing.T, dir string, meta schema.SessionMeta) hubcore.PastEntry {
	t.Helper()
	if meta.ID == "" {
		meta.ID = hubtest.SessionID(t)
	}
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	return hubcore.NewPastEntryFromMeta(meta, dir)
}

// pastThreadMeta is the revision a read handler decodes once per request;
// tests that call the projection seams directly supply it the same way.
func pastThreadMeta(t testing.TB, entry hubcore.PastEntry) schema.SessionMeta {
	t.Helper()
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

// discoverPastThreadSkillsForEntry decodes the entry's stored meta and runs
// cold skill discovery over it, the way a read handler does.
func discoverPastThreadSkillsForEntry(t testing.TB, entry hubcore.PastEntry) pastThreadSkillCatalog {
	t.Helper()
	return discoverPastThreadSkillCatalog(pastThreadMeta(t, entry))
}

// pastEntryWithMeta is pastEntryWithDetail under a fresh temporary state dir.
func pastEntryWithMeta(t *testing.T, meta schema.SessionMeta) hubcore.PastEntry {
	t.Helper()
	return pastEntryWithDetail(t, t.TempDir(), meta)
}

// updatePastDetail loads the entry's on-disk detail, applies mutate, and
// persists it. Row-visible fields are baked into the resident row; everything
// else lives only in meta.json.
func updatePastDetail(t *testing.T, entry hubcore.PastEntry, mutate func(*schema.SessionMeta)) {
	t.Helper()
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	mutate(&meta)
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
}
