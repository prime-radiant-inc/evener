# Memory

Memory lets Evener carry preferences and project decisions into later sessions. Use it for things a future session needs and can't work out from the code.

## Ask Evener to remember something

Tell the main session what should persist and why:

```text
Remember this project decision: retain the current export column order
because the accounting importer addresses columns by position. Record
the reason, not just the current order.
```

The agent saves a **memory page**, a Markdown file whose `when` line says when a future session needs it. Ask it for the scope and page path to confirm the page was written. A `MEMORY.md` index of those lines is generated so later sessions can find the right page.

Memory is selected knowledge. It is not a transcript, and your current request always comes first. Keep task status in the conversation or task list, and keep credentials out of both.

## Choose the right scope

| Scope | What belongs there | Example |
| --- | --- | --- |
| Personal | Preferences and environment facts that apply across projects on this host | You prefer reports to distinguish checks run from checks recommended |
| Project | Decisions, constraints, and conventions specific to the bound project | Why an integration must retain its existing wire format |

Personal memory is host-owned, not a cloud-synchronized account profile. Project memory follows the project's identity; linked Git worktrees share the main checkout's identity. A remote host has its own storage. Do not assume a note saved locally has appeared on another host.

## Who can write memory

Interactive root sessions have memory tools from the start. [External harnesses](external-harnesses.md#opt-a-harness-into-evener-mcp-tools-and-delegation) you opt in can read and write the same host memory. Delegates can read and search, and report findings to their parent, which decides what to save.

Workspace access and memory access are separate, so a session in a read-only role can still write memory.

## Read and correct what is saved

You can ask the main session to inspect its memory:

```text
Read the project memory about exports. Show the saved decision and its
page path, then compare it with the current implementation before using it.
```

Correct a stale note directly:

```text
The importer now reads headers by name. Update the project memory to
remove the old column-order constraint and record the new reason.
```

Each session gets a size-limited index of personal and project pages and reads a page when it needs it. At the **Tools** detail level and above, you may see a collapsed **Refreshed my memory** row when the index is loaded or updated; it doesn't mean the agent reread or verified every page. Current evidence should win over an old note.

## Garden and reorganize memory

When memory pages accumulate or grow large (over 4 KiB), invoke the bundled **`gardening-memory`** skill (`/gardening-memory` in the composer, or ask the agent to run it). It guides the agent to merge duplicates, prune stale facts, split oversized pages, and tighten `when` cues without dropping active decisions. The skill is available only in sessions that can write memory (it is hidden from delegates and memory-disabled sessions).

## Opt out of memory for a session

If you want a session to neither read nor write memory (for example, clean benchmarks or sensitive throwaway work), disable memory at launch:

- **CLI:** pass `--disable-memory` to one-shot `evener` or `evener serve`.
- **Web and iPhone:** turn off **Memory** (`memory_enabled`) in launch defaults or **New session → Advanced**.

Disabling memory removes memory tools, omits memory index injection and guidance, and hides `gardening-memory`. Opt-out is sticky across resume and compaction: resuming an existing session can turn memory off, but cannot re-enable memory on a session started without it.

## Forget a note

Ask for the specific page or fact to be removed and verify the resulting page content or deletion:

```text
Remove the obsolete export column-order rule from project memory. Keep
unrelated decisions. Report which page changed and what remains.
```

Removing a memory page prevents future reads of that stored page. It does not retract text already included in an active model context, erase historical transcripts, or delete provider-side copies. If sensitive information was saved, handle the exposure separately; deleting a note is not a substitute for rotating a leaked credential.

## Where memory lives

Pages are under `~/.local/state/evener`, or `$XDG_STATE_HOME/evener` if that variable is set:

```text
memory/                         personal pages
projects/<Project.ID>/memory/    project pages
```

`<Project.ID>` is the resolved project identifier, not a path you should guess from the repository's display name. Ask the session for its bound page path when locating a note.

Session history overrides such as `--state-dir` or `EVENER_STATE_DIR` do not relocate memory. Deleting a project's sessions does not remove its memory directory. Keep that distinction in mind when cleaning up state or moving between hosts.

These are ordinary files you can inspect and back up. Don't edit a page while an agent is editing it. Copying a live state directory may not give you a consistent backup.

## What memory does not grant

A note gives no shell or network access and doesn't approve any action, including a future one. It doesn't replace versioned project instructions or a test.

See the [memory tool reference](tools/memory.md) for page formats and limits.
