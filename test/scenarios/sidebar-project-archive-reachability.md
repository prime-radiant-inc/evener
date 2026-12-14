# sidebar-project-archive-reachability: find a project before and after archiving it

**What this covers**: a project moves between Projects and Archived without
losing its sessions. A second project stays accessible throughout. Deleting
that project removes only its own records. The browser and AppWire checks
exercise the same hub.

## Pre-state

- Follow [the agentic testing runbook](../../docs/developing-evener/agentic-testing.md)
  to build the web UI and start a disposable hub with its own home, state
  directory and port. Use the runbook's browser isolation and authentication
  steps. Never run this against a personal hub.
- Create two scratch directories, `$A` and `$B`, outside any Git repository
  so they resolve to separate projects. Keep both directories on disk. The
  archive and delete requests check each project's canonical path.
- Initialize AppWire with `protocolVersion` from [the hub's protocol
  definition](../../appwire/types_protocol.go) (`evener-appwire-v7`).
- Use the runbook's `thread/start` recipe with `cwd` set to `$A` and then `$B`.
  Omit `launchOverrides.env.EVENER_STATE_DIR` from both requests. The disposable
  hub already isolates its state. Its default project directories keep both
  sessions in the index after shutdown.
- Record the session IDs as `$SID_A` and `$SID_B`. After each turn finishes,
  send `thread/shutdown` with `{"ref":"local:<SID>"}` for that session. Confirm
  each daemon has stopped. An idle daemon still blocks project deletion.

## Read the projects

Call `evener/navigation/read` with each of these parameter objects:

```json
{"representationVersion":3,"resource":"manifest"}
{"representationVersion":3,"resource":"catalog","catalog":"projects"}
{"representationVersion":3,"resource":"catalog","catalog":"archived_projects"}
{"representationVersion":3,"resource":"catalog","catalog":"test_runs"}
```

In the manifest snapshot, check counts in `data.metadata.catalogs`. In each
catalog snapshot, read `key` and `working_dir` from `data.entities[].value`
for each `project` entity. Both projects belong in `projects` only. The
compatibility catalog `test_runs` has count zero, no entities, no children
in its `projects` container and `data.metadata.remaining` equal to zero.
Repeat these reads after each mutation. If the counts and rows disagree,
compare the project buckets in `cmd/evener-hub/navigation_projection.go:187-190`
with the manifest counts at `:217-220` and the catalog read at `:1286-1287`.

## Exercise the rail

1. Open the hub with the default project grouping. Both rows share the same
   expanded section. Collapse it and check both rows disappear. Reopen it.
   Expanding each project should reveal only its own session. Collapse both
   rows. With nothing archived, there is no archive disclosure.
2. Send `evener/archive/set` with
   `{"kind":"project","id":"<A key>","archived":true,"workingDir":"<A working_dir>"}`.
   Confirm `ok: true`. If the navigation receipt is deferred, wait for the
   refresh rather than resending the decision.
3. `$A` now appears only in `archived_projects` with `is_archived: true` and
   `session_count: 1`. `$B` stays in `projects`. The rail updates without a
   reload. The archive disclosure starts closed and counts one session. Open
   it to reveal `$A`, then expand `$A` separately to reach its session. The
   catalog supplies summaries; the project read supplies the session rows.
4. Open `$A`'s row menu and unarchive the project. Both rows return to the
   active section and the empty archive disclosure disappears. Repeat the
   archive and unarchive cycle from the row menu. Each move preserves the
   same project key and session reference (`local:$SID_A`).
5. Open `$B`'s menu and verify that the project can be archived and deleted.
   Close the menu. From AppWire, send `evener/project/delete` with
   `{"key":"<B key>","workingDir":"<B working_dir>"}`. The response lists
   `$SID_B` in `deleted` with nothing skipped. `$B` disappears from the rail
   and both catalogs. Its session files are gone from the isolated state
   root. `$A` still opens and both working directories still exist.

Throughout, the compatibility catalog stays empty. After hydration, an idle
rail issues no navigation reads. A mutation and its notification trigger at
most one read per affected loaded resource (manifest, catalog page or project
root). Count the browser's reads separately from the AppWire probes.

## Cleanup

Stop the disposable hub and remove only its scratch state and directories
using the runbook's cleanup steps.
