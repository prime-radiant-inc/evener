# HTML app storage

Only an interactive, project-bound root session on the owning host can author files in its own `sessions/<session-id>/apps/` directory. Its first-message skill picker offers the bundled `building-html-apps` guide. Unattended launches, delegates and launches on a custom state directory cannot author apps, even on resume, and their pickers omit the guide. Displaying a file is explicit: `display_html` takes one app-relative `.html` filename. The session reads one regular, valid UTF-8 file without following symlinks and accepts at most 1 MiB. Source bytes, including line endings, are preserved. The editable file is never the source of a historical preview.

When the hub resumes an interactive session, a relative or absolute path to the project’s default state directory preserves authoring. A custom state directory remains unbound. On eligible resumes, the model receives the current session’s apps directory even if its saved instructions predate previews. Unattended runs and delegates omit the authoring guide on every request, including when they reload earlier tool results. Other results from the same tool call batch, saved instructions and the transcript stay intact.

A recorded display path must be a clean, relative, scheme-free `.html` filename; the recorded value is revalidated on every read, and the `FuzzDisplayPath` target pins that accepted shape.

In sessions with HTML tools, the agent calls `display_html` directly, including in Code Mode. Each display needs its own successful transcript entry so the viewer can resolve the saved snapshot. The agent can prepare files inside `run_code` and publish them in a subsequent direct call.

The owner stores a bare `html-apps.git` alongside the project's sessions directory. Each display has a create-only Git ref to a tree containing the source blob and its display record. Replaying the recorded call resolves the original ref before opening the source. Distinct calls have distinct display IDs even when Git shares their source blob. Use the returned `snapshot_ref` to identify the display, not a path or Git hash. A failure has no successful tool state.

## Inheritance and deletion

When a human Aside inherits an eligible parent’s prompt, its first-message skill picker includes the `building-html-apps` guide. CLI `--resume-with` forks, unattended sessions and delegates remain ineligible.

A human fork, including an Aside, pins the displays in its transcript and seeds editable files under their recorded names, including leading spaces, before publishing the child metadata. The newest compatible draft wins when paths collide on the child filesystem, including names that differ only in case on a case-insensitive volume. Every retained display stays pinned. Normal resume does not reseed a directory.

The one-shot CLI reserves a fresh `--resume-with` child before publishing its transcript and read-only display pins. It creates no drafts. If launch fails, the CLI can remove only its own child and pins while it still holds the reservation. A relative `--state-dir` selects the same store for creation and cleanup.

A delegate that inherits a display through `fork_context` gets its own read-only pin. It can show that version and pass it to an Aside even after the parent is deleted. Inheriting the display gives the delegate neither editable files nor authoring tools.

If the parent’s tree and display record validate but the source blob is missing, the child pins that exact tree without substituting bytes or creating a draft for that display. Only that preview stays unavailable until the original bytes return. The conversation and other previews remain usable.

Archiving a conversation or editing a file leaves its pins intact. Confirmed deletion releases the session’s refs after removing its resumable metadata. When the shared store cannot be read at deletion time, the deletion still completes and the refs stay pinned until a later startup pass releases them; that pass requires both the session’s tombstone and definitely absent metadata, and it never touches a sibling’s or fork’s pins. A ref created just before an interrupted publication stays until session deletion so a retry can recover it.

At startup, the owning hub releases the refs of confirmed-deleted sessions and runs `git prune` only on existing private preview stores in directories matched by `state_glob`. Equivalent relative and absolute patterns select the same stores. Git removes unreachable loose objects, keeps objects reachable from any remaining pin and protects recent writes with a two-week grace period. The grace period applies to object age, not time since deletion. Private storage does not protect against processes with full access as the host user.
