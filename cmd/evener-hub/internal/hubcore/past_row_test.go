package hubcore

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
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
		ProjectManager:       true,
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
		EnvInfo:              schema.EnvironmentInfo{WorkingDir: "/work/" + id, GitBranch: "branch-" + id, GitOriginURL: "git@github.com:owner/repo.git"},
		JobTreeRootSessionID: "02wMz5Txv3JgQc9Xb1LmNp4",
	}
}

// Every field a navigation row shows survives the row projection, so a row
// carrying a shown field's value is the whole answer a non-detail reader needs.
func TestPastRowCarriesEveryShownMetaField(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "project-test-0123456789")
	wantMeta := shownFieldMeta(hubtest.SessionID(t), time.Unix(1_700_000_000, 0).UTC())
	writeMeta(t, proj, wantMeta)

	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	rows, entries := idx.Rows(), idx.All()
	if len(rows) != len(entries) {
		t.Fatalf("Rows() returned %d rows, All() returned %d entries", len(rows), len(entries))
	}
	for n := range entries {
		meta := rows[n].Meta()
		metaValue := reflect.ValueOf(&wantMeta).Elem()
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

// Rows() is the same snapshot as All(), row for row: same order and identity,
// so a reader migrated between the two sees one index. The state directory is
// the entry's locator, not a display field, and every entry still carries it.
func TestPastRowsPreserveOrderAndStateDir(t *testing.T) {
	dir := t.TempDir()
	// Two projects, newest-updated first across both, so the order is not a
	// side effect of one project's scan.
	newest, middle, oldest := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	writeMeta(t, hubtest.ProjectDir(t, dir, "alpha"), schema.SessionMeta{ID: oldest, UpdatedAt: time.Unix(1_700_000_000, 0).UTC()})
	writeMeta(t, hubtest.ProjectDir(t, dir, "bravo"), schema.SessionMeta{ID: newest, UpdatedAt: time.Unix(1_700_000_300, 0).UTC()})
	writeMeta(t, hubtest.ProjectDir(t, dir, "bravo"), schema.SessionMeta{ID: middle, UpdatedAt: time.Unix(1_700_000_100, 0).UTC()})

	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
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
		if rows[n].ID != entries[n].Row().ID {
			t.Fatalf("Rows()[%d].ID = %q but All()[%d].Row().ID = %q", n, rows[n].ID, n, entries[n].Row().ID)
		}
		if entries[n].StateDir == "" {
			t.Fatalf("All()[%d].StateDir is empty: the entry must locate its session", n)
		}
	}
	if got := idx.Len(); got != len(want) {
		t.Fatalf("Len() = %d, want %d", got, len(want))
	}
}

// TestSlimRowsDoNotRetainDetailFields pins the storage shape: the index keeps a
// resident row plus the locator, never a decoded detail field. The FTS baseline
// is the same slice, so checking the stored and published types covers both
// copies a rebuild leaves reachable.
func TestSlimRowsDoNotRetainDetailFields(t *testing.T) {
	resident := []string{
		"ID", "CreatedAt", "UpdatedAt", "NameUpdatedAt", "Revision", "Name",
		"PromptPrefix", "ForkLabel", "IsSubagent", "WorkspaceRef", "ParentSessionID",
		"JobTreeRootSessionID", "Origin", "Model", "ProfileID", "ACPHarness",
		"Manager", "ProjectManager", "MCPToolsEnabled", "LastMessage", "LastTurnEndedAt", "TurnCount",
		"AcceptedInputTurns", "ObservedBy", "WorkingDir", "GitBranch", "GitOriginURL",
		"WorktreePath", "WorktreeManaged", "WorktreeRestoreRoot", "ScratchTempDir",
		"ScratchTreeRootID", "ScratchDirSessionID",
	}
	want := make(map[string]bool, len(resident))
	for _, name := range resident {
		want[name] = true
	}
	rowType := reflect.TypeFor[PastRow]()
	for f := range rowType.Fields() {
		if !want[f.Name] {
			t.Errorf("PastRow.%s is not resident: the index must load it on demand", f.Name)
		}
	}
	for _, name := range resident {
		if _, ok := rowType.FieldByName(name); !ok {
			t.Errorf("PastRow.%s is missing: a resident reader would have to decode meta.json", name)
		}
	}
	entryType := reflect.TypeFor[PastEntry]()
	if _, ok := entryType.FieldByName("Meta"); ok {
		t.Error("PastEntry still stores a full SessionMeta: the index retains every detail field")
	}

	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "slim")
	id := hubtest.SessionID(t)
	writeMeta(t, proj, schema.SessionMeta{
		ID:        id,
		Name:      "slim row",
		Revision:  1,
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		Config: schema.ConfigSnapshot{
			SkillsDirs: []string{strings.Repeat("s", 512)},
			PluginDirs: []string{strings.Repeat("p", 512)},
		},
		Goal:                     &schema.GoalSnapshot{Objective: strings.Repeat("g", 512), Status: "active"},
		HumanNote:                strings.Repeat("h", 512),
		LaunchSystemPrompt:       strings.Repeat("l", 512),
		TurnBudgetWarningEmitted: true,
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(dir, "*"), filepath.Join(dir, "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	idx.ftsMu.Lock()
	published := idx.published
	idx.ftsMu.Unlock()
	if len(published) != 1 {
		t.Fatalf("FTS published baseline holds %d entries, want 1", len(published))
	}
	// The published baseline holds the slim entry: the resident row the index
	// serves, with no detail beside it. Anything else would mean detail rides
	// along in the baseline.
	if published[0].Row().ID != id || published[0].Row().Name != "slim row" {
		t.Fatalf("FTS published baseline holds %+v, want the slim row for %s", published[0].row, id)
	}
}

// TestFTSPublishBaselineSharesRows pins that the delta baseline is the same
// row slice the index serves, and that a second identical rebuild writes
// nothing new to the mirror.
func TestFTSPublishBaselineSharesRows(t *testing.T) {
	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "fts")
	base := time.Unix(1_700_000_000, 0).UTC()
	for n, name := range []string{"alpha", "bravo", "charlie"} {
		writeMeta(t, proj, schema.SessionMeta{
			ID:             hubtest.SessionID(t),
			Name:           name,
			OriginalPrompt: "prompt " + name,
			UpdatedAt:      base.Add(time.Duration(n) * time.Minute),
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/work/" + name},
		})
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(dir, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	idx.ftsMu.Lock()
	published := append([]PastEntry(nil), idx.published...)
	idx.ftsMu.Unlock()
	if len(published) != idx.Len() {
		t.Fatalf("published baseline holds %d rows, index holds %d", len(published), idx.Len())
	}
	before := readFTSContent(t, dbPath)
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("second Rebuild: %v", err)
	}
	after := readFTSContent(t, dbPath)
	if before != after {
		t.Fatalf("an identical rebuild changed the FTS table:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestFTSSearchRepairSharesRows pins that a search-triggered FTS repair
// installs the indexed row slice as its delta baseline. A repair that publishes
// a copy keeps a second full row slice resident until the next publish.
func TestFTSSearchRepairSharesRows(t *testing.T) {
	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "fts-repair")
	writeMeta(t, proj, schema.SessionMeta{
		ID:             hubtest.SessionID(t),
		Name:           "alpha",
		OriginalPrompt: "prompt alpha",
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/work/alpha"},
	})
	dbPath := filepath.Join(dir, "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(dir, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	// A stale mirror is what Search repairs through ensureFTSFresh.
	idx.mu.Lock()
	idx.fts = false
	idx.mu.Unlock()
	if got := idx.Search("alpha", 10, 0); len(got) == 0 {
		t.Fatalf("Search after staleness returned no match")
	}
	idx.ftsMu.Lock()
	idx.mu.RLock()
	shared := len(idx.published) > 0 && len(idx.all) > 0 && &idx.published[0] == &idx.all[0]
	published, installed := len(idx.published), len(idx.all)
	idx.mu.RUnlock()
	idx.ftsMu.Unlock()
	if published != installed {
		t.Fatalf("repair baseline holds %d rows, index holds %d", published, installed)
	}
	if !shared {
		t.Fatalf("the search repair's baseline is a copy of the installed rows, not the slice itself")
	}
}

// readFTSContent renders the mirror's rows, so a test can compare the table
// across two publishes without depending on SQLite's internal layout.
func readFTSContent(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT id, name, original_prompt, working_dir, state_dir, sort_rank FROM past_sessions_fts ORDER BY id`)
	if err != nil {
		t.Fatalf("query FTS: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out strings.Builder
	for rows.Next() {
		var id, name, prompt, dir, stateDir string
		var rank int
		if err := rows.Scan(&id, &name, &prompt, &dir, &stateDir, &rank); err != nil {
			t.Fatalf("scan FTS row: %v", err)
		}
		out.WriteString(strings.Join([]string{id, name, prompt, dir, stateDir}, "\x00"))
		out.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read FTS rows: %v", err)
	}
	return out.String()
}

// TestMetaForLoadsTheOnDiskRevision pins the detail seam: a detail read serves
// the file it reads, while the index keeps serving the revision it indexed
// until the next refresh folds the newer one.
func TestMetaForLoadsTheOnDiskRevision(t *testing.T) {
	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "revision")
	id := hubtest.SessionID(t)
	base := time.Unix(1_700_000_000, 0).UTC()
	writeMeta(t, proj, schema.SessionMeta{ID: id, Name: "indexed", Revision: 1, UpdatedAt: base})
	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	entry, ok := idx.Find(id)
	if !ok {
		t.Fatal("indexed entry not found")
	}
	writeMeta(t, proj, schema.SessionMeta{ID: id, Name: "renamed", Revision: 2, UpdatedAt: base.Add(time.Minute)})
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatalf("MetaFor: %v", err)
	}
	if meta.Name != "renamed" || meta.Revision != 2 {
		t.Fatalf("MetaFor = name %q revision %d, want the on-disk name %q revision 2", meta.Name, meta.Revision, "renamed")
	}
	again, ok := idx.Find(id)
	if !ok {
		t.Fatal("indexed entry disappeared")
	}
	if row := again.Row(); row.Name != "indexed" || row.Revision != 1 {
		t.Fatalf("indexed row = name %q revision %d, want the indexed name %q revision 1", row.Name, row.Revision, "indexed")
	}
}

// TestMetaForDoesNotHoldTheIndexLock pins that a detail read is disk I/O on the
// caller's goroutine: while one is blocked, the index still serves its rows and
// finishes a rebuild.
func TestMetaForDoesNotHoldTheIndexLock(t *testing.T) {
	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "lockfree")
	id := hubtest.SessionID(t)
	writeMeta(t, proj, schema.SessionMeta{ID: id, Name: "lockfree", UpdatedAt: time.Unix(1_700_000_000, 0).UTC()})
	idx := closeOnCleanup(t, NewPastIndex(filepath.Join(dir, "*")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	entry, ok := idx.Find(id)
	if !ok {
		t.Fatal("indexed entry not found")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	restore := SetSessionMetaLoaderForTest(func(stateDir, sessionID string) (schema.SessionMeta, error) {
		close(entered)
		<-release
		return schema.SessionMeta{}, nil
	})
	defer restore()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = entry.MetaFor()
	}()
	<-entered

	indexDone := make(chan struct{})
	go func() {
		defer close(indexDone)
		if len(idx.Rows()) != 1 || idx.Len() != 1 {
			t.Error("the index did not serve its rows while a detail load was blocked")
		}
		if _, err := idx.RebuildContext(context.Background()); err != nil {
			t.Errorf("Rebuild while a detail load was blocked: %v", err)
		}
	}()
	select {
	case <-indexDone:
	case <-time.After(10 * time.Second):
		t.Fatal("index work blocked behind a detail load: MetaFor holds the index lock")
	}
	close(release)
	<-done
}

// An incremental publish (rename, fold, eviction) hands the FTS baseline the
// slice the index installed, so a mutation never leaves two complete row
// arrays resident. The delta path only needs the previous snapshot to stay
// immutable, and every install allocates a fresh slice.
func TestFTSPublishBaselineSharesTheInstalledSlice(t *testing.T) {
	dir := t.TempDir()
	proj := hubtest.ProjectDir(t, dir, "share")
	base := time.Unix(1_700_000_000, 0).UTC()
	id := hubtest.SessionID(t)
	writeMeta(t, proj, schema.SessionMeta{
		ID:             id,
		Name:           "before",
		OriginalPrompt: "prompt",
		UpdatedAt:      base,
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/work/share"},
	})
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(dir, "*"), filepath.Join(dir, "index.db")))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	before, ok := idx.Find(id)
	if !ok {
		t.Fatal("indexed session missing")
	}
	renamed := before.Row().Meta()
	renamed.Name = "after"
	renamed.UpdatedAt = base.Add(time.Minute)
	// UpdateMeta's bool reports the root-change signal contract, not whether it
	// applied the row; assert the applied row instead.
	idx.UpdateMeta(id, renamed)
	if after, ok := idx.Find(id); !ok || after.Row().Name != "after" {
		t.Fatalf("UpdateMeta did not apply the rename: %+v", after.row)
	}
	if before.Row().Name != "before" {
		t.Fatal("rename mutated an earlier snapshot")
	}
	rows := pastRows([]PastEntry{before, {}})
	rows[0].Name = "edited"
	if before.Row().Name != "before" || !reflect.DeepEqual(rows[1], PastRow{}) {
		t.Fatal("row projection changed the snapshot or filled a missing row")
	}

	idx.mu.RLock()
	installed := idx.all
	idx.mu.RUnlock()
	idx.ftsMu.Lock()
	published := idx.published
	idx.ftsMu.Unlock()
	if len(installed) == 0 || len(published) != len(installed) {
		t.Fatalf("published baseline holds %d rows, index holds %d", len(published), len(installed))
	}
	if &published[0] != &installed[0] {
		t.Fatalf("baseline is a second copy of the rows, not the installed slice")
	}
}

// The scratch doc route serves a stopped session whose metadata file cannot be
// read from the resident row's scratch identity: the tree and owner it records
// decide which directory the session may be served, so they live beside the
// recorded scratch base.
func TestRowRetainsScratchIdentity(t *testing.T) {
	meta := schema.SessionMeta{
		ID:                  hubtest.SessionID(t),
		IsSubagent:          true,
		ScratchTempDir:      "/tmp/scratch-base",
		ScratchTreeRootID:   hubtest.SessionID(t),
		ScratchDirSessionID: hubtest.SessionID(t),
	}
	row := rowFromMeta(meta)
	rendered := row.Meta()
	if rendered.ScratchTreeRootID != meta.ScratchTreeRootID || rendered.ScratchDirSessionID != meta.ScratchDirSessionID {
		t.Fatalf("resident row renders scratch identity (%q, %q), want (%q, %q)",
			rendered.ScratchTreeRootID, rendered.ScratchDirSessionID,
			meta.ScratchTreeRootID, meta.ScratchDirSessionID)
	}
}
