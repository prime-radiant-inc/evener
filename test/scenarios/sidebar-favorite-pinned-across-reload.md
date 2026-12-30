# sidebar-favorite-pinned-across-reload: named pinned session sections survive reloads, reuse hidden empties, and leave project favorites unchanged

**What this covers**: the named-section replacement for session favorites: AppWire `evener/session-pin/assign`, `evener/session-pin/unpin`, `evener/pin-section/rename`, and `evener/pin-section/delete`, plus the navigation manifest, pin-catalog, pin-section, and location resources. It proves the sidebar is driven by durable server state, not optimistic client state, across typed mutations and hard reloads.

**Surface**: see `docs/developing-evener/agentic-testing.md`, especially the setup checklist and the reminder that every `eval` must assert the scenario hub's own `location.port`. Use a **fresh Hub state directory** and a **dedicated Chrome profile** for this scenario only. Never reuse Jesse's real hub, real `$HOME`, or any fixed host port from another run.

Select **All** in Sessions and clear the filter. A session row is addressed by `[data-session-ref="local:<SID>"]`. Section headings are top-level disclosure buttons named by the section title. The row menu offers **Unpin** for a pinned session and **Pin this session…** otherwise. The picker lists durable sections from the AppWire `pin_catalog`, including hidden empties.

## Pre-state

1. Follow `docs/developing-evener/agentic-testing.md`'s isolated setup exactly:
   - `run=$(mktemp -d -t evener-e2e-XXXXXX)`
   - `make build-web`
   - build fresh `evener hub` and `evener` binaries into `$run`
   - `. scripts/lib/e2e-lib.sh; e2e_isolate_home "$run"`
   - start `"$run/evener" hub -addr 127.0.0.1:0 -evener "$run/evener" 2>"$run/hub.log" &`
   - derive `PORT` from the hub log, set `HUB=http://127.0.0.1:$PORT`, read `TOKEN`
2. Create a **dedicated Chrome profile** under the same run dir, for example `PROFILE="$run/chrome-profile"`.
3. Prepare at least three top-level local sessions plus one project row:
   - `local:<SID_A>` and `local:<SID_B>`: ordinary ended or idle top-level sessions that can be pinned.
   - `local:<SID_C>`: another top-level session used to reopen the picker after a section becomes hidden.
   - one visible project row whose favorite star/menu behavior can still be toggled.
4. Browser-auth to the test hub with a fresh top-level navigation to `/auth/$TOKEN?next=/` using that dedicated profile.
5. Keep an authenticated AppWire connection open using the direct-driving recipe in `docs/developing-evener/agentic-testing.md`. Match responses by request ID because notifications can arrive between them.

6. Record the expected hub port once for later `eval` checks:

```bash
EXPECTED_PORT="$PORT"
   STATE="$HOME/.local/state/evener"
INDEX_DB="$STATE/index.db"
```

## Scenario

Every browser `eval` below must return `location.port` and the check must assert it equals `$EXPECTED_PORT`.

### 1. Create **Client work** via **Pin this session… → New section…**

1. In the browser, open the row menu for `local:<SID_A>`.
2. Choose **Pin this session…**.
3. In the picker, choose **New section…**, enter `Client work`, and confirm.
4. Assert in the browser that:

```javascript
(() => {
  const heading = [...document.querySelectorAll("h3 button[aria-expanded]")]
    .find((button) => button.textContent.trim() === "Client work");
  return {
    port: location.port,
    clientHeading: !!heading,
    rowPresent: !!heading?.closest("section")?.querySelector('[data-session-ref="local:<SID_A>"]'),
  };
})()
```

5. Transport cross-check: AppWire `evener/navigation/read` `pin_catalog` contains one `pin_sections[]` entry named `Client work` with `count: 1`. Use that descriptor's `id` as the `sectionId` for the `pin_section` read, verify that resource contains the pinned row, and verify the session's `location.pin_section_id` matches the same ID.

### 2. Pin a second session into existing **Client work**

1. In the browser, open the row menu for `local:<SID_B>`.
2. Choose **Pin this session…**.
3. In the picker, choose the existing **Client work** section, not **New section…**.
4. Assert in the browser that both sessions render under **Client work** and return the correct port.
5. AppWire cross-check: the `pin_catalog` now reports `Client work` with `count: 2`.

### 3. Create **Research**, hard reload, and verify alphabetical top-level headings plus durable assignments

1. Pin `local:<SID_C>` into a new section named **Research** through **Pin this session… → New section…**.
2. Hard reload with a fresh top-level navigation to `/auth/$TOKEN?next=/`.
3. Browser `eval`:

```javascript
(() => {
  const headings = [...document.querySelectorAll("h3")].map((el) => el.textContent.trim());
  function inSection(name, id) {
    const heading = [...document.querySelectorAll("h3 button[aria-expanded]")]
      .find((button) => button.textContent.trim() === name);
    return !!heading?.closest("section")?.querySelector(`[data-session-ref="local:${id}"]`);
  }
  return {
    port: location.port,
    headings,
    clientRows: ["<SID_A>", "<SID_B>"].filter((id) => inSection("Client work", id)).length,
    researchRow: inSection("Research", "<SID_C>"),
  };
})()
```

4. With **All** selected, find **Client work** before **Research** below the live status groups and above **Projects** or **Hosts**. Expect two matching rows in **Client work** and the third in **Research**. Copies in the status or project groups do not prove the sessions are pinned.
5. AppWire cross-check after reload: the `pin_catalog` resource still reports **Client work** and **Research**, and each `pin_section` resource still contains its assigned rows.

### 4. Collapse **Research**, reload, and verify disclosure state stays collapsed

1. In the browser collapse **Research**.
2. Confirm `aria-expanded="false"` on the **Research** disclosure.
3. Hard reload again via `/auth/$TOKEN?next=/`.
4. Browser `eval` returns `port`, the **Research** disclosure's `aria-expanded`, and whether `local:<SID_C>` is visible inside that section.
5. Assert the port matches, **Research** remains collapsed, and that section hides its copy of `local:<SID_C>` until re-expanded.

### 5. Move one session from **Client work** to **Research**

1. Re-expand **Research** if needed.
2. Choose **Unpin** for `local:<SID_B>` and wait for it to leave **Client work**.
3. Find the session in its project. Choose **Pin this session…** and select **Research**.
4. Browser assertion: `local:<SID_B>` disappears from **Client work** and appears under **Research**.
5. AppWire cross-check: the `pin_catalog` shows **Client work** `count: 1`, **Research** `count: 2`.

### 6. Unpin the last **Client work** member and verify the empty section disappears

1. Open the row menu for `local:<SID_A>`.
2. Choose **Unpin**.
3. Assert in the browser that the **Client work** heading disappears entirely.
4. AppWire cross-check: the `pin_catalog` still reports **Client work** with `count: 0`, while its `pin_section` resource returns an empty `sessions` array and the rail omits the section.

### 7. Open another session’s picker and verify hidden **Client work** remains selectable

1. Open the row menu for an unpinned top-level session.
2. Choose **Pin this session…**.
3. Assert the picker lists **Client work** even though it is hidden from the sidebar, and return `location.port` from the same `eval`.
4. Cancel out without changing assignments.

### 8. Reuse **Client work**, rename it, and verify disclosure identity/state survives

1. Reopen the picker for that unpinned session and choose the hidden existing **Client work** entry, not **New section…**.
2. Assert the **Client work** section reappears.
3. Collapse or expand it to a known state.
4. Use the section heading overflow menu to rename **Client work** to a new visible name, for example **Client renamed**.
5. Assert after rename that:
   - the section heading shows **Client renamed**;
   - the same session membership remains;
   - the disclosure state survives the rename instead of resetting.
6. AppWire cross-check: the `evener/pin-section/rename` receipt and refreshed `pin_catalog` show the same section ID with the new display name.

### 9. Create a dormant remote assignment through the store fixture, verify delete confirmation counts it, then cancel

1. Because `evener/session-pin/assign` validates `session_ref` against a real top-level session, it cannot create a deliberately dormant/non-authoritative assignment. Read the `pin_catalog`, export the ID of **Client renamed** as `CLIENT_SECTION_ID`, then seed the durable assignment directly in the scenario hub's SQLite store. The schema stores canonical session IDs in `session_pin.session_id`, not host-qualified refs, so use a syntactically valid 22-character session ID that does not exist in this hub's current authority snapshot:

```bash
DORMANT_SESSION_ID='02wMz5Txv1C3Hut0M8GCeB'

CLIENT_SECTION_ID="$CLIENT_SECTION_ID" \
DORMANT_SESSION_ID="$DORMANT_SESSION_ID" \
INDEX_DB="$INDEX_DB" \
python3 - <<'PY'
import os
import sqlite3
import time

db_path = os.environ["INDEX_DB"]
section_id = os.environ["CLIENT_SECTION_ID"]
session_id = os.environ["DORMANT_SESSION_ID"]

con = sqlite3.connect(db_path)
try:
    con.execute("PRAGMA foreign_keys = ON")
    enabled = con.execute("PRAGMA foreign_keys").fetchone()[0]
    if enabled != 1:
        raise SystemExit(f"foreign_keys pragma disabled: {enabled}")
    if con.execute("SELECT 1 FROM pin_section WHERE id = ?", (section_id,)).fetchone() is None:
        raise SystemExit(f"missing pin_section {section_id}")
    now = int(time.time())
    con.execute(
        """
        INSERT INTO session_pin(session_id, section_id, assigned_at)
        VALUES (?, ?, ?)
        ON CONFLICT(session_id) DO UPDATE
        SET section_id = excluded.section_id,
            assigned_at = excluded.assigned_at
        WHERE session_pin.section_id <> excluded.section_id
        """,
        (session_id, section_id, now),
    )
    con.commit()
finally:
    con.close()
PY
```

2. Force the hub to capture the direct SQLite fixture by renaming the section to a temporary name through `evener/pin-section/rename`, then renaming it back to **Client renamed**. Await each navigation receipt before continuing. Re-read the AppWire `pin_catalog` and assert that `CLIENT_SECTION_ID` has `count >= 2` even though the new member stays hidden from the navigation rail.

3. Hard reload the browser at `/auth/$TOKEN?next=/`, then open the heading overflow menu for **Client renamed** and choose **Delete**.
4. Assert the confirmation text counts **all durable members**, including the dormant hidden one.
   - Example: if only one visible row is under the section but the dormant seeded assignment makes two durable members, the dialog must say it will unpin `2 sessions`.
5. Cancel the dialog.
6. Assert no delete request was sent and the section remains visible.

### 10. Delete the visible section, confirm all members unpin, hard reload, and verify it stays gone

1. Reopen the delete dialog for **Client renamed**.
2. Confirm deletion.
3. AppWire cross-check immediately after success:
   - the `evener/pin-section/delete` receipt reports the durable `member_count` and a changed navigation mutation;
   - the refreshed `pin_catalog` no longer lists that section;
   - the affected sessions' `location` resources no longer carry its `pin_section_id`.
4. Hard reload via `/auth/$TOKEN?next=/`.
5. Browser `eval` must confirm the same port and that the deleted section heading is still absent.

### 11. Favorite and unfavorite a project; verify project behavior is unchanged

1. Pick a visible project row.
2. Use the ordinary project favorite control/menu to favorite it.
3. AppWire cross-check that the project favorite mutation uses `evener/favorite/set` project semantics, not `evener/session-pin`.
4. Browser assertion: the project's favorite state changes as before.
5. Unfavorite it and verify the project row returns to its original state.

### 12. Assert every `eval` targeted this scenario hub's expected port

For every browser `eval` above, assert `location.port === "$EXPECTED_PORT"`. A passing visual assertion from the wrong port is invalid and must fail the scenario.

## Expected

- Session pins are section-based and durable across hard reloads.
- In **All**, non-empty named sections appear alphabetically after the live status groups and before **Projects** or **Hosts**.
- Empty sections become hidden in the sidebar but remain selectable through the picker.
- Re-entering an existing section name or choosing an existing hidden section reuses the durable section instead of creating a duplicate.
- Renaming preserves disclosure identity/state because disclosure storage is keyed by section ID, not the mutable display name.
- Delete confirmation uses durable `member_count`, not visible rows.
- Deleting a section atomically unpins all of its members and the section stays gone after hard reload.
- Project favorites continue to behave exactly as before.
- Every browser assertion is tied to the correct test hub by the explicit `location.port` check.

## Cleanup

- Delete any seeded dormant assignment fixture if the section delete step did not already remove it.
- Kill the hub with `kill "$(cat "$run/hub.pid")"`.
- Remove the whole run dir, including the dedicated Chrome profile.

## Sharp edges

- Use direct AppWire reads plus hard reloads for durability checks; an optimistic overlay is not sufficient evidence.
- Empty sections are intentionally absent from the rendered navigation rail, while the navigation `pin_catalog` retains them so the picker can offer hidden empties.
- Hidden or dormant durable members must count toward delete confirmation even when the sidebar cannot currently render them.
- The auth cookie is not port-scoped. A dedicated Chrome profile plus explicit `location.port` assertions are mandatory.
- Create a section through **Pin this session… → New section…** on an unpinned row.
