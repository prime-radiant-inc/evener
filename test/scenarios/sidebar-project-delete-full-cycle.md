# sidebar-project-delete-full-cycle: AppWire project-delete validation, live refusal, deletion, open-pane behavior, and re-creation

**What this covers**: `cmd/evener-hub/project_delete.go`'s full state
machine end to end — path-validated destructive delete, live-session refusal
(AppWire conflict), successful delete plus files removed from disk, what the browser
does when the project whose session it is *showing* is deleted, and that a
deleted project is not silently archived (delete scrubs the archive/favorite
decision rows for that working dir, so a fresh session at the same path comes
back as a normal active project rather than stuck under Archived).

**Surface**: see `docs/developing-evener/agentic-testing.md`, "Driving the web UI",
for the selector map. In `shell/rail/Rail.tsx`, `confirmDelete` handles the
dialog (`:1077-1096`). It calls `shell/rail/actions.ts`'s `deleteProject`
(`:302-318`), which sends `evener/project/delete` and marks deleted sessions
in the browser cache.

**Navigation resource request counts are bounded** (`docs/superpowers/specs/2026-08-25-tree-transport-optimization-design.md`): a project delete triggers at most one AppWire read per affected loaded navigation representation (manifest, catalog page, project root); the idle rail issues zero navigation reads after hydration, and the mutation plus its AppWire notification do not duplicate a resource read.

## Pre-state

- A freshly built `evener hub` on an isolated `$HOME` and a kernel-assigned port
  — the Setup checklist in `docs/developing-evener/agentic-testing.md`. Never a real hub. Build
  the frontend (`make build-web`) before the hub for step 5.
- Three disposable scratch directories, **none of them inside a git repo** (see
  Sharp edges — `identifier.ResolveProject` collapses paths inside one repo to
  its main checkout, which would give two dirs the same project id):
  - `$W` for the invalid-params/conflict/success sequence,
  - `$OTHER`, an existing empty dir used only as a wrong `working_dir`,
  - `$W2` for the open-pane + re-creation sequence.
- Browser authenticated to the test hub, on its own Chrome profile.

## Steps

Steps 1-4 and 6 are **browser-free** and carry every exact assertion. Only step
5 needs a browser.

1. **(a) Path-mismatch guard.** Spawn and let finish a session in `$W`; read
   its project `key` and canonical `working_dir` from the `projects` catalog (see
   Sharp edges on symlink resolution). Then request
   `evener/project/delete {"key":"<key>","workingDir":"$OTHER"}`.
2. **(b) Live refusal.** Do **not** shut the session down. With it still live,
   request `evener/project/delete {"key":"<key>","workingDir":"<real working_dir>"}`.
3. **(c) Successful delete.** Send `thread/shutdown` with `{"ref":"local:$SID"}`, confirm
   the shutdown landed, then repeat step 2's exact AppWire request.
4. **(e) Tree no longer lists it.** Use `evener/navigation/read` with
   `{"representationVersion":3,"resource":"catalog","catalog":"projects"}`.
   Repeat with `archived_projects`. Check `data.entities[].value.key` on both pages.
5. **(d) Open pane, seed decisions, then delete its project.** In `$W2`, spawn
   and let finish a session. Send `thread/shutdown` with
   `{"ref":"local:$SID2"}` and confirm the daemon has stopped. Navigate to
   `/auth/$TOKEN?next=/s/local:$SID2` and confirm the session pane is up.
   Seed both decisions that step 6 checks:
   - Send `evener/favorite/set` with
     `{"kind":"project","id":"<key>","favorited":true}`.
   - Send `evener/archive/set` with
     `{"kind":"project","id":"<key>","archived":true,"workingDir":"<W2 canonical working_dir>"}`.
   Confirm `ok: true` for both. Read the `projects` and `archived_projects`
   catalogs: `$W2` now appears in `archived_projects` with `is_archived: true`
   and `favorite: true`, and its rail row shows `[data-testid="favorite-star"]`
   under the Archived sessions disclosure. Open that disclosure and expand
   the project so the session row is visible. Record the path, then delete the
   project using one of these paths:
   - **Rail:** choose `⋯` → **Delete project…** and confirm **Delete** in the dialog.
   - **Separate client:** send step 3's AppWire request with `$W2`'s key and
     canonical working directory. Confirm `deleted` includes `$SID2`.

   Check the pane, path and rail row once navigation settles. To exercise the
   other path, repeat this step with a fresh session in `$W2`.
   ```javascript
   ({
     port: location.port,
     path: location.pathname,
     railRow: !!document.querySelector('[data-session-ref="local:<SID2>"]'),
   })
   ```
6. **(f) Re-creation is not silent-archive.** Before spawning the replacement
   session, check the isolated hub's `index.db` for both seeded decision rows.
   Both counts must be zero, because a replacement session in the same path
   would auto-unarchive a row that deletion failed to scrub:
   ```bash
   INDEX_DB="$HOME/.local/state/evener/index.db" KEY="<key>" python3 - <<'PY'
   import os, sqlite3
   con = sqlite3.connect(os.environ["INDEX_DB"])
   for table in ("archive", "favorite"):
       count = con.execute(
           f"SELECT COUNT(*) FROM {table} WHERE kind = 'project' AND id = ?",
           (os.environ["KEY"],),
       ).fetchone()[0]
       print(f"{table}={count}")
   con.close()
   PY
   ```
   Expected: `archive=0` and `favorite=0`. Then spawn a brand-new session at
   `$W2`'s exact working dir. Repeat the catalog reads. Check `$W2` is back in
   `projects` with `favorite` absent or false and `is_archived` absent or
   false, and `archived_projects` has no matching entry; in the rail its row
   has no `[data-testid="favorite-star"]`. Use `$W2`'s key from `projects` to
   call `evener/navigation/read` with
   `{"representationVersion":3,"resource":"project","projectKey":"<key>"}`.
   Check `data.entities[].value.ref` for entities of kind `session`.

## Expected

- **Step 1 (exact)**: AppWire error code `-32602` with message
  `"project ID does not match workingDir"` — `$OTHER` exists, so
  `ResolveProject` succeeds and returns a *different* id than the key. Two
  sibling invalid-params messages guard the same class and are worth telling
  apart if you see one: `"resolve project: …"` means the path doesn't exist
  at all, and `"key does not match workingDir"` is the later check — key and
  path agree on an id, but that key names no project in the current tree, or
  the tree's `working_dir` for it differs. Falsify: a success response, or any
  files removed.
- **Step 2 (exact)**:
  AppWire error code `-32013`, message `"project has live sessions"`, and data
  `{"evenerErrorInfo":"conflict","live":["<short id>"]}`; the session's
  `.meta.json` and `.transcript.jsonl` still exist on disk. Falsify: a delete
  going through while a daemon is registered.
- **Step 3 (exact)**: a response with
  `{"deleted":["<SID>"],"skipped":[],"navigation":<receipt>}`, and
  the session's `.meta.json`, `.transcript.jsonl`, and session subdirectory are
  gone — `find "$HOME/.local/state/evener/projects" -name "<SID>*"` (the isolated
  state root from the Setup checklist) returns nothing. Falsify: `deleted`
  empty on a genuine delete, or files surviving a successful response.
- **Step 4 (exact)**: `<key>` absent from both catalog pages.
- **Step 5**: the deleted session disappears from the rail in both cases.
  - **Rail:** the session pane closes, Welcome appears and `location.pathname`
    becomes `/`. `shell/deletedSessionPanes.ts` closes panes for the returned
    IDs (`:32-39`) and changes the URL only if it names one of them (`:54-60`).
  - **Separate client:** the browser keeps the session URL. When the hub
    reports the routed session's location as `gone`, Welcome replaces the
    session pane. `shell/AppShell.tsx` tracks the location (`:551-566`) and
    replaces the pane without rewriting the URL (`:411-415`).
- **Step 6 (exact)**: Before the replacement exists, `index.db` reports
  `archive=0` and `favorite=0` for `$W2`'s project key. After spawning it,
  `$W2`'s key is back in `projects` with `favorite` absent or false,
  `is_archived` absent or false, and only the new session;
  `archived_projects` has no matching entry, and the rail row has no favorite
  star. This is the decision-scrubbing half: after step 5 seeded a real
  archive decision and a real favorite decision, a whole-project delete with
  nothing skipped deletes both decision rows (`project_delete.go`), so the
  same path starts clean rather than inheriting stale "archived" or favorite
  state. Falsify: either decision row still in `index.db` before spawning the
  replacement, the re-created project still landing in `archived_projects`,
  still favorited, or missing from `projects`.

## Cleanup

- Shut down any session still live; delete `$W2`'s project again if you want a
  clean slate.
- Remove all three scratch directories. The delete operation only removes evener's
  own session bookkeeping — it never touches the working directory or any git
  worktrees on disk.
- Kill the hub by the PID you captured and `rm -rf` the run directory (Cleanup
  recipe in `docs/developing-evener/agentic-testing.md`).

## Sharp edges

- **`mktemp -d` gives `/var/folders/…` on macOS; the catalog's `working_dir` is
  symlink-resolved to `/private/var/folders/…`.** Always read `working_dir`
  back from the catalog before putting it in a delete request. A raw shell
  variable produces the *same* invalid-params error as step 1's intentional mismatch, which will
  falsely validate step 1 for the wrong reason unless steps 2/3 separately
  prove the correct value works.
- **Keep the scratch dirs out of any git repo.** `ResolveProject` selects the
  repo's main checkout for a Git project (`identifier/project.go:78-87`), so
  two directories inside one repo resolve to one project id — `$W` and `$OTHER`
  would then agree on the id, and step 1 would take the *later* invalid-params branch
  (`"key does not match workingDir"`) instead of the one it asserts.
- **"Live" means the daemon is registered in the hub's roster, not that a turn
  is running.** A session sitting in `awaiting` still 409s. The predicate is
  `projectSessionLive` (`project_delete.go#projectSessionLive`), which deliberately
  does *not* count a retained crash marker as live (kata 8at6) — a crashed
  session is deletable.
- **The conflict error data's `live` array carries short ids**
  (`hubcore.ShortID`, `project_delete.go`), not full session ids.
  Don't match on the full id.
- **Confirmation is a real in-app dialog, not `window.confirm`.** The row
  menu's `Delete project…` item (`RailRow.tsx:404-405`) opens
  `<Dialog title="Delete project?">` with `Cancel` / `Delete` footer buttons
  (`Rail.tsx:1428-1435`, `role="dialog" aria-modal="true"` from
  `widgets/dialog/OverlayPanel.tsx:294-297`). Stubbing `window.confirm` does
  nothing at all here — there is no native dialog, and a card that stubs it
  will believe it answered a prompt that never appeared.
- **A partially-refused delete is a successful response, not an error.** When a session races
  back to live mid-pass it lands in `skipped` (`{"id":…,"reason":…}`,
  `project_delete.go`) and the rail toasts
  `Deleted N session(s); M could not be removed` (`Rail.tsx:1088-1093`). Read
  both arrays, not just the status code.
- Use a dedicated Chrome profile; the auth cookie is not port-scoped. Keep the
  `location.port` assertion inside every `eval`.
