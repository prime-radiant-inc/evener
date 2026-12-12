# Session-search isolation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give only the rebuildable session-search FTS mirror its own SQLite file while every durable past store stays in the configured `past_index_db`.

**Architecture:** Derive `session-search/<durable base>` beside the already-resolved durable path and pass it only to `hubcore.NewPastIndexWithDB`. Archive, favorites, pin sections, session-seen markers, and hub identity keep the durable path. `PastIndex` already rebuilds from session metadata, so the mirror is disposable and needs no migration. Settings reports the mirror path and size.

**Tech Stack:** Go, `database/sql`, `modernc.org/sqlite`, existing `hubcore` stores and test helpers.

**Spec:** `docs/superpowers/specs/2026-12-12-session-search-isolation-design.md`

## Global Constraints

- `past_index_db` and every durable store remain at their configured path with existing content; no move, migration, or deletion.
- Do not reuse the message-search `search.db`.
- Do not change busy timeouts or drop immediate transactions.
- Derive a collision-free `session-search/<durable base>` mirror from the durable path; add no configuration key.
- Settings reports the mirror path and size; the configured durable path stays unchanged.
- Keep production changes within the 60-line budget; use focused tests only.
- TDD: failing test first, then implementation. Commit each task with the session's required provenance trailer.

## Review Focus

- A custom or extensionless `past_index_db` must still get a distinct `session-search/<base>` mirror and keep the durable path unchanged.
- An existing `index.db` that already contains old mirror tables must keep those tables untouched and still serve archive decisions.
- A full rebuild holding the mirror's immediate write lock must not delay or fail an archive write on the durable file.
- Shutdown must close the mirror and durable handles without leaving a writer open.
- Settings path and size must report the mirror, while the configured durable `past_index_db` remains unchanged.

---

### Task 1: Derive the mirror path

**Files:**
- Modify: `cmd/evener-hub/config.go` near `DefaultPastIndexDBPath`
- Test: `cmd/evener-hub/config_test.go`

**Interfaces:**
- Produces: `func sessionSearchDBPath(pastIndexDB string) string`

- [ ] **Step 1: Write the failing path test**

Add to `cmd/evener-hub/config_test.go`:

```go
func TestSessionSearchDBPathUsesMirrorDirectory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pastIndexDB string
		want        string
	}{
		{filepath.Join("state", "index.db"), filepath.Join("state", "session-search", "index.db")},
		{filepath.Join("state", "past.v2.db"), filepath.Join("state", "session-search", "past.v2.db")},
		{filepath.Join("state", "past"), filepath.Join("state", "session-search", "past")},
	}
	for _, tc := range cases {
		if got := sessionSearchDBPath(tc.pastIndexDB); got != tc.want {
			t.Errorf("sessionSearchDBPath(%q) = %q, want %q", tc.pastIndexDB, got, tc.want)
		}
	}
}
```

- [ ] **Step 2: Run the test and confirm it fails**

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 . -run '^TestSessionSearchDBPathUsesMirrorDirectory$' -count=1 -v`

Expected: FAIL with `undefined: sessionSearchDBPath`.

- [ ] **Step 3: Implement the path helper**

Add after `DefaultPastIndexDBPath`:

```go
// sessionSearchDBPath returns the rebuildable session-search mirror for the
// durable past index. One reserved directory keeps every configured durable
// file in the same directory on its own mirror, distinct from message-search
// search.db. The durable file keeps archive, favorites, pins, seen markers and
// peer identity; only the FTS mirror is derived.
func sessionSearchDBPath(pastIndexDB string) string {
	return filepath.Join(filepath.Dir(pastIndexDB), "session-search", filepath.Base(pastIndexDB))
}
```

- [ ] **Step 4: Run the test and confirm it passes**

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 . -run '^TestSessionSearchDBPathUsesMirrorDirectory$' -count=1 -v`

Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/config.go cmd/evener-hub/config_test.go
git commit -m "hub: derive the session-search mirror path" -m "<session provenance trailer>"
```

---

### Task 2: Prove startup isolation under a held mirror lock

**Files:**
- Create: `cmd/evener-hub/hub_startup_stores_test.go`
- Modify: `cmd/evener-hub/hub_startup.go:157,417,784`
- Modify: `cmd/evener-hub/internal/hubcore/config.go:67`
- Modify: `cmd/evener-hub/internal/hubcore/past.go:104-110,1258-1263`
- Modify: `cmd/evener-hub/internal/hubcore/sqlite_dsn.go:7-9,21-24,55-59`
- Modify: `cmd/evener-hub/internal/hubcore/sqlite_dsn_test.go:138-140`

**Interfaces:**
- Consumes: `sessionSearchDBPath`, `r.openStores`, `settingsHubOverview`, `r.archive.Set(source, kind, id string, archived bool, now time.Time)`, `r.archive.Decisions() (map[hubcore.ArchiveKey]bool, error)`
- Produces: `hubRuntime.pastSearchDB string`, `TestOpenStoresIsolatesSessionSearchMirror`, and the test-only helpers `sqliteTableExists`, `sqliteString`

- [ ] **Step 1: Write the failing regression test**

Add `pastSearchDB string` beside `pastIndexDB` in `hubRuntime` so the test can
inspect the resolved path. The field stays unset until Step 3. Then create
`cmd/evener-hub/hub_startup_stores_test.go`:

```go
package hub

import (
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestOpenStoresIsolatesSessionSearchMirror(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	durable := filepath.Join(root, "index.db")
	mirror := sessionSearchDBPath(durable)

	seed, err := sql.Open("sqlite", durable)
	if err != nil {
		t.Fatalf("open seeded durable index: %v", err)
	}
	if _, err := seed.Exec(`CREATE TABLE past_sessions_fts (legacy_marker TEXT)`); err != nil {
		t.Fatalf("create legacy mirror table: %v", err)
	}
	if _, err := seed.Exec(`INSERT INTO past_sessions_fts(legacy_marker) VALUES ('kept')`); err != nil {
		t.Fatalf("seed legacy mirror row: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seeded durable index: %v", err)
	}

	r := &hubRuntime{
		cfg: Config{
			RunDir:      filepath.Join(root, "run"),
			StateGlob:   filepath.Join(root, "states", "*"),
			PastIndexDB: durable,
		},
		hubStateRoot: filepath.Join(root, "hub"),
		stderr:       io.Discard,
	}
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)

	if r.pastIndexDB != durable {
		t.Fatalf("durable past index path = %q, want %q", r.pastIndexDB, durable)
	}
	if r.pastSearchDB != mirror {
		t.Fatalf("session-search mirror path = %q, want %q", r.pastSearchDB, mirror)
	}
	if !sqliteTableExists(t, mirror, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q has no FTS table", mirror)
	}
	if got := sqliteString(t, durable, `SELECT legacy_marker FROM past_sessions_fts`); got != "kept" {
		t.Fatalf("legacy mirror row = %q, want %q", got, "kept")
	}
	overview := settingsHubOverview(hubcore.WebConfig{PastIndexPath: r.pastSearchDB, Past: r.past})
	if overview == nil || overview.Path != tildeHome(mirror) || overview.Size == "" {
		t.Fatalf("settings past index = %+v, want path %q with a size", overview, tildeHome(mirror))
	}

	holder, err := sql.Open("sqlite", "file:"+mirror+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open mirror lock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	tx, err := holder.Begin()
	if err != nil {
		t.Fatalf("begin immediate mirror transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(`UPDATE past_sessions_fts_state SET seq = seq + 1`); err != nil {
		t.Fatalf("hold mirror write lock: %v", err)
	}

	key := hubcore.ArchiveKey{Kind: "session", ID: "during-rebuild"}
	if err := r.archive.Set("", key.Kind, key.ID, true, time.Unix(1, 0)); err != nil {
		t.Fatalf("archive Set while the mirror writer lock is held: %v", err)
	}
	decisions, err := r.archive.Decisions()
	if err != nil {
		t.Fatalf("archive Decisions while the mirror writer lock is held: %v", err)
	}
	if !decisions[key] {
		t.Fatalf("archive decision %+v = false, want true", key)
	}
}

// Add two test-only helpers:
// - sqliteTableExists(t *testing.T, dbPath, table string) bool opens dbPath,
//   queries sqlite_master for type='table' AND name=?, returns false when
//   errors.Is(err, sql.ErrNoRows), and fails on any other error.
// - sqliteString(t *testing.T, dbPath, query string, args ...any) string opens
//   dbPath, runs QueryRow, and returns the scanned string, failing on error.
```

- [ ] **Step 2: Run the test and confirm it fails**

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 . -run '^TestOpenStoresIsolatesSessionSearchMirror$' -count=1 -v`

Expected: FAIL because `pastSearchDB` is empty and startup still writes the
mirror into `past_index_db`, so the derived mirror file has no FTS table.

- [ ] **Step 3: Pass only the mirror path to PastIndex**

In `openStores`, replace:

```go
r.past = hubcore.NewPastIndexWithDB(r.stateGlob, r.pastIndexDB)
```

with:

```go
r.pastSearchDB = sessionSearchDBPath(r.pastIndexDB)
r.past = hubcore.NewPastIndexWithDB(r.stateGlob, r.pastSearchDB)
```

Leave every following store constructor on `r.pastIndexDB`.

In `buildWeb`, change `PastIndexPath: r.pastIndexDB` to
`PastIndexPath: r.pastSearchDB` so `settingsHubOverview` reports the mirror's
path and file size. `PastIndexCount` still comes from `cfg.Past.Len()`.

- [ ] **Step 4: Update the shared-file comments**

In `past.go`, change the token comment to say the token lives in the FTS mirror's own table because the mirror has its own file, separate from the durable `index.db` written by archive/favorite/pin stores. Change the `writeFTSTx` comment to say a concurrent FTS writer can invalidate the read snapshot, rather than archive/favorite/pin writers sharing `index.db`.

In `sqlite_dsn.go`, change `sqliteBusyTimeoutMS` and `sqliteDSN` comments from "every connection sharing index.db" to every connection to a hub state database. Change the `sqliteDSNImmediate` comment to describe a concurrent FTS writer, not archive/favorite/pin writers.

In `sqlite_dsn_test.go`, change the `TestArchiveStoreSetWaitsForConcurrentWriter` comment to say a store write must wait out a concurrent writer's brief lock on the same database, without claiming the FTS rebuild shares that file.

In `internal/hubcore/config.go`, change the `PastIndexPath` comment from the
generic past-index DB to the searchable mirror displayed in settings.

- [ ] **Step 5: Run the new and existing focused tests**

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 . -run '^(TestSessionSearchDBPathUsesMirrorDirectory|TestOpenStoresIsolatesSessionSearchMirror)$' -count=1 -v`

Expected: PASS.

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 ./internal/hubcore -run '^(TestArchiveStoreSetWaitsForConcurrentWriter|TestFTSDeltaRefreshesAPromptBeyondAnUnchangedPrefix)$' -count=1 -v`

Expected: PASS.

Run: `rg -n 'PastIndexPath:\s+r\.pastSearchDB' cmd/evener-hub/hub_startup.go`

Expected: one match in `buildWeb`, so settings reports the mirror path and size.

- [ ] **Step 6: Commit**

```bash
git add cmd/evener-hub/hub_startup.go cmd/evener-hub/hub_startup_stores_test.go cmd/evener-hub/internal/hubcore/config.go cmd/evener-hub/internal/hubcore/past.go cmd/evener-hub/internal/hubcore/sqlite_dsn.go cmd/evener-hub/internal/hubcore/sqlite_dsn_test.go
git commit -m "hub: pin session-search mirror isolation" -m "<session provenance trailer>"
```

---

### Task 3: Document the derived mirror

**Files:**
- Modify: `docs/evener-hub-state.md:65-73`

- [ ] **Step 1: Add the mirror row to the state inventory**

Add after the `search.db` row:

```markdown
| `session-search/` directory beside `past_index_db` | Rebuildable full-text mirror, one file per durable index basename. Copy it with the durable index or omit it and let startup rebuild it. |
```

- [ ] **Step 2: Update the durable-index paragraph**

Keep the existing `past_index_db` preservation rule. Add that the
`session-search/` mirror directory is rebuildable, that its file names match the
durable basenames, and that any mirror tables already present in
`past_index_db` are unread and left in place. Note that Settings → Storage
reports the mirror path and size, while `past_index_db` remains the durable
config path.

- [ ] **Step 3: Check the docs diff**

Run: `git diff --check`

Expected: no output.

- [ ] **Step 4: Commit**

```bash
git add docs/evener-hub-state.md
git commit -m "docs: describe the derived session-search mirror" -m "<session provenance trailer>"
```

---

## Final verification

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 . -run '^(TestSessionSearchDBPathUsesMirrorDirectory|TestOpenStoresIsolatesSessionSearchMirror)$' -count=1`

Run: `cd cmd/evener-hub && GOMAXPROCS=2 go test -p 1 ./internal/hubcore -run '^(TestArchiveStoreSetWaitsForConcurrentWriter|TestFTSDeltaRefreshesAPromptBeyondAnUnchangedPrefix)$' -count=1`

Expected: both commands PASS. Run the repository's normal merge gates before opening a PR.
