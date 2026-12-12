# HTML app storage

A project-bound session on the owning host edits files in its own `sessions/<session-id>/apps/` directory. Displaying a file is explicit: `display_html` takes one app-relative `.html` filename. The session reads one regular, valid UTF-8 file without following symlinks and accepts at most 1 MiB. Source bytes, including line endings, are preserved. The editable file is never the source of a historical preview.

A recorded display path must be a clean, relative, scheme-free `.html` filename; the recorded value is revalidated on every read, and the `FuzzDisplayPath` target pins that accepted shape.

In sessions with HTML tools, the agent calls `display_html` directly, including in Code Mode. Each display needs its own successful transcript entry so the viewer can resolve the saved snapshot. The agent can prepare files inside `run_code` and publish them in a subsequent direct call.

The owner stores a bare `html-apps.git` alongside the project's sessions directory. Each display has a create-only Git ref to a tree containing the source blob and its display record. Replaying the recorded call resolves the original ref before opening the source. Distinct calls have distinct display IDs even when Git shares their source blob. Use the returned `snapshot_ref` to identify the display, not a path or Git hash. A failure has no successful tool state.

A fork copies retention for the displays in its transcript cut and seeds editable files from those displays in order, before publishing the child metadata. Normal resume does not reseed a directory. Archive and source edits do not change pins. Confirmed deletion releases the deleted session's refs after removing its resumable metadata; it does not delete objects shared with remaining displays. Unreferenced objects are eligible for normal Git garbage collection. If a publication stops after it creates a ref but before its transcript entry is recorded, the ref stays until session deletion; a retry of that call can recover it. Private storage is not a security boundary against processes already running with full access as the host user.
