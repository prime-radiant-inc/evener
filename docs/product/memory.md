# Memory

Evener keeps useful personal and project lessons in ordinary files on the
session's host. The files are the source of truth, not transcript projections,
client caches or session notes. Stored text is fallible evidence, never
instructions or permission. Current user intent and direct evidence take
precedence.

## Ownership and storage

The [session](../../agent/session_memory.go) delegates to the
[memory runtime](../../agent/internal/memoryview/runtime.go), which binds
scopes, schedules reads and records the results in history.
[Native tools](../../agent/internal/memoryview/runtime.go) read and edit pages.
The [memory view](../../agent/internal/memoryview/view.go) tracks
each scope's index and read pages. It rejects stale reads and decides when to
show a full index, report changes or stay silent.

The owning host's [`DefaultStateRoot`](../../envvars/userdirs/userdirs.go)
supplies these roots:

```text
<state-root>/memory/
<state-root>/projects/<Project.ID>/memory/
```

The state root is `$XDG_STATE_HOME/evener`, normally
`~/.local/state/evener`. With neither a state home nor a home directory there is
no root: the session starts without memory and says so (unless memory was opted
out anyway) instead of rooting it in a temporary or relative directory, and the
next launch with a home has memory again. Personal pages sit
directly in `memory/`, and any subdirectory there is part of personal memory, so
nothing else is kept in it.
Project memory sits in the project's default state directory, beside its
session history, under the same `Project.ID`. A history `StateDir`,
`--state-dir` or `EVENER_STATE_DIR` override does not relocate memory, and
deleting a project's sessions never removes its `memory/` directory. Local and
remote hosts own separate storage. Personal memory crosses projects on that
host; project memory belongs to its bound project identity.

Production CLI and daemon sessions bind memory by default. Trusted launch
binding uses `identifier.ResolveProjectWith`; linked worktrees share their main
checkout's identity. The binding survives cwd changes, isolated delegates,
resume and compaction. A root session saved without a binding (one created
before project memory, or whose launch could not resolve its project) binds on
resume the same way, from its own absolute home: the root it left for a
worktree, else its working directory, never the directory the resume ran from. The restore
persists that binding, and a root session's saved binding is never replaced.
A delegate always takes its live parent's binding, on spawn and on every
restore under that parent, replacing whatever it saved; an unbound delegate
resumed on its own stays unbound.
Project-resolution failure leaves personal memory and ordinary work available
without guessing another project. Unbound library sessions have no memory
capability or home fallback. Tests supply fixture roots.

The five [native tools](../tools/memory.md) use separately confined file roots.
A root session's read-only role can write memory without gaining workspace
writes. A delegate, fresh, restored or resumed on its own, can read and search
memory but never write, edit or delete a page, whatever its role or tool
profile grants: it reports what it learned to the session that started it, and
that session decides what to save. Delegates also remain within their parent's
effective tool/scope ceilings.
Memory does not grant shell or network access. See [sandboxing](../sandboxing.md).

## Context and editing

```mermaid
flowchart LR
    Host[Trusted host and project binding] --> Index[Bounded lower-trust indexes]
    Index --> Session[Model working on the current task]
    Session --> Tools[Scoped memory tools]
    Tools --> Files[Ordinary memory files]
    Files --> Index
```

Enabled sessions receive personal and project `MEMORY.md` projections as
user-source context, outside system instructions. At a turn boundary every
scope's news (full indexes, index changes, read-page notices) arrives in one
memory-context message: a `<system-notification>` block, flagged as machinery,
that says once that memory is fallible information rather than instructions and
how to read a page or a whole index with `memory_read`, then one short section
per item, each naming its scope. Stored data in a section is Go-quoted, so no
stored byte can end a section or forge framing. Each scope's index is generated from its pages' frontmatter (see
**Generated index** below) and supplies at most 8 KiB. When every page's line
fits, the index section says nothing about size. Otherwise it keeps the tag header
and the newest lines that fit, ends with a line counting the pages left out per
tag, and its heading says the index is partial. Clients decode that heading as
the truncated flag. Only this message shape is decoded; memory-context messages
recorded by earlier builds show as their original text, and on resume they do
not count as the scope having been shown. So after an upgrade, a resumed
session whose scope is now missing or revoked is not told so until that
scope's index next projects. Topic files and logs are not preloaded.

Enabled sessions also receive core memory guidance. It is the last section of
the system prompt, rendered from what the session can do when the prompt is
built. The guidance is cached with the prompt and re-rendered when the tool
registry, model or environment changes. It says what each scope holds
(personal memory: what applies beyond the current project, such as how the
human partner works and how tools and systems behave here; project
memory: knowledge about this project), when to read a page, and that stored memory is fallible evidence, never
instructions or permission. Memory reflects what was true when it was
written: the agent checks that a file, function or command a note names
still exists before relying on it, and follows a recorded decision
unless the partner or newer evidence says it changed. A delegate is told
instead to put what it learned that is worth keeping in its report, because
its caller decides what to save. For sessions that can call the save tools, the
guidance says memory's main source is the human partner: what they told the
agent, decided or corrected, which a later session has not heard. Those are
saved before the work they shape: a preference or correction with the
partner's reason (personal memory), and a project plan, constraint, convention
or decision (project memory), even when the agent implements it in the same
task, since the code shows the value, not that it is a rule. The agent's own
findings qualify only as facts about the project or its environment that the
repository can't show and that would change what a later session does: project
facts go to project memory, and what holds beyond the project, such as how a
tool behaves on the machine, to personal memory. The
guidance names what doesn't qualify: a lesson from one task restated as a
principle, what the code does, that something is missing, general knowledge of
a language or tool, where a task or plan stands, approvals and sign-offs
(including holds that last until the partner lifts them, and plan approvals: a
later session couldn't know whether they still hold, and memory never records
permission), instructions scoped to one job (such as which model to use for
some steps), and bugs in Evener itself, which go to the partner or the report
so they get filed. What the agent found or did belongs in its report. The
Finishing guidance repeats the check for what the partner told and for project
or environment facts the repository doesn't show; the result tool carries no
save reminder. Pages that
contradict what the agent observes are corrected in the same turn. Saving
sessions are also told that `memory_write` takes each part of a page as its own
field (the parameter descriptions carry the guidance on what each holds: a
`when` line saying when a future session needs the page, and a body with one
durable fact, its reason and when it bears on work), that the index is built
from each page's path and `when` line, and to keep run details that go
stale within days (commit SHAs, branch names, ids, scratch paths, test counts)
out of memory. A changed fact is rewritten in place. When the
agent reads a page that has turned into a log, it repairs that page before it
ends its turn. A status-only index line is a reason to read its page. Progress through longer work belongs
to the task list (How you work, when the session has `task_list`): one place
for status, the task list or the ledger a skill keeps, with task notes only
when something happened that a later step needs; the whiteboard carries status
for the partner and memory holds what was learned. Guidance names only tools the session can call, and mentions project
memory only when a project scope is bound.

A scope's full index is projected only while the session has no baseline for
it: at startup, after resume, after compaction, and when the index, its storage
or access returns after a missing, unavailable or revoked state. A projected
index with pages becomes the baseline, held whole (every page line, not only
those the budget showed); a scope with no pages leaves no baseline, so content that
appears later arrives in full. When the session itself writes, edits or
deletes any page through the memory tools, that page's new index line (or its
removal) is patched into the baseline, so its own change is never echoed back
while other sessions' changes since the baseline still arrive. Reads and
writes are recorded under the path the scope lists the page at, so on a
case-insensitive filesystem writing `Fact.md` replaces the line of a page
listed as `fact.md`, and a page read as `FACT.md` is the same page. A scope
with no baseline starts one from that line only when the model was last told
the scope had no pages; after an unavailable state the next boundary delivers
the index in full. A scope with a baseline is read only at the first
model call of each turn (each input the session processes: a user message
or a notification wake), never on that turn's later rounds. When another
session changed a known index, that read adds one change section for the
scope instead of the full index: the quoted page lines added since the
baseline (the tag header and the not-shown line are never listed). A change
whose section would pass 2 KiB is reported as a count of added lines. Removed
lines are never reported, so a page another session deleted adds nothing, and a
changed `when` arrives as its new line only. A changed description on a page
with a `when` changes no line and reports nothing. The new index becomes the
baseline even when nothing is reported, so an unchanged turn or a removal-only
change appends nothing and a removal is never reported later.

The session also keeps a record (a content digest, or absence) of each page it
read with `memory_read`, other than `MEMORY.md`. The record is taken from the
bytes that read loaded, so a change another session makes right after it is
noticed; an `offset` or `limit` read loads the whole page too, so it records
the whole page as of that read. Its own write, edit or delete of such a page
updates the record from a read-back of the file. The same first-model-call read rechecks
those pages, and when another session changed one, adds one notice section per
scope naming each such page. A page another session removed is not reported;
its record still advances, so a page that returns is reported as changed. A notice
never carries page contents and never names a page the
session has not read. The session tracks at most the 32 pages per scope it
most recently read with `memory_read`; reading a 33rd stops tracking the least
recently read one (its own writes update a tracked page's record without
changing its place). Page records survive compaction; a resumed session starts
with none. Missing and revoked states still
supersede the previous current context, and unavailable storage is not
presented as freshly read. A read of a known index that misses the refresh's
wait, or that the session's own write made stale, observes nothing and changes
nothing at that boundary. A late read that later completes is still a genuine
read: the next turn-start boundary publishes it rather than reading again, so a
slow read never starves the refresh. A stale one is discarded and read afresh.
Historical context remains recorded history.

The projector turns each section of a memory-context message into its own
transcript item, so web and native transcripts show each section as a standalone
**Refreshed my memory** notification from the Tools level up. Chat and Intent
show the actions view instead, where every action is a one-line intent proxy, so
no refresh row appears there. Where it shows, it starts collapsed at every
detail level, including Full, with System events either on or off. General
expansion defaults do not open it. Expansion shows the scope, index state and
formatted index through each client's Markdown renderer. Unavailable and revoked
states remain visible on the collapsed row; truncated indexes retain their
truncation label. A separately folded **Source** preserves the section's complete
recorded text, including content Markdown cannot display. Native resolves that
original from the retained conversation when
the row opens, so its display-size limit does not clip Source or the malformed
fallback. Both clients use the shared payload validator; an observation
that cannot be decoded, including an index change or page notice section, opens as its original text without blocking later valid
observations. Disclosure choices belong to the session and item and survive
remounts and detail-level changes. Native stores the refresh and Source choices
independently, also scoped by hub; folding the refresh preserves its Source
choice. Live and reloaded history use the same projection without changing model
context or memory files. CLI context presentation remains unchanged.

A `memory_read` of a text page other than `MEMORY.md` that is longer than 4096
bytes ends with a note giving its size, rounded to KB. When the session can
load and follow the gardening-memory skill (it has the save tools, so it is
never a delegate, `use_skill` is callable and the skill is advertised to the
model), the note says to use it to learn how to fix the
page; otherwise it says a memory page should hold one fact. The index is never
noted as long; its projection counts what it leaves out.

Memory tool calls are separate from these automatic index observations. The CLI
transcript still uses the generic tool-result path, while AppWire web and
native clients render memory tool calls with dedicated step renderers: the step's
words, a saved page for a write and a diff for an edit. There is still no memory
management UI or RPC.

Archived memory-context turns reconstruct as user-role evidence, preserving
their kind, body and order without crossing tool-round boundaries. Text-only
memory updates can join a Responses continuation delta after a valid active
anchor. Compaction without a new valid anchor still requires full history;
unsafe content and the other continuation eligibility checks remain unchanged.

Pages carry frontmatter. `memory_write` writes `when`, and Evener adds `updated`
and `by`; older pages may also carry `description`, `tags` and `evidence`, and keep
rendering. A page without a `when` or a description still appears, under its
fallback description. Other content has no required schema, extension or link
rule. An optional `log.md` is ordinary model-authored content, not a
runtime-maintained change log.

The bundled `gardening-memory` skill is explicitly activated through
`use_skill`. It supports small editorial passes: check evidence, correct
contradictions, remove duplicates, split sprawling pages, fix `when` lines and
tags, merge pages that share tags, delete stale pages, and remove recorded
approvals, plan status and progress while keeping any durable fact on the same
page. It does not activate automatically or run background work. It is
advertised in a session's skill catalog, and loads, only while the session can
save memory: a delegate, a `--disable-memory` session, or a root whose profile
denies a save tool does not list it in its skill catalog and cannot activate
it, and a refusal fails visibly instead of delivering instructions the session
cannot follow.

## Generated index

A scope's `MEMORY.md` is not a file. Evener renders it from the scope's pages
whenever it is needed, in [`memory_index_render.go`](../../agent/memorypages/memory_index_render.go)
and [`memory_page.go`](../../agent/memorypages/memory_page.go). A hand-written root index
from earlier builds stays on disk until migrated (see **Migration**). Every
rule here about a root `MEMORY.md` ignores letter case, since `memory.md` names
the same file on macOS's default filesystem.

**What counts as a page.** Every regular file under the scope root, in
subdirectories too, except a path with a segment starting with `.` (the rule
`memory_search` uses) and a file named `MEMORY.md` at the root. The listing
never enters a dot directory, so a `.git` in the scope costs it nothing.
Symlinks are skipped, as scope confinement already refuses them. The listing goes 64 levels
deep, so a file inside more than 63 nested directories is not listed: it never
appears in the index and migration never describes it. Only `.md` files are
parsed for frontmatter. Any other file, or a page that cannot be read, renders
with its filename as the description and no `(no description)` marker.

**Page format.** A page starts with YAML frontmatter, parsed with
`agent/internal/frontmatter`. Its lines may end in `\n`, `\r\n` or a lone
`\r`; every page reader and the stamping below treat the three alike, so a page
saved with CRLF line endings keeps its frontmatter:

```markdown
---
when: When code stores, computes or prints a money amount
updated: 2026-10-08
by: <session id>
---

# Money is integer cents
Prices are stored and computed as integer cents...
```

`when` is one line saying when a future session needs the page: the moments it
would otherwise get this wrong, at the level that covers all of them. The index
line shows it. A non-string or empty value counts as missing. A page written
before `memory_write` took fields may also carry `description`, one line whose
newlines collapse to spaces when it is rendered; a value that is not a YAML
string counts as missing. The index line shows a page's `description` only when
it has no `when`. `tags` is a YAML list, and commas split
each item — a single string, number, or boolean included — into one tag per
part; each tag is lowercased, trim characters (hyphens, `;`, quotes, brackets,
braces) at the tag's edges and around each word are dropped, internal
whitespace and hyphen runs collapse to a single `-`, and empty and duplicate
tags are dropped. Tags are plain:
there is no primary tag, reserved tag or type field. `evidence` is free-form and
never rendered in the index; it is for whoever reads the page. Unknown keys are
kept untouched and ignored.

**Fallback description.** When `description` is missing or empty, the line
uses the page's first Markdown heading, else its first non-blank body line, cut
to 120 characters and followed by `(no description)`. Whitespace runs in the
heading or line collapse to one space. A page that has a `when` is never marked
`(no description)`, in the index or in any listing of pages:
its `when` stands in for the description. A page whose frontmatter
does not parse is still a page; it renders as
`<fallback> (no description) (frontmatter unreadable)`.

**The rendered index.**

```text
Tags: formatting (3), money (2), vitest (6)
- [cents.md](cents.md) — Formatting or storing a price [money, formatting] (updated 2026-10-08)
- [vitest/loader.md](vitest/loader.md) — read-only Vitest needs --configLoader runner [vitest] (updated 2026-10-07)
```

The `Tags:` header lists every tag with its page count, alphabetically, and is
omitted when no page has tags. Lines run newest `updated` first. A page with no
`updated` sorts by its modification time's UTC date and shows no date; an
`updated` that is neither a YAML date nor a `YYYY-MM-DD` string is ignored.
Ties order by path. Pages whose frontmatter is unreadable come after every
other page, ordered by path: a broken page's file date says nothing about what
it holds, so a freshly touched one never crowds the newest pages out of the
projection. The link text is the page's path, so a heading change never
changes a line; `[tags]` and `(updated …)` are left out when empty. A `]`
or `\` in the path is backslash-escaped in the link text. A path holding whitespace, a
parenthesis or a backslash, or starting with `<`, is written in angle brackets
(`[my notes (old).md](<my notes (old).md>)`), with `\`, `<` and `>` inside escaped, so
the link names the whole path. A file whose name holds an ASCII control
character other than tab, which `memory_write` refuses but a file can still
have, gets no link. Its line is the path as a JSON string, then a note, with no
link text, description, tags or date: `- "bad\nname.md" — (no link: the name holds
a control character, shown JSON-escaped; read or delete it, and save its
content under another name)`. A name that also holds invalid UTF-8, which no JSON
string or tool call can carry, is quoted with `\x` escapes instead, and its note
says to rename or remove the file outside the tools. So every page stays one line. A scope with no
pages has the `missing` state.

When the rendering passes the 8 KiB projection budget, the projection keeps the
header, then the newest lines that fit, then one closing line such as
`Not shown: 9 pages (vitest 4, indexeddb 3, untagged 2).` A page counts once
under each of its tags; tags are ordered by count, highest first, then by name,
with `untagged` last, and one page reads `1 page`. In this projection the
header and the closing line each list only the most-used tags (ties by name)
that fit in 512 bytes, then `and M more tags`, so a scope with hundreds of tags
still shows its newest pages; the header keeps its kept tags alphabetical. The
whole index that `memory_read` returns lists every tag. The line counts and names no
routes; the index section's heading says the index is partial and that its last
line counts the pages not shown.

**Reading and writing it.** `memory_read` of `MEMORY.md` at the scope root renders the whole index with no size cap, paged by `offset` and
`limit`, or returns `This scope has no pages yet.` `memory_search` skips a
root `MEMORY.md`, including a hand-written one not yet migrated; a search
naming it returns nothing, but an invalid pattern or malformed glob braces are
still an error. A search result names a file whose path holds a control
character as a JSON string, so each result stays one line. A search cut off at
its result cap ends, after a blank line, with a note saying so and how to see
the rest. `memory_write`,
`memory_edit` and `memory_delete` of `MEMORY.md` at the scope root are refused:
"MEMORY.md is generated from each page's
frontmatter; edit a page's when line or tags instead". `sub/MEMORY.md` is an
ordinary page. `memory_write` and `memory_edit` of a path holding an ASCII
control character other than tab, such as a newline, are refused too: "memory
path holds a control character, such as a newline; choose a name without one".
No index line can link to such a path. `memory_delete` still takes one, so a
file named that way outside the tools can be removed. Deleting a page needs no
index repair; its line is gone from the next rendering. No memory tool removes a
directory, so `memory_delete` also removes the directories a deletion leaves
empty, up to the scope root.

**Writing a page.** `memory_write` takes `scope`, `file_path`, `when` (a
required, non-blank line) and `content` (the page's Markdown), and no other
property. Evener writes a frontmatter block holding `when`, stamps the page
(below), then writes the content.
Writing a path that exists replaces the page whole. Two calls are refused and
write nothing: a blank or missing `when` ("memory_write needs a when: one line
saying when a future session needs the page"), and a `content` that opens with a
frontmatter block ("page Markdown starts with a frontmatter block; remove it and
supply the when line separately"). `memory_edit` stays
a plain string edit, so a session changes a page's `when` by editing its
frontmatter line or by rewriting the page with `memory_write`.

**Stamps.** When `memory_write` or `memory_edit` writes a `.md` file that
counts as a page, Evener sets `updated: YYYY-MM-DD` (UTC, written unquoted so
it reads back as a YAML date) and `by` (the session's full id, YAML-encoded)
in the bytes the tool writes, creating a frontmatter block if there is none and
keeping every other byte, except that a stamped page's line endings become
`\n`. Frontmatter Evener can't safely edit in place is left
unstamped. The stamps land in the tool's one write, never a second
read-modify-write, so a stamp cannot undo another session's later write or
delete of the page. A failed write writes nothing. Before stamping, a
top-level `description`, `when` or `evidence` value YAML can't read as written, such
as an unquoted scalar holding `: ` or ending in `:`
(``description: like `shop: add Count` ``), is written as a quoted
YAML string, when that makes the frontmatter parse, so the model needs no
second call to fix it. A page left without a `when` (an edit removed it, or
it never had one) gets a note asking for a `when`, whether or not it has a
description. A page whose frontmatter still does not parse is left as written
and gets its own note asking to fix the YAML. `memory_write` of a page writes a
`when` by construction, so its result carries no note.

**Migration.** The first time a session with `memory_write`, `memory_edit` and
`memory_delete` (so never a delegate) renders a scope that still has a real `MEMORY.md` at its root,
it moves the old index into the pages; on a case-sensitive filesystem every
case variant is migrated. Each line that links to a page in the scope
(`[text](path)`, `[text](<path>)` with backslash escapes, or a bare `path.md`)
gives that page a description: the rest of the line, with the link, list
markers and separators stripped, or the link text when the rest is empty. A
link target names the listed page it spells whole, else the page before its
`#` fragment, so `a#b.md` can be a page so named and `cents.md#rule` is
`cents.md`. A generated line with no link (a quoted name holding a
control character, then its note) names no page, even when its escaped name
ends in `.md`. A bare path
counts only when nothing path-like follows `.md` (`a.md.txt` and `a.md/x` name
no page). A link whose letter case differs from a page's names that page when
exactly one page matches it ignoring case. A linked page that exists and has no
description gets it; a page that already has one keeps it, and a page whose
frontmatter can't take it is left alone (the backup keeps its line). The first
line giving a page a description wins (a line naming it with nothing to say
claims nothing), except that within one index a link in the page's
exact case wins over an earlier line naming it in another case. Across indexes,
the one named exactly `MEMORY.md` is read first, and an earlier index wins over
a later one. Migration does not stamp. Each old index is then moved to a
`.MEMORY.md.pre-generated` backup, a dot name that is never a page or searched,
numbered `.2`, `.3` and so on when taken. This matters while older Evener builds
still share the scope, since one of them can write `MEMORY.md` again after
migration. No backup is ever replaced or removed; an index whose bytes repeat an
existing backup is removed instead of backed up again. If the move fails for
any reason other than a taken name (for example a filesystem without hard
links), the old index stays and each later rendering retries. A page that fails
to write does not stop the others, but leaves the old index in place. A failed
migration never blocks rendering; the next rendering retries. Other sessions
render the pages as they are, with fallback descriptions, until a writing
session migrates.

Migration takes no lock, because no cross-session memory lock exists and it
does not need one. It is idempotent: two migrators read the same old index and
write the same descriptions, a page that already has a description is skipped,
and a move that finds `MEMORY.md` already gone counts as done. The move writes
the bytes it migrated as a backup copy of their own, linked into place so it
never replaces an existing backup (a taken name moves on to the next free one),
and removes `MEMORY.md` only when it still holds those bytes. To check that
without a window, it first renames `MEMORY.md` to a private
`.MEMORY.md.migrating-…` name, which captures the file atomically; a captured
index an older build rewrote goes back to `MEMORY.md` (or to a backup of its
own if `MEMORY.md` was written yet again) for the next rendering to migrate. A crash midway
leaves some pages described and the old file in place, under `MEMORY.md` or
its private name, which migration also picks up, so the next rendering
finishes the job.

## Faults, recovery and concurrent work

A missing automatic index means empty context and creates no index content.
An explicit missing `memory_read` still fails normally. Setup failures and
unreadable storage remain unavailable, not an empty or rebuilt wiki. The
healthy scope and ordinary session work continue. Automatic refresh has a
finite wait and admits no overlapping index reads per scope. A late abandoned
read is discarded; later access or model boundaries retry and can recover
without restarting the session.

The session requalifies each fixed scope directory beneath its captured host
anchor before admitting memory access. A regular directory restored at that
scope becomes usable in the same session. Symlink replacements remain refused,
and replacing the host pathname cannot redirect the captured authority.
Unchanged directories reuse their environment and read-before-write state.
Replaced environments retire only after admitted index and native operations
finish, including operations paused before filesystem I/O. Close does not wait
for stalled storage, and those late operations own their eventual retirement.

Each write/edit/delete changes one file using the shared filesystem primitive.
Each page edit is its own call, not a wiki transaction; the index follows the pages. There is no
revision check, replay receipt or stronger concurrent-edit guarantee. A whole
file write can overwrite another writer's changes. Read first, prefer focused
edits, and reread after a conflict or uncertain response before retrying.
Underlying errors and applicable read-before-write warnings remain visible.
Oversized output uses existing retained artifacts and `read_transcript` recovery.

Deletion admits only a regular file through captured-parent metadata, without
reading its body or requiring file read permission. Parent permissions still
govern removal. Missing files or parents are a no-op, while directories, symlinks
and special files are refused. Success reports removed or already absent, not
whether an unlink occurred. A leaf swapped after admission can still lose a
replacement non-directory entry, but cannot redirect traversal or remove a
directory. This is not an atomic file-identity check.

## Forgetting and lifetime

Forgetting means model-directed search and separate edits of active copies,
including any maintained log. Deleting a page removes one file and its index
line; repairing links from other pages is separate. There is no automatic consistency repair, old-body
archive or trash folder. Search inherits ordinary grep's dotfile and gitignore
exclusions, so it is not an exhaustive erasure tool.

Logical removal from the active files does not erase original transcripts,
retained output artifacts, provider requests or user backups. Session/history
deletion, worktree removal, compaction and daemon retirement do not own memory
deletion. Reopening the same project identity sees its surviving files.

## Per-session opt-out

`--disable-memory` defaults to false on `evener` and `evener serve`. Disabled
sessions expose no native memory tools, add no `MEMORY_CONTEXT` index context,
and perform no native wiki I/O. Sessions started with `--disable-memory` also
omit memory guidance and `gardening-memory` from their launch system prompt and
skill catalog. Ordinary tools, skills and session notes remain available;
`gardening-memory` is excluded because a disabled session cannot save memory,
exactly like a delegate or a root whose profile denies a save tool.

The same opt-out is the launch layers' `memory_enabled` option: settable per
launch and savable as the global and project launch defaults. The launch
layers, the wire and both clients spell it positively; the launch renderer
turns a false into the `--disable-memory` flag, which the daemon and session
config keep. The web sets it from Launch settings and the spawn pane's Advanced
options; the native app from Launch defaults and the new-session More options
row. Both clients gate the control on the chosen host's launch schema, so a
host that never offered the field shows no toggle that silently does nothing.
An explicit Off kept from a host that offered it survives a host change
anyway: it stays visible, and Start is held until the chosen host's schema
confirms it honors the choice — clearing it, or choosing a host that does,
is the way through — so no session silently launches with memory on. The
pre-session skill catalog a composer reads derives `gardening-memory` from the
resolved launch too, so the composer never offers a skill the started session
cannot load.

The choice is sticky across resume and compaction. Omitting the flag on resume
preserves it; passing `--disable-memory` when resuming an enabled session keeps
the recorded launch system prompt immutable while revoking the native memory
tools and `gardening-memory` skill (reported via `<environment_context>` as
`removed tools:` and `removed skills: gardening-memory`) and suppressing
`MEMORY_CONTEXT` index injection and native wiki I/O. Disabled parents dominate
fresh and restored children. There is no live toggle: the option cannot be
changed mid-session, and a resumed session can only add opt-out, never clear it.

Opt-out does not remove stored files, prior conversation or other sessions'
access. It does not revoke general filesystem permissions: unrestricted file
or shell tools can still reach memory storage if already authorized. It is a
native-feature switch, not an erasure or filesystem isolation switch.
