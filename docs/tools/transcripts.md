# Session Transcript Tools

Use `find_session_transcripts` to locate a saved session. Pass a returned
ref to `read_transcript` to inspect it. If you already have a shell
`job:` ref or a tool's `artifact:` ref, go straight to `read_transcript`.
Work within the user's task. All three sources can contain private data.

## The one rule worth memorizing

**Turn numbers are universal.** Every turn has a single `Turn N` number, shown at the
start of each outline line and in every markdown `## Turn N` heading. Those are exactly
the numbers `range` and `expand_turn` accept. There is no second numbering and no
translation step: see `Turn 58` in the outline → read `range:"55-60"` → `expand_turn:58`.

## Why these tools exist

A evener session produces an immutable `.transcript.jsonl`. After compaction, when
auditing a subagent, or when resuming prior work, the agent needs to read that record
back — selectively, because a transcript can dwarf the context window. `find` locates
the session; `read` shows it, escalating from a one-line-per-turn **outline** to
**markdown** to raw **jsonl** as needed. Everything is read-only; transcripts are never
mutated.

## Core concepts

**Transcript.** One append-only `.transcript.jsonl` per session: exactly one v2 header,
then one semantic *entry* per turn. Provider requests and responses are never transcript
records. Immutable once written.

**Model switches.** A successful explicit model switch appends a `MODEL_SWITCH`
turn. Its `message` is display text; `turn.model_switch` carries the resolved
configuration identities for readers that need model history:

```json
{"old_provider":"openai","old_model":"gpt-5.4","new_provider":"anthropic","new_model":"claude-opus-4-6","context_window":1000000,"context_window_source":"snapshot"}
```

`context_window` is the window the session budgets against after the switch (the
assumed window when the new model's is unknown) and `context_window_source` is where
it came from: `live`, `overlay`, `config`, `snapshot` (catalog data, including the refreshed models.dev cache; an alias reports the source of its target's figure) or `assumed`. Both are omitted
on switches recorded before they existed.

Provider fields identify configured provider instances, and model fields identify
selected model IDs. These describe the configured transition, not a provider's
response-reported model or automatic per-request fallback. The turn timestamp is
when the switch marker was recorded. Rejected switches do not append a marker.

Earlier v2 switch markers have no `model_switch` object; their structured
transition is unknown, and readers must not recover it by parsing display prose.
Evener's strict decoder rejects fields its build does not know, so an older
binary cannot read a transcript containing this field. Upgrade transcript
readers together with writers; this addition does not change format version 2
or introduce a migration or permissive decoder.

**Provider finish reasons.** Assistant turns carry the provider's normalized
finish reason in `turn.response_finish_reason`: one of the canonical categories
`stop`, `length`, `tool_calls`, `content_filter`, `error`, `other` or
`pause_turn`. A `TURN_FAILURE` entry recorded when empty responses exhaust
their retry budget carries the final empty response's normalized reason in the
same field. The field is omitted on turns recorded before it existed and when
no provider finish reason was reported; existing transcripts without it decode
with it empty, while an older binary that does not know the field rejects
entries carrying it under the strict decoder. It is metadata only and does not
change conversation replay; empty no-phase responses skipped from history
remain absent from the transcript and model history.

**Turn number.** The addressing unit across both tools. A 0-based index over *entry*
lines (the header does not advance it). It is what every tool emits
and accepts — outline lines, markdown headings, `range`, `expand_turn` — so they compose
without translation. (Internally this is a derived index, not the on-disk line counter;
that counter is never shown to the agent.)

**Session kind.** Derived, not stored. One of exactly: `root` (top-level), `subagent`
(spawned by another session), or `fork` (branched from another).

**Transcript refs.** Sessions are named by opaque, traversal-safe refs:

- `local:<sessionID>` — a session in the **current** project bucket.
- `proj:<project-id>:<sessionID>` — a session in a **sibling** bucket.

Refs are the only session handle the model is given; raw filesystem paths and bare
session IDs are never required. A bare session ID and `"current"`/omitted (the live
session) are also accepted wherever a ref is. The ref parameter is `transcript_ref`
wherever a session is read; ref-valued *filters* on `find` (`children_of`) are documented
as taking a `transcript_ref` too, for one consistent ref vocabulary.

**Buckets and scope.** Each project gets a state-dir *bucket* keyed by its readable
canonical project ID. The main checkout and linked worktrees share a bucket; a distinct
clone gets a distinct bucket. Discovery scope is `current_project` (this bucket; the default) or `all_projects`
(sibling buckets). Under a flat state dir with no project root, `all_projects` degrades to
`current_project` and says so via `scope_applied`.
A symlinked `evener/` or `evener/projects/` layout prefix causes `all_projects` to
return an error rather than silently degrading to `current_project`.

**Result tool.** The `communicate`-style tool whose call carries a session's final answer.
Its name comes from session metadata (default `communicate`); the renderer shows that
call's `content` as assistant text rather than as a tool card.

## `find_session_transcripts` — which session?

Cross-session discovery, and nothing else. Composable filters, **one** response shape.

**Parameters** (all optional):

- `query` — text to match. Case-insensitive **substring** (no regex, no boolean
  operators); matches session metadata (title, prompt, model, …) and a bounded scan of
  transcript content. Omit for the plain catalog.
- `children_of` — a `transcript_ref`; restrict results to the sessions that ref spawned
  (its subagents and forks). This is the "what did this session spawn" view — a filter,
  not a separate mode or a thing that gets read.
- `kind` — `root`, `subagent`, `fork`, or `any` (default): keep only sessions of that
  lineage kind.
- `has_children` — boolean: keep sessions that spawned children (`true`) or that spawned
  none (`false`).
- `min_turns` / `max_turns` — keep sessions with at least / at most that many turns.
- `updated_after` / `updated_before` — RFC3339 bounds on a session's updated time.
- `scope` — `current_project` (default) or `all_projects`.
- `limit` — max matches (default 10, hard max 50).

The metadata filters are applied before any transcript is opened, so they never
consume the content-scan budget, and they compose with `query` and `children_of`
alike. An out-of-range pair (`min_turns` over `max_turns`, `updated_after` after
`updated_before`), an unknown `kind`, or an unparsable timestamp returns
`invalid_request` rather than being silently ignored.

Registered `strict:false`, so the model omits the filters it isn't using. There is no
session-selector parameter and no mode switch: catalog, content search, and
children-of-a-parent are just which filters you set, and all return the same records.

**Response:**

```
{ "matches": [ {
    "transcript_ref"?, "kind", "title", "updated_at", "approx_turns",
    "parent_ref"?, "project"?, "is_current"?, "snippets"? } ... ],
  "scope_applied": "current_project" | "all_projects",
  "scanned"?: int, "scan_truncated"?: bool }
```

- With **no `query`**, `find` runs **no content scan** — metadata only (cheap), scaling
  to thousands of sessions. `snippets`/`scanned`/`scan_truncated` are omitted (meaningless
  without a scan).
- With a **`query`**, it matches metadata first, then opens transcripts for a **bounded**
  raw-text scan (200 newest). When the scan stops early, `scan_truncated:true` reports the
  partial coverage; `snippets` carries the matching excerpts (search results only).
- A metadata-only match (a hit on the title or original prompt) carries one bounded
  `snippet`: role `user` for the original prompt, or role `title` when only the title
  matched. Its `seq` is `-1`, a display marker, not a turn address — a subagent or fork
  can inherit context ahead of its own assignment, so the matching text need not live at
  turn 0. Do not pass a metadata snippet's `seq` to `read_transcript`'s `range` or
  `expand_turn`.
- With **`children_of`**, results are restricted to sessions whose parent is that ref's
  session. A `local:` or `proj:` ref resolves the parent's bucket and ID from the ref
  alone — **no transcript is opened, not even the parent's** — and children are looked up
  in the parent's own bucket, so a `proj:` parent finds its children in that sibling
  project. A bare session ID is resolved cross-bucket via the same shared search
  `find` uses (`findBareIDBuckets`), so a parent whose transcript lives in a sibling
  or legacy-named bucket is found without a ref.
- Only sessions that are actually readable (have a transcript on disk) are returned.
  `transcript_ref` is present for matches in a grammar-valid bucket, but omitted
  (omitempty) for a match in a legacy-named bucket whose name fails
  `ValidateProjectID` — no `proj:` ref can address it, though a bare ID or
  `local:` ref (when it is the current bucket) still resolves.
- `kind` is one of `root` / `subagent` / `fork`. `parent_ref` (a `transcript_ref`, present
  only for non-root sessions) is the lineage handle — pass it back to `read` or as a
  `children_of` filter. `approx_turns` is the metadata turn count and is deliberately
  *approximate*; it can differ from a `read` outline's exact `turns_total`. `is_current`
  flags the live session (which also sorts last), so you don't audit yourself by mistake.

## `read_transcript` — show me retained evidence

Views one session at one of three verbosities, selected by `format`, reads the
bounded retained output of a shell `job:<job_id>` ref, or reads an exact
truncated-result `artifact:<id>` capability. A delegate is not a job: use the
stable delegate's session `transcript_ref` from `delegate`, `job_status`, or
`job_list` to read its conversation.

**Manager hub projection.** With Manager enabled, `read_transcript` also accepts
`hub:{ref,itemLimit}` for a bounded page of the selected session's turns, with
`hub:{ref,cursor,itemLimit}` for older pages. These are the hub's typed turn
records, not a local `.transcript.jsonl` rendering. `hub:{ref,jobId,maxBytes}`
reads retained job output; use its returned `followUps` with `beforeBytes` to
page backward in lifetime bytes. A job's handle always contains its canonical
owner ref and job ID; a coincidentally named job in another source cannot be
read through this handle. The hub rejects local-only `format`, `range`,
`expand_turn`, `offset_bytes`, `output_match`, artifact refs and other ordinary
arguments in the same projected call. Pages remain below the result cap and
report their continuation; an output page never starts before its retained
start. Ordinary local reads below retain their existing format and behavior.

Manager input and approval decisions use the existing human mutation owners
and persist `actor.kind: "manager"` and the Manager's ref on the target's
history items. A watch notification is not an answer to a question, and its
text is not proof of completion: inspect the worker's recorded
`observation.terminalAccepted`, `endTurn` and `endReason` for accepted terminal
evidence. If a local Manager watch is interrupted, read retained history to
recover missed evidence before re-registering an ended watch. This does not
establish remote `job_watch` support.

**Parameters:**

| Param | Applies to | Meaning |
|-------|-----------|---------|
| `transcript_ref` | all | session ref / bare id / omitted = current session, `job:<job_id>` for shell output, or `artifact:<id>` for retained tool output |
| `format` | session | `outline` \| `markdown` (default) \| `jsonl`; job refs reject explicit formats other than `markdown`, and explicit `markdown` is a neutral no-op |
| `range` | session | turn window; defaults to the last 40 turns |
| `expand_turn` | session markdown | any semantic `Turn N`; returns byte-paged exact `transcript_v2_jsonl` for that turn or its assistant/result span |
| `offset_bytes` | session expansion, shell job, artifact | continuation or raw-page start; shell offsets use lifetime coordinates |
| `output_match` | shell job, artifact | bounded RE2 line search (maximum 65,536 characters) |
| `context_lines` | shell job, artifact search | 0–10 lines before and after each match; requires `output_match` |

Registered `strict:false`, so every parameter is optional. Models whose strict
schemas emit every key send placeholders for the ones they mean to leave out,
and those read as absent. On any ref, the string `"null"` stands for an absent
`range`, `expand_turn`, `offset_bytes`, or `context_lines`, and for `format`
except on an artifact ref, which judges it. `output_match` `"null"` reads as
absent on a session ref only; on a job or artifact ref it is a regular
expression and searches for the text null. On a session ref a
JSON `null` does too, as do an empty `output_match`, a zero `context_lines`,
and a zero `offset_bytes`, because a session ref has no search and an
expansion starts at byte 0 anyway. `expand_turn` 0 stays, since Turn 0 is a
real turn. A nonzero `offset_bytes` without `expand_turn`, a nonzero
`context_lines` without `output_match`, or a non-empty `output_match` on a
session ref is still refused. On a job or artifact ref `offset_bytes` 0 is a
real request for the first raw page. The three formats are one
escalating ladder — outline to see the shape, markdown to read it, JSONL to inspect its structure —
and each session read returns the same envelope skeleton (`transcript_ref`?, `format`,
`content`, format-specific `meta`); `transcript_ref` is omitted when the session lives in a
legacy-named bucket whose name is not a valid project ID. A shell-job ref defaults to bounded markdown;
an explicit `offset_bytes` returns a fixed 16 KiB raw page, and `output_match`
returns bounded exact line matches. An `artifact:<id>` ref reads the same paged or
searched evidence shape without job status. API-log selectors are not part of
this tool.

**`range` grammar** (over `Turn` numbers, length = `turns_total`):

- *omitted* → the **smart default**: the last 40 turns.
- `last:N` → the last N turns.
- `start:N` → the first N turns.
- `N-M` → Turn N..M inclusive (N>M clamps to empty).

A **malformed** spec does not error: it falls back to the default, sets
`meta.range_warning`, and surfaces a one-line warning in the content, so the model cannot
silently reason from the wrong window.

### `format: "outline"` — the cheap map

One line per turn: far more scannable than the body, and the right first look at the
*shape* of a session.

```
{ "transcript_ref"?, "format":"outline", "turns_total",
  "content": "<one line per turn>", "truncated", "elided_turns", "hint" }
```

Each line is dot-separated, empty segments dropped, **starting with its Turn number** (the
number `range`/`expand_turn` take):

```
58 · Assistant · exec_command · "run tests" · ok · 18 lines [truncated]
```

A stable delegate lifecycle turn (`delegate`/`delegate_send`) replaces the size
note with one **audit-pivot bracket per lifecycle call**, so the durable child
session handle is right in the map without inventing an activation job:

```
27 · Assistant · delegate · delegate[status=completed child=local:01KT…]
```

`range` applies to outline too: a windowed outline (`range:"last:200"`) is how you map a
huge session without dumping all of it. The outline is **always bounded** — over the
conversation budget it keeps a head and tail of lines and drops the middle under an honest
`… N turns elided …` marker — so it is never an unbounded wall even with no range.

### `format: "markdown"` (default) — read it

Condensed conversation: assistant text and thinking in full (or head+tail truncated inline when oversized), tool results truncated.

```
{ "transcript_ref"?, "format":"markdown", "content_type":"text/markdown",
  "content": "<markdown>",
  "meta": { "turns_total", "range", "turns_rendered", "truncated", "elided_turns",
            "skipped_corrupt_lines"?, "range_warning"? } }
```

The first thing in `content` is a header that **says what you're looking at**: the
session, and — crucially — the window. A default read states it plainly, e.g.
*"Showing turns 84–123 of 124 (the last 40). For the whole shape use format=outline; for
earlier turns set range."* So a default read never silently masquerades as the whole
session.

Rendering rules:

- **Conversation grouping** — `## Turn N — User/Assistant/Steering/Summary/Checkpoint`
  headings (the same `Turn N`). `SYSTEM`/deprecated `TOOL` turns render as a one-line
  omitted note; unknown kinds get a labeled note. Nothing is silently dropped.
- **Reasoning shown** — assistant thinking and text render in full in recorded order when within the conversation budget, and degrade to an inline head+tail excerpt with an `expand_turn` recovery pointer when oversized.
- **Tool-call condensation** — calls render as condensed cards under a **Tools** block:
  `- [status] \`name\` — intent: <X> — input: <summary>`. Intent comes only from an
  explicit `intent` arg, never inferred. Input summaries are
  per-tool and never dump file contents or full edit strings.
- **Tool-result pairing** — results pair to calls by **call ID**, never by adjacency. A
  result whose call is not in the rendered slice collects under a **"Tool results without a
  shown call"** section with an honest note — the call is outside the range, or absent after
  a historical repair; not corruption.

### `format: "jsonl"` — inspect the semantic format (debug hatch)

The bounded transcript-v2 JSONL for the range: one header followed only by semantic
entries. It contains neither the system prompt nor provider request/response records.
This is rarely what you want: reserve it for debugging transcript structure. For
comprehension, use markdown; for provider forensics, use `evener doctor apilog <selector>`.

```
{ "transcript_ref"?, "format":"jsonl", "content_type":"application/x-ndjson",
  "content": "<raw lines>",
  "meta": { "lines_returned", "truncated", "skipped_corrupt_lines",
            "hint":"semantic transcript JSONL; for comprehension, re-read with format=markdown.",
            "range_warning"? } }
```

### Shell `job:` evidence

Use the entire `job_…` ID from a shell result or notice. Prefix it with
`job:` once. For example, replace `JOB_ID` below and pass the object to
`read_transcript`.

```json
{"transcript_ref":"job:JOB_ID","output_match":"^FAIL","context_lines":2}
```

- Omit search and offset fields for a bounded markdown view. Check
  `meta.truncated`. A `dropped_bytes` count in the content tells you
  how many bytes Evener discarded.
- Search uses RE2 on retained lines. Inspect `matches`, `total_bytes`,
  `search_complete`, `skipped_partial_prefix`, and
  `skipped_oversized_lines`. Stop at `search_complete: true`. Any
  continuation then points to a running job's unfinished line. Save
  it for when new output arrives or the job ends.
- For raw bytes set `offset_bytes` alone alongside the ref. Offsets
  count from the start of the original stream. Each page covers up to
  16 KiB. Decode `page.data` using `page.encoding` and read
  `page.total_bytes` for the size of the stream so far.

Pages and searches include `retained_start_bytes` and `job_status`
(`running` or `terminal`). For another raw page or an incomplete
search, repeat the same operation with `continuation.offset_bytes`.
Omit `range` and `expand_turn`. The only explicit job format,
`markdown`, leaves each operation unchanged.

For `job_status: terminal`, read the retained output directly.
For `running`, Evener normally notifies the owner at completion.
Ask another owner to relay the result. For an ACP child, use its
report or the retained `job:` output. A native delegate with
`watch_parent` can watch its parent for `job.notification`. A parent
can watch a running direct native delegate for the same event.

Check your job after registration and on each signal, even if the
frame names a different job. Session watches skip past events and
can replace a pending frame with a later one. A shell job ID
accepts output and progress watches only. Avoid polling.

An exact local ref can reach a different session or project under the
same state home. Read only output the user authorized. A read cannot
stop a job or subscribe to events. A missing owner journal, ambiguous
lookup, or pruned output can prevent a read. See
[local job lookup](../internals/job-control.md#reading-job-output).
For a delegate, read its session `transcript_ref`.

### Truncated-result `artifact:` evidence

When a tool cuts a result short, look for `Full output: artifact:…`.
Copy the entire ref. The root session and its delegates share one
temporary store. Use it before shutdown or idle retirement. A saved
conversation can still contain a ref after the underlying data expires.

The artifact contains what the tool returned before Evener applied
its generic size limit. If `grep` stopped at a match limit or a file
reader returned only one page, the artifact cannot recover what the
tool never returned. A preview can also be short without carrying a
ref. For a background shell, check the `job:` ref.

#### Find an omitted line

Replace `ARTIFACT_REF` with the complete ref, including `artifact:`.
For a broad grep, start with the original pattern. Adapt it to the
saved text. Grep can prefix a hit with a path and line number. A
pattern like `^FAIL` misses `12:FAIL`. Try `FAIL` or use `(?i)fail`
to ignore case. The original grep options do not carry over. Context
comes from neighboring lines of the saved result and can cross files.

```json
{"transcript_ref":"ARTIFACT_REF","output_match":"FAIL|panic","context_lines":2}
```

1. Read `matches[].line` with `before` and `after`. The byte position
   is `line_start_byte`. Start there to page around a hit. Context
   ranges can overlap.
2. While `search_complete` is false, repeat the search with
   `offset_bytes` set to `continuation.offset_bytes`. Preserve the
   expression and context. The next line can already have appeared
   as context. A supplied offset starts a fresh scan at that byte.
   Use a line boundary to avoid matching a suffix as a whole line.
3. Inspect `skipped_oversized_lines` even on a complete search. Each
   interval gives `start_byte` and `end_byte`. Try less context or
   read the bytes directly. A skipped interval may contain a match.

[Search](../../agent/internal/retainedoutput/read.go) returns up to 100 matches
with at most 64 KiB of serialized match data per call. It reports up to
100 skipped intervals at a time. Lines over 64 KiB and matches whose
encoded text and context alone exceed the budget can be skipped.
An artifact's last line counts even without a newline.

For a shell log, `skipped_partial_prefix` reports a leading fragment
omitted from search. Evener assumes a partial first line if an older
pruned log lacks the boundary flag. Even a complete search can miss
that text. Read raw bytes from `retained_start_bytes` to inspect it.

#### Recover every byte

Pass just `transcript_ref` for the first page. Omit `format`, `range`,
and `expand_turn` for all artifact operations. A page starts at
`page.offset_bytes` and contains up to 16 KiB of the original bytes.
Use `page.data` as UTF-8 when `page.encoding` is `utf8`. Decode
`base64` pages before joining them. A page boundary can split a
character.

Pass `continuation.offset_bytes` as the next `offset_bytes` until
there is no continuation. Check that the sum of `page.bytes_returned`
from byte zero equals `page.total_bytes`. An offset at the end returns
an empty page. An artifact always starts at `retained_start_bytes: 0`
and omits `job_status`.

| Signal | Next step |
| --- | --- |
| `retention_failed` | Use the surviving excerpt. Tell the user what is missing. Check the original action's effects before considering a rerun. |
| `invalid_request` | Check the exact ref, offsets, pattern, and arguments. A path cannot replace a ref. |
| `artifact_expired` | The ref is unknown in this tree. Look for a durable source such as the saved result or a job log. |
| `artifact_unavailable` | Evener could not open or read the data. Treat it as missing evidence. |

See [retention and cleanup](../../agent/internal/artifactstore/README.md)
for the store's budgets, inheritance, and failure handling.

### Provider forensics

The model-facing `read_transcript` tool does not expose API-log selectors or request/
response bodies. Use `evener doctor apilog <selector>` for private attempt metadata and
aggregates. Credential values remain excluded from that diagnostic surface.

## Truncation and size budgets (markdown)

The registry gives these tools a default limit of 600,000 characters.
An embedding application can set a lower limit in `ToolOutputLimits`.
Session markdown requires complete delivery of its envelope and fails
if the registry would cut it. Other responses, including artifact pages
and search results, can be clipped. If the JSON is incomplete, check
the limit before retrying. Following a new receipt for the clipped
response can repeat the problem.

1. **Per-result line clamp.** In the condensed (non-`full`) view, each rendered result line
   is clamped to `resultLineMaxRunes` (300) characters. This bounds a result with very
   *wide* verbatim lines — a base64 payload, a one-line log dump, or a `read_file` of
   another transcript. Keeping one fat result from dominating a card is what stops a single
   turn from crowding out the rest of a range. A width-clamped result is marked `[truncated]`
   in the outline too.

2. **Conversation budget** (`convBudgetChars`, 24k). When the selected range renders larger,
   turns are dropped to fit — **the drop direction follows the range's anchor:**
   - **Tail-anchored** (default, `last:N`): drop the **oldest** turns, keeping the most
     recent. A top marker points at the outline for the dropped span.
   - **Front-anchored** (`start:N`, `N-M`): drop the **newest** turns, keeping the front you
     asked for. A bottom marker gives the exact continue call:
     `… showing turns A–K of your requested A–M; continue with range="K+1-M". …`

3. **Hard cap** (`hardCapChars`, 200k). A rune-safe, head-keeping last-resort cap, for the
   budget-exempt `expand_turn` below.

`meta` reports the bounds honestly: `turns_rendered + elided_turns == turns_total` for the
contiguous in-range window.

**`expand_turn`** accepts any semantic `Turn N`. The markdown view keeps bounded human
evidence, while the `expansion` field returns byte-paged exact `transcript_v2_jsonl`: one
entry for an ordinary user, steering, summary, checkpoint, model-switch, or orphan-result
turn; or the minimal assistant/tool-result span needed to preserve call/result ownership.
Use the returned `offset_bytes` continuation until all exact bytes are read. Without a
`range`, the markdown shows only that turn (or its assistant/result span). With a `range`,
it shows that window, and if the named turn falls outside it, appends a labeled
supplemental section naming its real Turn number.

## The navigation loop

1. **Locate** — `find_session_transcripts({})` (catalog) or `{query}` to pick a session.
2. **Read** — `read_transcript({transcript_ref})`: markdown by default, landing on
   the most recent turns (the outcome), with a header naming the window.
3. **Map** — `read_transcript({transcript_ref, format:"outline"})` for the shape and
   the turn numbers worth reading.
4. **Detail** — `read_transcript({transcript_ref, range})` for a span;
   `{…, expand_turn: N}` for byte-paged exact evidence from any semantic turn.
5. **Descend** — `find_session_transcripts({children_of: transcript_ref})` to enumerate what
   a session spawned, then audit each child the same way.

## Design invariants

- **Read-only.** No tool mutates a transcript. Both tools declare `ReadOnly:true`.
  The registry includes `read_transcript` for job reads even without
  persistent state. Discovery requires a state directory.
- **One ref per read.** `find` does corpus discovery and never reads a session;
  `read` consumes one session, shell-job, or artifact ref.
- **One turn numbering.** What the outline and markdown show is what `range` and `expand_turn`
  take. No second index is ever exposed. `doctor_evener` / `evener doctor transcript` rows
  carry the same turn numbers (`turn`), and its `range` takes them with the same grammar.
  Entry kinds `read_transcript` omits appear there without a number; a compaction fold copy
  is omitted entirely, so it neither appears nor takes a number. One predicate decides this
  everywhere — `schema.Turn.InPublicTranscript` — so no surface can count its own.
- **Bounded replies.** Check the fields for the operation you used.
  A custom registry limit can cut a response further.
- **Honest counts and windows.** `turns_rendered + elided_turns == turns_total`; a default
  read announces it is a window; markers never let the model reason from a wrong window.
- **Opaque refs, no paths, traversal-safe.**
- **Cheap by default.** The catalog and the `children_of` filter enumerate metadata only;
  content scans are bounded and flagged when partial.

## Non-goals

- **No mutation** — no write/edit/delete/redact.
- **No within-session content search.** Navigating one session is outline → range; finding
  *which* session mentions something is `find({query})`. If a keyword index of one huge
  session ever earns its place, the clean shape is a query-filtered outline, not a `find` mode.
- **No `find` modes / no `default_read`.** Discovery is filters on one shape; the agent
  constructs the `read` call itself rather than parsing a pre-baked one (consumers found a
  baked next-call more likely to lure them to the wrong match than to help).
- **No exact catalog turn count.** Kept approximate to preserve the metadata-only cost of
  discovery; the exact count is one `read` away.
- **No retroactive ref rewriting.** Transcripts are immutable; new sessions emit refs.
