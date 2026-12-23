# Memory

Memory carries your preferences and project decisions into later sessions. Use it for things a future session needs and can't work out from the code.

## Ask Evener to remember something

Say what should persist and why:

```text
Remember this project decision: keep the current export column order
because the accounting importer reads columns by position.
```

The agent saves a page, a Markdown file with a line saying when a future session needs it. Ask for the page path to confirm it was written.

| Scope | What belongs there |
| --- | --- |
| Personal | Preferences and environment facts for all projects on this host |
| Project | Decisions and conventions for this project, shared by its worktrees |

Memory stays on the host that wrote it. It doesn't sync to your other machines.

Interactive sessions can write memory even when their workspace access is read-only. [External harnesses](external-harnesses.md#opt-a-harness-into-evener-mcp-tools-and-delegation) you opt in can read and write it too. Delegates can only read it.

Keep credentials and task status out of memory. A note approves nothing and grants no access, and your current request always comes first.

## Check and correct it

Ask what's saved, and correct stale notes:

```text
Read the project memory about exports. The importer now reads headers by
name, so remove the column-order rule and record the new reason.
```

When pages pile up, run `/gardening-memory` to merge duplicates and prune stale facts.

## Forget a note

Ask for the page or fact to be removed, and check what's left.

Deleting a note stops future sessions reading it. It doesn't erase it from a running session's context, old transcripts or the model provider's copies. If you saved a secret, rotate it.

## Turn memory off

To start a session that neither reads nor writes memory:

- **Command line:** pass `--disable-memory`.
- **Web and iPhone:** turn off **Memory** in launch defaults or in the new session's advanced options.

The choice lasts for that session, including after you resume it. Stored notes are kept, and tools with access to your files can still read them.

## Where it lives

Pages are ordinary files under `~/.local/state/evener` (or `$XDG_STATE_HOME/evener`), in `memory/` for personal notes and `projects/<id>/memory/` for project notes. You can read and back them up. Don't edit a page while an agent is editing it.

Deleting a project's sessions doesn't delete its memory.

For storage and settings details, see the [memory reference](../internal/bundled/skills/operating-evener/references/memory.md).
