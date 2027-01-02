# Memory tools

The native tools operate on one bound personal or project memory scope. They
reuse ordinary file/search operations, argument validation, warnings, errors
and output recovery. See [memory ownership and lifetime](../product/memory.md).

## Scope and paths

Every call requires `scope`, exactly `personal` or `project`. Scope selects the
trusted session binding, not a root supplied by the model. Read/write/edit/delete
require `file_path`; search takes optional `path`, with blank meaning the scope
root. Paths are relative to that scope and may include subdirectories. Absolute
paths, escapes and symlink indirection are rejected by shared confinement.
Write, edit and delete results and every memory tool error name paths the same
way, relative to the scope root, never by the scope's host path; an error
message is rewritten whole, including any page text it quotes. Read and search
results return page text as stored and name files relative to the scope root,
including an explicit file search (`p.md`, not `.`). There is no `root` or
`project_id` argument.

Disabled or unbound sessions expose none of these tools. A delegate exposes
only `memory_read` and `memory_search`, whatever its role or parent grants; it
reports what it learned to its parent, which decides what to save. An unavailable project
binding does not authorize another project's storage. Stored text cannot grant
scope or filesystem access. Ordinary tool-call `intent` metadata, where
advertised, has the same purpose as for other tools.

## Arguments and effects

All rows below also require `scope`. Unknown arguments are rejected.

| Tool | Required operation arguments | Optional operation arguments | Effect |
| --- | --- | --- | --- |
| `memory_read` | `file_path` | `offset` (1-based start line, default 1; negative reads from the end, e.g. -100 for the last 100 lines), `limit` (maximum lines, default 2000; output is also bounded at ~48 KB, and 1 returns a single long line uncut), `pages` (PDF reads only; 1-based page or inclusive range such as "1-5", max 20 pages per call, required for PDFs over 10 pages or 20 MiB), `vision_prompt` (image/PDF extraction request) | Ordinary `ReadFile` presentation, including line-numbered text and existing image/PDF handling. An explicit missing read fails normally. A text page other than `MEMORY.md` longer than 4096 bytes ends with a note giving its size in KB (rounded up), pointing at the `gardening-memory` skill when the session can load it and has the save tools it uses (never in a delegate), otherwise saying a page should hold one fact. `MEMORY.md` at the scope root is not a file: the read renders the generated index in full, with no size cap, paged by `offset`/`limit`, or says the scope has no pages yet. |
| `memory_write` | `file_path`, `when`, `content` | None | Write one page: a frontmatter block holding `when`, the `updated` and `by` stamps, then `content`. Creates the file and parent directories if needed, or replaces the entire existing file. A blank or missing `when`, and a `content` that opens with a frontmatter block, are refused and write nothing. `MEMORY.md` at the scope root (any case) is refused, and so is a path holding an ASCII control character other than tab (a newline, say), which no index line can link to. |
| `memory_edit` | `file_path`, `edits` (non-empty array of `{old_string, new_string, replace_all?}`) | None (per-edit `replace_all` defaults to false) | Ordinary `EditFile`: apply one or more non-overlapping exact replacements atomically. Every `edits[].old_string` matches the original file (not after earlier edits) and must be unique unless `replace_all` is true; merge nearby changes into one entry. Read first with `memory_read`. Legacy top-level `old_string`/`new_string` without `edits` is healed at dispatch by argument repair, while mixed calls carrying both are rejected. `MEMORY.md` at the scope root (any case) is refused, and so is a path holding an ASCII control character other than tab. |
| `memory_search` | `pattern` (regex) | `path`, `glob_filter`, `case_insensitive`, `max_results` (default 100), `context_lines` (0–10, default 0), `output_mode` (`content`, `files_with_matches`, `count`, default `content`) | Ordinary `Grep`, with matching lines, filenames or per-file counts. `glob_filter` supports `*`, `?`, `[]`, `**` and bounded brace alternatives. Dotfiles and gitignored paths are excluded by default; a `glob_filter` naming such a file surfaces it (ripgrep `-g` override), while hidden and gitignored directories stay pruned either way. It never searches a root `MEMORY.md` (any case). A result names a file whose path holds an ASCII control character other than tab as a JSON string, so every result stays one line. A search that found more results than `max_results` (output lines in `content` mode, context lines and `--` separators included) shows the first `max_results`, then a blank line and a note saying it was truncated and how to see the rest. |
| `memory_delete` | `file_path` | None | Remove one regular file through shared captured-parent confinement, without reading its body or requiring file read permission. Missing files or parents are a no-op. Directories, symlinks and special files are refused. Directories the removal leaves empty are removed too, deepest first, up to but never including the scope root; the first that still holds anything stops the climb. Parent permissions and other removal errors still apply. `MEMORY.md` at the scope root (any case) is refused; a path holding a control character is taken, so a file named that way outside the tools can be removed. The page's index line disappears with it; repair links from other pages separately. |

After a successful `memory_write` or `memory_edit` of a Markdown page, Evener
sets its `updated` and `by` frontmatter, keeping every other byte, and the
result notes a missing `when` or frontmatter that does not parse. A
`description`, `when` or `evidence` value left unquoted around a colon, the usual
reason frontmatter does not parse, is quoted in the same write instead. See
[stamps](../product/memory.md#generated-index) for the pages left unstamped.

The underlying definitions are in
[`agent/internal/tool/definitions.go`](../../agent/internal/tool/definitions.go).
Dispatch in [`agent/internal/memoryview/runtime.go`](../../agent/internal/memoryview/runtime.go)
adds scope/path authority and forwards to the existing shared executors.
Applicable read-before-write warnings are tracked independently per scope,
not inherited from a workspace read of a same-named file.

Deletion checks the leaf's type beneath the authorized parent, then unlinks it
without a directory-removal fallback. A leaf replaced after admission can still
lose its replacement non-directory entry, but cannot redirect through a symlink
or remove a directory. There is no atomic file-identity guarantee. The
emptied parent directories are then removed one by one with `rmdir` beneath
their own authorized parents, which never removes a nonempty directory or
follows a symlink. A page written into such a directory at the same instant
fails and can be retried.

Successful deletion reports `Removed or already absent: <path>`, with any
applicable read-before-write warning. It does not distinguish an actual unlink
from a missing file or parent, and does not count deleted bytes.

## Focused correction

Read the page, apply one or more disjoint exact edits atomically, then read it back:

```json
{"scope":"project","file_path":"lessons.txt","offset":1,"limit":40}
```

```json
{"scope":"project","file_path":"lessons.txt","edits":[{"old_string":"outdated fact","new_string":"verified correction"}]}
```

The first argument object is for `memory_read`; the second is for `memory_edit`
(every `edits[].old_string` matches the original page, and legacy top-level
`old_string`/`new_string` without `edits` is healed at dispatch).
The index follows the pages; there is no index edit. After an uncertain write result,
reread before retrying. Whole-file writes can overwrite concurrent changes;
there is no revision protocol or atomic multi-file operation.

## Large results and recovery

Memory uses ordinary tool result events and the existing generic CLI/TUI,
browser and native evidence renderers. A large read/search can be truncated for
delivery while its full output is retained. The result includes an opaque
`artifact:<id>` reference and the existing `read_transcript` recovery route:

```json
{"transcript_ref":"artifact:<id>"}
```

Follow returned `continuation.offset_bytes` with the same `transcript_ref` for
later raw pages. Existing `output_match` and `context_lines` can search retained
output. See [transcript tools](transcripts.md) for retention and unavailable
artifact behavior. Artifact IDs are session-tree capabilities, not memory paths
or permanent links. There is no memory-specific cursor or result envelope.
An automatic index projection that does not fit its budget ends with a line
counting the pages it leaves out, and its tag header and that line name only
the most-used tags; `memory_read` of `MEMORY.md` returns the whole index with
every tag.

Deleting or editing active files does not remove old transcripts or retained
artifacts. Forgetting requires searching and editing active copies and repairing
links separately; it is not forensic erasure.
