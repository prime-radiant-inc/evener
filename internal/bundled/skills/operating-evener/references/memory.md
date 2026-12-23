# Memory settings and storage reference

Where memory is stored, who can write it, and how to turn it off. [Memory](https://evener.org/docs/memory.html) is the short guide for people. The `gardening-memory` skill covers cleanup.

## Storage

The state root is `~/.local/state/evener`, or `$XDG_STATE_HOME/evener` if that is set, on the host that runs the session.

```text
<state root>/memory/                          personal pages
<state root>/projects/<Project.ID>/memory/    project pages
```

Take a page path from the memory tools and do not guess `<Project.ID>` from the repository name. Linked Git worktrees share the main checkout's project identity. Each host has its own memory.

`--state-dir` and `EVENER_STATE_DIR` move session history and do not move memory. Deleting a project's sessions leaves its memory in place. Copying a live state directory may not give a consistent backup. With no home directory and no `XDG_STATE_HOME`, a session starts without memory and says so.

## Who can write

Interactive root sessions have the memory tools, including in a read-only role. External harnesses that the user has opted in can read and write the same memory. Delegates can only read and search.

`MEMORY.md` in each scope is generated from the pages and cannot be written. A page over 4 KiB gets a size note when read.

## Turning memory off

- Command line: `--disable-memory` on `evener` or `evener serve`.
- Web and iPhone: the **Memory** setting (`memory_enabled`) in launch defaults or in a new session's advanced options.

A session with memory off has no memory tools, no index in its context, and no `gardening-memory` skill. The choice stays across resume and compaction. Resuming can turn memory off, and cannot turn it back on for a session that had it off. It cannot be changed in the middle of a session.

Turning memory off deletes nothing and does not restrict file or shell tools, which can still reach the memory files if the session's permissions allow it.

## Forgetting

`memory_delete` removes a page and its index line. It does not remove links from other pages, text already in a model's context, transcripts, retained output, provider logs, or backups. If a secret was saved, tell the user so they can rotate it.
