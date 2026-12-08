package hubcore

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// shownFieldMeta is a meta whose every shownMetaFields field is non-zero, so a
// row that drops one of them compares unequal instead of matching at zero.
func shownFieldMeta(id string, updated time.Time) schema.SessionMeta {
	return schema.SessionMeta{
		ID:                   id,
		Name:                 "named " + id,
		OriginalPrompt:       "first prompt " + id,
		ForkLabel:            "branch " + id,
		ParentSessionID:      "02wMz5Txv2enqVTitaig6F",
		IsSubagent:           true,
		Origin:               "test",
		Model:                "model " + id,
		Manager:              true,
		CreatedAt:            time.Unix(1_700_000_000, 0).UTC(),
		UpdatedAt:            updated,
		LastTurnEndedAt:      time.Unix(1_700_000_100, 0).UTC(),
		LastMessage:          "last message " + id,
		TurnCount:            3,
		AcceptedInputTurns:   2,
		ObservedBy:           []string{"observer-" + id},
		WorktreePath:         "/worktree/" + id,
		WorktreeManaged:      true,
		WorktreeRestoreRoot:  "/root/" + id,
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: "/work/" + id, GitBranch: "branch-" + id},
		JobTreeRootSessionID: "02wMz5Txv3JgQc9Xb1LmNp4",
	}
}

// Every field a navigation row shows survives the row projection, so a row
// carrying a shown field's value is the whole answer a non-detail reader needs.
func TestPastRowCarriesEveryShownMetaField(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "project-test-0123456789")
	writeMeta(t, proj, shownFieldMeta(hubtest.SessionID(t), time.Unix(1_700_000_000, 0).UTC()))

	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	rows, entries := idx.Rows(), idx.All()
	if len(rows) != len(entries) {
		t.Fatalf("Rows() returned %d rows, All() returned %d entries", len(rows), len(entries))
	}
	for n := range entries {
		meta := rows[n].Meta()
		metaValue := reflect.ValueOf(&entries[n].Meta).Elem()
		rowValue := reflect.ValueOf(&meta).Elem()
		for _, path := range shownMetaFields {
			index, ok := metaFieldIndex(path)
			if !ok {
				t.Fatalf("shown field %s does not exist on SessionMeta", path)
			}
			want := metaValue.FieldByIndex(index).Interface()
			got := rowValue.FieldByIndex(index).Interface()
			if !reflect.DeepEqual(got, want) {
				t.Errorf("row field %s = %#v, want %#v", path, got, want)
			}
		}
	}
}

// Rows() is the same snapshot as All(), row for row: same order, same identity,
// same state directory, so a reader migrated between the two sees one index.
func TestPastRowsPreserveOrderAndStateDir(t *testing.T) {
	dir := t.TempDir()
	// Two projects, newest-updated first across both, so the order is not a
	// side effect of one project's scan.
	newest, middle, oldest := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	writeMeta(t, hubtest.ProjectDir(t, dir, "alpha"), schema.SessionMeta{ID: oldest, UpdatedAt: time.Unix(1_700_000_000, 0).UTC()})
	writeMeta(t, hubtest.ProjectDir(t, dir, "bravo"), schema.SessionMeta{ID: newest, UpdatedAt: time.Unix(1_700_000_300, 0).UTC()})
	writeMeta(t, hubtest.ProjectDir(t, dir, "bravo"), schema.SessionMeta{ID: middle, UpdatedAt: time.Unix(1_700_000_100, 0).UTC()})

	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	rows, entries := idx.Rows(), idx.All()
	if len(rows) != len(entries) {
		t.Fatalf("Rows() returned %d rows, All() returned %d entries", len(rows), len(entries))
	}
	want := []string{newest, middle, oldest}
	for n := range want {
		if rows[n].ID != want[n] {
			t.Fatalf("Rows()[%d].ID = %q, want %q (rows must come back in the rail order)", n, rows[n].ID, want[n])
		}
		if rows[n].ID != entries[n].ID {
			t.Fatalf("Rows()[%d].ID = %q but All()[%d].ID = %q", n, rows[n].ID, n, entries[n].ID)
		}
		if rows[n].StateDir != entries[n].StateDir {
			t.Fatalf("Rows()[%d].StateDir = %q but All()[%d].StateDir = %q", n, rows[n].StateDir, n, entries[n].StateDir)
		}
		if rows[n].StateDir == "" {
			t.Fatalf("Rows()[%d].StateDir is empty: the row must locate its session", n)
		}
	}
	if got := idx.Len(); got != len(want) {
		t.Fatalf("Len() = %d, want %d", got, len(want))
	}
}
