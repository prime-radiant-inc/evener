# Skill and slash command internals

How skill discovery, activation, delivery, selection input, and compaction reload work inside Evener. [Skills](../skills.md) describes the behaviour for users.

## Parsing, discovery, and diagnostics

A `SKILL.md` whose frontmatter block is missing only its opening `---` — it
begins directly with a mapping entry such as `name:` and still closes on a whole
`---` line — is read tolerantly: Evener treats the leading block as frontmatter
and reports a `missing_frontmatter_delimiter` compatibility diagnostic, advisory
in the same way as the other preserved-metadata notes. A block that starts with
a heading or prose, or that does not carry both a non-blank `name` and a
non-blank `description`, is not recovered. A leading UTF-8 BOM (`U+FEFF`) is
stripped as framing before frontmatter detection and recovery and is omitted
from the delivered body. A file saved with CRLF (or lone CR) line endings reads
like an LF one either way, and its delivered body ends its lines in `\n`.

If ordinary YAML parsing fails, Evener also recovers a single top-level,
single-line, unquoted description containing colon-space, such as
`description: LEGACY: use this skill`. Recovery quotes only that description
in memory and requires the complete metadata block to decode as one mapping.
It preserves comments and refuses continuation lines, YAML syntax such as
quotes or tags, duplicate keys, unrelated malformed content and trailing
documents. Already-valid YAML keeps its ordinary interpretation. Invocation
controls remain strict. Recovery reports an `unquoted_description`
compatibility diagnostic at Full transcript detail.

Discovery and activation share these recoveries. Neither rewrites the source;
activation delivers the complete body, and source digests cover the original
bytes. Unrecoverable metadata leaves only that skill unavailable. The session
emits a `skill_diagnostic` warning with source-specific guidance for malformed
skills and invalid controls at startup, and for a collision on the first
activation that resolves the colliding name, rather than a session failure or
daemon repair advice. Two plugin directories whose manifests share a name are
not a skill collision: the first manifest keeps the name, startup reports the
skipped duplicate plugin, and `skillDiagnostics` keeps the manifest collision,
but activating a skill of that name does not warn that it displaced either
plugin. CLI, web and native clients consume the shared warning fields.
Correcting a source restores availability at the next catalog discovery or
session startup. Retained descriptors revalidate current bytes when loaded;
there is no live filesystem watcher.

`allowed-tools` may be one string or an ordered array of strings. Evener
preserves it and diagnoses that it is not enforced: it neither grants nor
restricts tool access.

Live sessions and cold client catalog reads share this discovery order, from
lowest to highest precedence:

1. Skills bundled with Evener.
2. `~/.agents/skills/`.
3. `$XDG_CONFIG_HOME/evener/skills/` (`~/.config/evener/skills/` fallback).
4. Repository root through cwd, at each level `.agents/skills/` then `skills/`.
5. Explicit `skills_dirs` entries, in their configured order.
6. Configured plugin skills, qualified as `plugin:skill`.

Deeper project directories win over shallower ones; `skills/` wins over
`.agents/skills/` at the same level. Without a repository, only cwd is scanned.
Configured roots remain discoverable when a cold session has no recorded cwd.
**Settings → Extensions → Skill directories** shows this order on the selected
host. The Home and User config rows are session defaults: the host resolves them
from its own environment with the global launch layer applied, and per-project
or per-launch overrides can change where a particular session looks. The same
pane edits step 5's `skills_dirs` list in place.

Each public root scans its immediate children, including readable directory
symlinks. Absolute and relative links may point outside the root; discovery does
not recurse into nested collections. Symlinked roots and linked `SKILL.md` files
are also supported. Catalog sources and activation `base_directory` retain the
configured, lexical paths, not the target's canonical paths. Links grant no new
permissions or trust. Bundled skills are read directly from Evener's embedded
bundle, so they add no writable cache, lease, or materialized directory to the
host.

A broken, looping or unreadable child link produces an `unreadable_source`
diagnostic at that link without hiding healthy siblings. A directory without
`SKILL.md`, or a link to a regular file instead of a directory, is not a
candidate. Discovery is a snapshot: restoring a target makes it discoverable on
the next catalog read or session startup, not through a new live refresh. A
retained descriptor can load again after its target returns, provided the
declared identity still matches; loading uses the current bytes. Discovery and
loading do not alter the installed links or targets. Neither pins an
inode. A replacement at the same path with the same declared name
can supply new bytes.

[Discover](../../agent/skill/discovery.go) and the older
[ScanSkillsDir](../../agent/skill/skills.go) share a
[directory check](../../agent/skill/candidate.go). Use the former
for diagnostics. The latter silently skips unreadable or invalid
candidates and writes valid metadata into a map. Test discovery
with real [links](../../agent/skill/directory_links_test.go) and
[headers](../../agent/skill/description_test.go). Compare the
delivered body with the expected text and the digest with the
original bytes. Keep a healthy sibling beside the broken source.
Check the restored link both by loading a saved descriptor and
by discovering the directory again.

Plugins use first-valid-manifest reservation: later manifests with the same
plugin name are skipped even if the selected plugin has malformed unrelated
components. Skill discovery does not load those commands, agents, hooks, or MCP
components. Plugin qualification preserves the declared name separately from
the canonical catalog name. Exact names win; a bare suffix resolves only when
it uniquely identifies a plugin skill. Ambiguous suffixes have sorted candidates.

Every collision reports the winner in diagnostic `source` and the displaced
source in `other_source`. A known higher-priority name with invalid metadata
reserves its key as unavailable; it never exposes a permissive lower-priority
skill instead. Missing automatic directories are normal; unreadable sources,
malformed existing skills, and absent configured roots produce diagnostics.
A collision warning fires the first time a model or user activation resolves
that name in the session, names both sources, and does not repeat for that
name; role preloads, compaction reloads, and continuations of a recorded
source do not fire it. Startup warnings, that first-activation warning, and
full session inspection expose diagnostics; source paths are excluded from
completion and metadata inspection entries.

The model advertisement omits unavailable skills and those with
`disable-model-invocation: true`, including the `read_file` fallback when
`use_skill` is absent. User completion independently omits unavailable skills
and those with `user-invocable: false`. Full metadata inspection retains hidden
and unavailable entries, their controls, and both declared and canonical names.
These are advertisement views, not the runtime catalog: lookup retains every
known winner for runtime validation and authorization. Neither hiding nor
advertising a skill grants permissions or establishes activation history.

A skill with `disable-model-invocation: true` never appears in
`<skill-catalog>`, so post-install verification cannot rely on the catalog or
on in-session model invocation: `use_skill` refuses a fresh model-route
activation of it, and only a server-created user slash or selection grants
ordinary authorization, so an agent session cannot slash-test the skill on its
own. Verify the installed source by reading its `SKILL.md` frontmatter on disk
or through full metadata inspection.

### Which catalog can offer a skill

Separate discovery from [session availability](../../agent/skill/availability.go).
Check the winning descriptor. A file can parse correctly and
still be absent from one or both menus.

| Reader | Where to check |
| --- | --- |
| [Live model](../../agent/session_prompts.go) | Start with model entries. Apply the session's capability check. Omit the five bundled guides that load after tool calls. |
| [Live user completion](../../agent/status.go) | Check availability and `user-invocable` in the owning session. |
| [Fresh native launch](../../cmd/evener-hub/app_spawn_slashcatalog.go) | Apply the effective launch layer. Memory defaults to on. An explicit `memory_enabled = false` removes `gardening-memory`. HTML authoring also needs an interactive launch bound to the project's default state directory. |
| [Saved native session](../../cmd/evener-hub/app_threadread.go) | Discover current sources and filter user entries with saved HTML and memory flags. The hub skips this attachment for a thread with an external harness. |

Both hub builders use the hub's home and config roots and
include configured plugin sources. A [native session](../../agent/session_init.go)
with `EVENER_NO_USER_SKILLS=1` skips all three. Check the live
session before relying on a preview.

The two hub builders leave the other capability flags false.
The five automatic guides already disable user invocation.
A user-invocable override of `running-jobs`, `reading-transcripts`,
or `using-worktrees` can therefore appear in a capable live
session but disappear from these hub lists. Only `using-code-mode`
and `writing-code-workflows` limit their capability checks to
bundled winners. Replacing a guide disables automatic disclosure.

For `gardening-memory`, [the session](../../agent/session_memory.go)
needs memory enabled, a bound state root, `memory_read`, and the
write, edit, and delete tools. Registry membership can include a
tool reachable only through Code Mode. Each [metadata save](../../agent/session_state.go)
records `memory_save_unavailable` when the session cannot save.
The hub also excludes delegates and sessions with memory disabled.
An older root without that flag can still appear capable even
when its profile removed a save tool. Check the running session.

A [fork](../../agent/internal/conversation/branch/fork.go) starts with the child's memory
setting and inherits a recorded restriction from a root parent.
It skips a delegate parent's restriction because the child starts
as a root. The child's own registry determines its next save.
Test both [parent cases](../../agent/fork_test.go), a
[disabled launch](../../cmd/evener-hub/app_spawn_slashcatalog_availability_test.go),
and [saved sessions](../../cmd/evener-hub/app_threadread_skillavailability_test.go).

## Activation identity and persistence

Lifecycle metadata records future ordinary activations only. Existing sessions
start with empty ordinary state when no lifecycle snapshot exists; old tool
calls, copied history, transcript prose, and raw file reads are not evidence of
activation. Metadata stores source identity, file/rendered digests, invocation
controls, operation IDs, and delivery obligations, not ordinary skill bodies.

Preparation loads the current source and checks its current invocation flags.
Only a server-created genuine user slash or selection route can authorize an
ordinary source. That authorization is scoped to the canonical name and exact
source: replacing a same-name catalog winner does not inherit it. Model/tool
and compaction reload routes may reuse same-source authorization, but it never
overrides `user-invocable: false` on a new user invocation. Role preloads retain
separate frozen provenance and their permanent-prompt/frozen-delegate lifetime;
they do not grant ordinary authorization. Legacy preload provenance remains
unknown rather than being backfilled from a newly discovered skill.

Continuation reopens the recorded source and declared identity, even if that
source is no longer the catalog winner. Bundled sources use the virtual
`bundled://<name>/SKILL.md` identity and are read from the embedded bundle; a
missing filesystem source fails visibly rather than retargeting.
Failed preparation preserves prior inventory. Preparation itself does not
record delivery: `already_present` remains provisional until its delivery
obligation is satisfied; unchanged-body satisfaction is not a new-body event.
Snapshots preserve obligations and note generation across restart, while the
existing pinned-note text and its generation remain authoritative.

Portable directories have the same trust policy as other skills: metadata is
discovered, activation reads inert instructions, and subsequent actions still
require normal tool permissions and sandbox access. Skills remain untrusted
input. Evener does not automatically discover `.claude/skills/`, execute skill
templates, substitute shell directives, or grant tools. Raw file reads do not
become tracked skill activations.

When a skill is activated, Evener reads its recorded `SKILL.md` source,
revalidates its current metadata, and delivers the complete instruction body in
a structured, data-safe context. The context includes `base_directory`, the
skill directory against which relative references to scripts, references, or
other collateral are resolved. Referenced resources are loaded lazily only when
the task needs them; they are not eagerly included with the skill body.
`use_skill(skill_name, doc)` [resolves the relative path](../../agent/internal/skillstate/documents.go)
and loads one companion doc on the same terms:
a bundled skill reads it from Evener's embedded bundle without filesystem or
sandbox access, while a filesystem skill requires `read_file` authorization and
runs the read through that tool's hooks, sandbox confinement, and escalation.
A session that advertises skills without `use_skill` gets `read_file` pointers
instead; that fallback serves files under an advertised bundled skill's
directory from the embedded bundle and leaves every other `bundled://` path on
the ordinary workspace read path.
Activation does not grant directory access.
Sandbox read access covers the default plugin store's `cache` and
`bundled` directories and the user skills directory, subject to mask
checks. See [plugin storage](plugin-store.md#recover-a-missing-source)
for the limits on finding a missing skill at invocation time. Other discovered locations,
such as arbitrary `skills_dirs` or `~/.agents/skills`, need an existing readable
root for collateral access in `restricted` mode. See
[sandboxing](../sandboxing.md#the-denylist-secrets-and-pseudo-filesystems).

Skill bodies are inert instructions, not executable templates. Evener performs
no expansion on them: no shell execution, no file inclusion, no argument
substitution. Template-like syntax and context-delimiter text in the body are
delivered verbatim as instruction data.

## Complete delivery at dispatch

`use_skill` returns a rendered document as tool content. A skill
invoked by slash or structured selection supplies typed context next
to the original text and arguments. For ordinary native activations,
`SKILL_ACTIVATED` follows admission into an outgoing model request.
[A tools-only session](../../agent/session_skill_activation.go)
records activation when returning the tool result over MCP. Seeding
a role preload updates the inventory without emitting that event.

Delivery is complete-or-fail. `use_skill` has no default output truncation: a
skill body is never silently shortened. A configured `use_skill` output limit
produces an explicit complete-delivery failure instead of partial
instructions, and the failure is recorded with the machine-readable
`output_limit` code. Admission budgets through the existing token estimator,
model context window, and output reservation, with mandatory prompt content
and the current request admitted before any reload content. If the final
request still cannot fit, the dispatch fails visibly with a context-budget
error — it never truncates a protected body, claims success, or starts
another compact/reload cycle. If a skill is that large, move conditional
detail into reference files under the skill directory; the body should hold
the core instructions and point at collateral the model reads lazily with
`read_file` only when the task needs it.

In a native tool round, only the complete instructions in context can
satisfy a repeat. The inventory alone cannot. A repeat
`use_skill` for identical content returns a provisional already-present notice
and keeps a pending delivery obligation. That obligation is revalidated
against the final outgoing request: if compaction or projection removed the
earlier carrier, the same recorded source is reloaded under the invocation's
policy and re-admitted through a typed activation notification linked to the
original invocation. Changed disk content produces an explicit change notice
with the complete current instructions; a deleted or unreadable source
produces a typed failure. Neither is ever reported as a false delivery.
Obligations persist across transport retries and restart, and restored
sessions reconcile receipts so a retained complete body is proven, not
redelivered or double-reported. A restored session also rechecks its current
skill availability before accepting a retained body: a skill it can no longer
follow, such as the bundled `gardening-memory` after `--disable-memory` or a
removed save tool, records the same typed `policy_denied` failure a fresh
activation produces, records no successful activation, and leaves the earlier
body as ordinary history. A failed reinvocation never erases an earlier
successful record.

[Dispatch preparation](../../agent/session_skill_delivery.go)
checks each pending invocation separately, before checking whether
its instructions remain in the request. A durable denial retires
that invocation immediately. A later cancellation leaves the other
obligations pending. The rebuilt request can include both the
earlier instructions and the explanation. Neither constitutes a
fresh activation. In the [restore tests](../../agent/session_skill_delivery_test.go),
match the invocation ID in the recorded outcome. Check that the
outgoing request includes the same notification text. Verify the
absence of a new success event and the inventory after retry.
Keep a capable control case with the same body already present.

## Explicit selection versus typed inline mentions

Guaranteed inline invocation comes from explicit selection. A typed inline
`/name` mention in the middle of prose is preserved as ordinary text: the
catalog prompt asks the model to recognize whitespace-bounded canonical slash
tokens and call `use_skill` before acting — while ignoring quotations, fenced
code, paths, URLs, and negations — but that interpretation is model behavior,
not an enforced parser. When an invocation must be deterministic, select the
skill explicitly instead. A leading `/name` expands in the runtime before the
model turn, and a canonical skill selection (the AppWire skill item, or a
composer chip) is prepared and admitted by the runtime at the input's actual
consumption — independent of where the prose mentions anything. The original
request is always preserved verbatim alongside the delivered body, so a
selection never rewrites what you typed.

Every route a skill can take, and what each one means:

| Route | Trigger | Deterministic? | Records user authorization? | Result |
|---|---|---|---|---|
| `user_slash` | Leading `/name args` typed input | yes — runtime expansion | yes | tracked ordinary activation |
| `user_selection` | Canonical skill item selected on the input | yes — runtime preparation at consumption | yes | tracked ordinary activation |
| `model_tool` | Model calls `use_skill` | no — model choice under current controls | no; a same-source continuation reuses the prior record's answer | tracked ordinary activation |
| `compaction_reload` | Reload selection honored at the next dispatch after compaction | yes, once the selection is recorded | no; reuses the prior same-source answer | restores the recorded activation's body |
| `auto_disclosure` | A tool result calls for a bundled guide | Subject to the result, availability, and live history | No new authorization | Tracked activation for the tool round |
| `role_preload` | Delegate role declaration | Subject to preparation and child availability | No | Admitted bodies stay in the permanent prompt |

### Automatic guides

[After a native tool round](../../agent/session_guide_disclosures.go),
Evener can prepare several guides together. A delegate launch or
background shell job can request `running-jobs`. A worktree call
can request `using-worktrees`. A failed cell can request
`using-code-mode`, and recorded agent calls in a cell can request
`writing-code-workflows`. Selected truncations and artifact
references can request `reading-transcripts` if the session has
`read_transcript`. Merely searching transcripts need not load it.

Check both the result and the current winner. A frozen preload,
a pending delivery, or matching live instructions can suppress a
repeat. Deferred tool schemas have their own triggers. A schema
in the request alone proves nothing about delivery of a guide.

Full ACP's [tools-only host](../../agent/tools_only.go) returns the
tool result directly. It skips this disclosure step. Each successful
[explicit activation](../../agent/session_skill_activation.go) with
`use_skill` records the skill and emits an activation event, even
when the instructions match a previous call.

### Role preloads in child sessions

A parent can prepare instructions that its child cannot follow.
The [role descriptor](../../agent/delegate_create.go) preserves what
the parent prepared. The child checks its own tools before rendering
a new prompt or seeding preload records.

**Check the prompt as well as the inventory on restore.** With a
valid saved launch prompt, the session can reuse the text without
rendering again. Pruning a preload record cannot remove instructions
already embedded in that text. A delegate can therefore see older
instructions for a tool it cannot call.

1. Keep names and rendered bodies in the same order, including when
   appending to an inherited list. [`applyChildSkillPreloads`](../../agent/subagents.go)
   copies the lists before appending to avoid sharing storage between
   siblings. On a descriptor path it replaces both lists and restores
   any frozen provenance. [Idle restore](../../agent/delegate_restore_idle.go)
   also uses the saved bodies.
   [`Descriptor.RestoreFrozenSkillBodies`](../../agent/internal/delegatestore/frozen_skills.go)
   rejects mismatched counts and blank bodies. Older descriptors can lack
   typed metadata.
2. [Session initialization](../../agent/session_init.go) applies child
   tool limits and removes unavailable memory tools. Before building
   the prompt and seeding preload records, it calls
   [`dropUnavailableSkillPreloads`](../../agent/session_skill_activation.go).
   This covers fresh sessions and restores. A delegate cannot save
   memory, so it drops `gardening-memory`. Even a coordinator with
   dispose-only worktree access lacks the full `manage_worktree`
   needed by `using-worktrees`.
3. Use [`SessionAvailability`](../../agent/skill/availability.go) for
   the capability check. When a catalog entry exists, the check uses
   `DescriptorAvailable`. A recorded source that differs from a
   bundled winner preserves the exception for non-bundled Code Mode
   guides. Without a catalog entry, the check uses `SkillAvailable`
   by name.
4. Drop unavailable name and body pairs and matching metadata. Preserve
   the order, bytes, and provenance of survivors. The filter leaves
   bodies without an aligned list of names alone, so keep production
   producers aligned. Prune stale `Preload` records even when restored
   inventory is the only evidence. Preserve an `Ordinary` record under
   the same name, remove empty entries, and advance the inventory
   revision on change. `seedFrozenSkillPreloads` fills missing records
   without overwriting restored ones.

[Preload tests](../../agent/session_skill_preload_availability_test.go)
check typed request envelopes and inventory records, including a
restore with no matching body in the spawn configuration. The
[cold restore fixture](../../agent/delegate_resource_runtime_test.go)
omits the prompt in the transcript header. To check reuse, also
exercise a restore with a saved prompt that contains the old body.
Use a session that can save memory as the positive control. In a delegate,
check that a second, available skill survives alongside the refusal.

## Canonical skill input on AppWire

AppWire's input-bearing turn mutations (`turn/start`, `turn/steer`,
`turn/queue`, `turn/drainAsSteer`, and `thread/start`) accept skill
selections as input items alongside text and images. A skill item is
just the type and the exact catalog name. Send the user's original
text in a separate item. For [`turn/start`](../../appwire/types_turn.go),
read the target first and use its current instance ID.

```json
{
  "ref": "local:th_1",
  "expectedInstanceId": "instance-1",
  "clientMutationId": "m-47",
  "input": [
    { "type": "text", "text": "draft the release notes from the diff" },
    { "type": "skill", "name": "plugin:release-notes" }
  ]
}
```

[InputItem.UnmarshalJSON](../../appwire/input.go) rejects any other
key on a skill item, even an empty `text` field. Each of these examples
fails on its extra field.

```json
[
  { "type": "skill", "name": "plugin:release-notes", "body": "ignored?" },
  { "type": "skill", "name": "plugin:release-notes", "path": "/sk.md" },
  { "type": "skill", "name": "plugin:release-notes", "text": "" }
]
```

Normalization trims the name, rejects blank names, and retains duplicate
selections. The runtime checks catalog identity and invocation policy
when it consumes the input. It loads the skill body from the selected
source, with a [limited retry for a missing plugin file](plugin-store.md#recover-a-missing-source).

Selections are consumed at the input's actual claim, not at submission: the
queued or started input keeps its selection across the durable queue, journal
payload, queue returns, drains, and restarts, and the claimed input prepares
all of its selections as one atomic group tied to the input's durable identity
(its queue entry, or the stable turn a start or steering mutation reserved).
Preparation resolves each name against the exact catalog identity — a bare
suffix or unknown name fails rather than retargeting — loads the complete
current bytes from the recorded `SKILL.md`, and checks the current invocation
flags. Bytes changed on disk after queueing are what the consumption delivers.

Consumption is all-or-nothing. A group whose second selection cannot be
prepared activates nothing and dispatches no dependent model work: the input
is recorded as a visible failed input that keeps both the names and the
original prose for correction and an explicit retry. A steering input whose
selection fails is never downgraded to text: the unrelated in-flight turn
keeps running with none of that steering input — not the bodies, not the
prose — while a prominent failed-steering record persists before the pending
execution clears, again keeping the names and prose for retry.

Submission is capability-gated. `ThreadCapabilities.skillInput` advertises
whether a thread accepts skill items; a daemon-sourced thread advertises it
exactly when its input-bearing turn mutations (turn/start, turn/steer,
turn/queue, turn/drainAsSteer) are wired to consume selections, and anywhere
it is false a skill item is an unsupported-input error rather than a silently
degraded message. Diagnostics carry the catalog context clients need to build
a selection UI:
`EvenerSkillInfo` reports `disableModelInvocation`, `userInvocable`,
`available`, and preserved `allowedTools` metadata, while
`EvenerDiagnostics.skillDiagnostics` reports discovery problems (collisions,
unreadable sources, invalid metadata) with their explicit sources. Completion
offers only skills that are both `available` and `userInvocable`, and the
composer still requires the target's `skillInput` capability before
submitting a selection.

### Mixed-version fail-closed and recovery

The Hub is a separate process from the sessions it forwards to, so it never
assumes a daemon supports skill input: before any input-bearing mutation
carrying a selection is forwarded, the Hub reads the target's advertised
capability — on the same connection as the mutation for daemon-sourced
threads, and through the relay's own read for `turn/start` — and rejects the
request when the capability is false. This is what keeps a mixed-version
deployment honest:

- **Hub newer than daemon.** An older daemon never sends `skillInput`, so an
  absent capability reads exactly like a false one and every selection is
  rejected with an `unsupported on this target` invalid-params error. The
  daemon never sees the request, so no queue entry, journal payload, or turn
  is created for it.
- **Unreadable or unknown target.** A capability read that fails — an
  unreachable endpoint, a dying daemon, a read error — is a rejection, never
  permission. `thread/start`'s initial input is gated on the spawned session's
  own read: when that read fails, the synthesized thread carries no
  capabilities and the selection is refused. The hub's synthesized capability
  sets (ended threads, roster projections) deliberately leave `skillInput`
  false; a capability is only ever learned from a target that actually
  reported it.
- **Rejection shape.** A rejection preserves what the caller composed: the
  selection is not degraded into `/skill` slash prose, stripped to its text
  item, or partially delivered. The client keeps its input for an explicit
  retry.
- **Recovery.** A rejection means the running target does not consume
  selections, so the fix is on the target side: upgrade or restart the
  session's daemon (for a stopped session, resume spawns a current daemon) and
  send the input again. The recheck runs on every attempt — including the
  automatic resume inside `turn/start`, which re-reads the replacement daemon
  before forwarding — so the same request succeeds once the target that
  answers advertises `skillInput`.

### The web composers' canonical selections

The session composer and new-session launcher share the same atomic editor.
They keep explicit skill and command selections as distinct canonical data. The
same editor also inserts indivisible `@file` pills from `@` completion; unlike
skill and command chips, `@file` pills are editing-only atoms that serialize to
plain `@path` text on the wire without a separate structured input item:

- **Selecting.** The composer's inline slash menu lists skills (only those
  both `available` and `userInvocable`) alongside commands. Choosing a skill
  row replaces the typed completion token with an indivisible chip carrying
  the skill's canonical name, in the sentence where it was typed; surrounding
  text and attachment anchors are untouched, and a pasted or typed inline
  `/name` mention that is never explicitly selected stays ordinary text.
  Completion adds a separating space whenever the text that follows would
  otherwise join the name, including at the end of the input; punctuation or
  whitespace that already bounds the reference is left as typed. Choosing a
  project, user, or plugin command creates a command chip. Built-in
  controls keep their own invocation rules. The launcher reads the
  catalog for its selected host, directory, harness, and plugins.
  The session composer uses the owning session's command inventory.
  A chip is one unit: it is deleted with Backspace or Delete (never edited
  letter by letter), typing a name character directly against it separates the
  two rather than dissolving the selection, and undo and redo treat the chip
  and the edit that placed it as one step. Its details show the skill's
  description, or a note that the live catalog no longer backs the selection.
- **Drafts.** Each session's sticky draft persists as one structured
  `{text, skillNames, commandNames?, mentions?}` record. Mention locations
  distinguish command atoms, skill atoms and unselected same-spelling prose.
  Names alone suffice when every matching reference is a skill atom.
  Text-only edits map retained atoms to their new UTF-16 locations and remove
  atoms whose labels were deleted, without selecting same-spelling prose.
  Selections survive a reload, a thread
  switch, and a remount next to the text. Changing chips is a draft edit even
  when the text is byte-identical — a delayed commit clears a draft only when
  both halves still match what was submitted. On restore a selection is only
  kept while its complete `/<name>` reference is still visible in the text, so
  a name whose mention the user removed does not come back as a hidden
  activation; a queued entry that carries a selection with no prose of its own
  has that reference written out, so its chip is visible before it is sent. An
  existing plain-text draft migrates by reading the old value as literal text
  with an empty selection list: no old value is JSON-decoded to guess
  selections, and no slash mention in it is ever inferred as one.
- **Submission.** Selections ride the existing input-bearing mutation as
  `{type: "skill", name}` and `{type: "command", name}` items appended after the text and image items —
  there is no second wire shape, outbox, or recovery store for them. The
  client gates on the same capability the hub does: when a target's
  `skillInput` or `commandInput` is false or absent for that selection kind,
  submission and resend are refused before
  anything durable is written, the draft is retained, and the failure says
  the target does not accept selections.
- **Queue and recovery.** The names live in the durable mutation record's
  own input, so queue drains, recovery edits and resends, and remounts all
  restore them. Text items also retain `{kind, name, offset}` mention metadata,
  with UTF-16 offsets shifted across attachment translation. The authoritative
  queue projects these locations for a new client without the original outbox;
  restoring an entry does not guess kinds or select duplicate quoted prose.
  Editing locations do not authorize activation. Merging a recovered draft into a composer unions its
  selections with the currently staged ones, deduplicated by canonical name.
  The launcher's project-scoped draft retains text, both selection kinds and
  attachments through navigation, remounts and failed creation.

### Explicit command selections

An explicit command item has exactly `type` and `name`. The name must be its
exact catalog identity, such as `pkg:review`; a suffix or unknown identity is
not retargeted to another command. Selections expand once per canonical name
at consumption with **empty arguments**, wherever their chips appear in the
original prompt. Surrounding prose is not `$ARGUMENTS`. The original prompt
remains recorded separately from expanded bodies, and generated command text
cannot select or recursively invoke another command.

Expansion keeps the command's source rules: project and user-global templates
substitute arguments as inert text, while plugin templates use their existing
shell and file expansion. A leading typed `/name args` supplies arguments
only when the user message has no structured skill or command selections.
Plain typed or pasted inline mentions remain prose. Command and skill
selections with the same spelling still request their own distinct behavior.
The daemon's `commandInput` capability gates the command kind independently of
`skillInput`; refusal keeps the composed request available for correction.

Accepted inputs own prepared command results in the durable mutation journal.
All unprepared names resolve before any command runs. Each plugin expansion
records an in-progress marker before running its shell and saves its completed
body before environment or user-input transcript admission. A returned claim,
transcript-write retry or disk restore reuses those completed bytes rather than
running the shell again. Queue promotion and draining carry that evidence into
the new input owner, and uncertainty for any repeated name takes precedence
over a completed result.

An interrupted expansion or missing completion save has an **uncertain
outcome**. It is never automatically repeated: the original prompt and
selections remain visible with a failure, and another healthy input can run.
Correcting and resending creates a new intent and may run the shell again.
External shell effects cannot commit atomically with the journal: a crash after
an effect but before the completion save is uncertain, not an exactly-once
guarantee. Only durably completed results are known and reusable.

## Reload selection at compaction

Compaction can drop a loaded skill's instruction body, so both compaction
paths accept a selection of skills to reload from disk afterward. The
selection names exact canonical names from this session's successful-inventory
records — never tool-call names or history text — and the runtime presents
that inventory (names and descriptions) when asking.

- **Explicit:** `compact_context` accepts an optional `reload_skills` array of
  strings (`null` or omitted makes no selection) and an optional
  `note_to_self` (omitted or `null` is the empty note); array elements validate
  as strings, and a schema-invalid call is rejected by normal argument
  validation and schedules nothing.
- **Automatic:** note elicitation asks for the same selection in exactly one
  `<skill-reload-selection>` block containing a JSON object with a
  `reload_skills` field, alongside its free-text note. Only a valid block is
  removed from the handed-forward note; a missing, multiple, or malformed
  block authorizes no reload and the note is preserved verbatim. Incidental
  skill mentions in the note or summary never count as a selection.

Presence distinguishes three outcomes:

| Selection | Meaning |
|---|---|
| Valid list | Reload those skills in listed order; duplicates collapse to first occurrence. An explicit empty array reloads none. |
| Absent (omitted or `null`) | No selection was made; the all-loaded-skills reminder applies. |
| Invalid (malformed, or naming a skill outside the inventory) | Reported with `invalid_selection`/`unknown_skill`; no reload is authorized and the reminder applies. |

A present selection — including an explicit empty array — requests the
compaction even with an empty `note_to_self` (which still clears any previous
pinned note). Empty note, no instructions, and an absent/null selection keeps
the plain clear-note behavior. An invalid selection in an accepted request
never discards that request's valid note. A selection belongs to one
compaction cycle and is consumed only by a compaction that actually publishes.

Accepted compaction requests survive restart. A failed metadata save returns a
retryable error rather than accepting an unsaved request. A successful compaction
consumes its request and skill selection after saving the result; interrupted
delivery resumes after restart without repeating the compaction.

- Clearing or replacing a note cancels its automatic compaction request, not an
  explicit `compact_context` request. A second explicit request is rejected
  while the first is pending, leaving the first unchanged.
- Later note elicitation cannot replace the pending cycle's skill selection.
- A fold that changes no content leaves the request pending. An unrelated manual
  compaction does not consume it. If an explicit compaction exhausts its retries
  without publishing, it cancels its request with a `forced_not_published` notice.
- Sessions saved before compaction lifecycle metadata existed start with fresh
  compaction state; Evener does not reconstruct requests from old tool calls.

The context-pressure nudge lists the loaded skill names either way: with
`compact_context` available it asks for the selection through `reload_skills`;
without the tool it lists the skills for awareness and keeps its existing
note advice, never requesting a structured response the model cannot submit.
It omits descriptions; automatic note elicitation still carries them.

## Reload delivery after compaction

The next model request after a publication consumes its handoff receipt —
and every other recorded, unconsumed handoff, whichever phase the
publication or restart reconciliation left it in. A valid selection reloads
exactly its named skills: each reload reopens the ordinary record's own
recorded source — never a catalog winner, so a missing or identity-replaced
source fails explicitly (`source_missing` / `source_changed`) rather than
retargeting — and delivers the complete current bytes from disk through the
shared loader and renderer. A changed source is reported with both the old
and new digests and both flag generations in the typed outcome. A name held
only by a preload needs no disk load: selecting it is a no-op.

An absent or invalid selection authorizes no body. Instead the session
delivers one complete typed inventory notification listing every loaded
skill — both provenances when a name holds a frozen preload and an ordinary
activation — each classified from current source metadata and actual
retained content:

| Availability | Meaning |
|---|---|
| `already_present` | Complete current content is already in the retained tail or was restored by another activation; reusing it needs nothing. |
| `reloadable` | The session can reload it: an authorized same-source continuation regardless of current flags, or current controls still admit the reload route. |
| `requires_user_activation` | Hidden but user-invocable: current controls block the model's routes; only a genuine user invocation restores it. |
| `unavailable` | Both flags block every ordinary route, or the recorded source can no longer be read (each unreadable source is diagnosed). |
| `permanent` | A frozen role preload, which keeps its permanent-prompt lifetime. |

The full list is always delivered — never trimmed to fit. In sessions
without the `use_skill` tool the reminder explains the untracked fallback:
reading the skill's `SKILL.md` directly restores the text to the conversation
but is not a tracked activation.

Reload bodies are admitted in selection order against the request's real
remaining budget: a new explicit activation already in the conversation
outranks them, each admitted reload consumes from the running total, and one
that does not fit fails individually with a typed `context_budget` outcome —
never a truncated body, never a second compaction or model-repair round.
Complete content already present in the retained tail or restored by another
activation is reused rather than duplicated, keeping a pending delivery
obligation until final admission. A failed reload stays visible as its own
typed outcome and never erases the earlier successful record.

The [receipt ledger](../../agent/internal/skillstate/handoffs.go) keeps pending
handoffs in delivery order in the skill lifecycle snapshot. A fold records one
handoff per publication, even when both checkpoint and summary markers carry it.
If saving a reload admission fails, the session puts just the consumed
receipts back in their original positions, preserving later handoffs.
A reminder is already admitted once its turn reaches the transcript. Its
receipt stays consumed even if the snapshot save fails. On restart, the
session [reconciles the transcript](../../agent/internal/skillstate/replay.go)
before delivering any pending handoff. The [skill state owner](../../agent/internal/skillstate/delivery.go)
checks the lifecycle revision before accepting a delivery. The session holds
the locks, saves the admission and publishes activation events after the save.

## Slash command inventory in clients

| Surface | Source of commands |
| --- | --- |
| Web launcher | [`evener/spawn/slashCatalog`](../../cmd/evener-hub/app_spawn_slashcatalog.go) uses the target host, directory, harness, and proposed plugin selection. A non-Evener harness gets an empty catalog here. |
| Live session | [`DetailedStatus`](../../agent/status.go) returns the loaded winners in `thread/read` under `thread.evener.diagnostics.commands`. A client switching threads must replace this list. An absent inventory is no reason to borrow another session's commands. |
| Web command palette (Mod+K) | [`evener/command/list`](../../cmd/evener-hub/app_rpc.go) uses hub plugin defaults and user commands. There is no project directory. A session command can hand off to the composer. |

A [`CommandDescriptor`](../../appwire/types_auth_commands.go)
reports the bare `name`, `source`, optional `pluginName`, description,
and argument hint. Preserve `pluginName` for an exact selection.
Both hub catalogs discard command discovery warnings. Check session
startup for diagnostics.

[Inline completion](../../appwire-client/typescript/slashCompletion.ts)
combines available built-ins, commands, and user-invocable available
skills. In the web editor Tab, Enter, or a click can commit a menu
choice. Escape dismisses the menu. An explicit command selection
uses its canonical name and empty arguments. See
[the persistence rules](#explicit-command-selections) before changing
how selected commands run or retry.

The launcher reserves `goal`, `model`, and `reasoning-effort`.
The [session composer](../../cmd/evener-hub/frontend/src/panes/session/composer/useBuiltinSubmission.ts)
checks typed built-ins on drafts without attachments or selections.
[`matchBuiltinInvocation`](../../appwire-client/typescript/builtinInvocation.ts)
requires the slash at the start and an exact built-in ID. An argless
built-in with extra nonblank text misses that check. The
[palette](../../cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx)
can activate a highlighted global match or offer a handoff for a
session prefix. In command-filter mode it can forward unmatched
slash text to the focused session. Check the active mode and client
before tracing an invocation in Go.

### Loading the command map

[Session initialization](../../agent/session_init.go) combines loaded
plugins with [`DiscoverEvenerWideCommands`](../../agent/plugin/evenerwide.go)
even when no plugin directories were supplied. To load edits, start a
new session or restore into a new worker. Refreshing the browser or
changing the workspace in a live session leaves the map intact. A
queued command name alone does not preserve the old template.

1. Scan `commands/` under [the config root](../../envvars/userdirs/userdirs.go)
   unless `EVENER_NO_USER_SKILLS=1`. Skip this source if no root
   resolves. A nil environment or empty working directory stops here.
2. Resolve working-directory links when possible. Walk from the Git
   root down to that directory. Without a Git root scan only that
   directory. Each `.evener/commands/` contributes immediate `.md`
   files. Later successfully parsed entries silently replace earlier
   ones.
3. Ignore missing directories. Warn on unreadable directories and
   skip unreadable or malformed files. Reject empty basenames, Unicode
   whitespace, and colons in project and user names. The colon rule
   protects qualified plugin keys. Warn about shell spans in these
   sources even though they remain inert.
4. [Plugin discovery](../../agent/plugin/commands.go) also scans
   immediate `commands/*.md` files. A manifest `commands` path or
   string elements in an array can add files and directories. These
   entries lack the bare-name checks above. The last valid file for
   `plugin:name` wins. An individual read or parse failure goes into
   `SkippedComponents`. A directory read error can fail the plugin.
5. `ParseCommand` accepts bare Markdown. Use the basename without
   `.md` even when YAML supplies `name`. It reads string `description`,
   `argument-hint`, and `model`, plus string elements in an
   `allowed-tools` list. Nonempty model or tool declarations parsed
   this way prompt compatibility warnings. Neither controls execution.

### Typed commands and expansion

The [input path](../../agent/session_lifecycle.go) checks
`EntryUserInput`, including a queued user input consumed as a new
turn. Synthetic notifications and goal continuations skip it.
[Structured selections](../../agent/session_skill_activation.go)
own the entire input when present, so a leading slash in accompanying
prose cannot trigger a second command. A steering message appended
to a running turn has [its own selection path](../../agent/session_queue.go).

A [new delegate](../../agent/delegate_create.go) and a delegate
[restarted by `delegate_send`](../../agent/delegate_send.go) also
[run the assignment as `EntryUserInput`](../../agent/subagents.go).
A leading slash can expand a command. The child already has the
assignment in history. If expansion changes the text, the check in
`delegateInputWasPreseeded` misses and the child can append a second
user turn. Introduce literal slash examples with prose.

[`expandSlashCommand`](../../agent/session_slash_command.go) trims
outer whitespace, skips whitespace after the slash, and splits at
the next Unicode whitespace. [`ResolveCommand`](../../agent/plugin/commands.go)
tries an exact key first. A bare project or user key therefore beats
a plugin suffix. One matching suffix works. Multiple matches fail
with sorted qualified candidates. Even a name containing a colon
gets this fallback. If `a:b` is missing, `/a:b` can match `c:a:b`
from plugin `c` and file `a:b.md`. Structured command selections
require exact keys. Only a typed command miss reaches skill
resolution. Unknown names can pass through as ordinary text. A known
command replaces the input with its expansion. A successful skill
activation keeps the original text and adds typed context.

Project and user templates can come from a checkout the operator
has never reviewed. [`ExpandArgs`](../../agent/command/expand.go)
only substitutes arguments over the whole body. Shell spans and
file mentions remain text, including any substitutions inside them.
The text can still instruct the model.

Both expanders replace `$ARGUMENTS` first, then substitute `$1`
through `$9` at a word boundary. The second pass can affect text
inserted by the first. `$10` remains literal. `shellSplit` handles
single and double quotes, backslash escapes, and space, tab, or
newline separators. An unmatched opening quote groups the remaining
text and disappears. Missing positions become empty.

Only plugin templates use `Expand`. It scans the original Markdown
once, including fenced code. Arguments substitute between directives.
Inserted arguments, file contents, and stdout cannot open another
directive. Check the template before running it. Expansion precedes
the model's tool calls and the user-input hook for a typed command.

- `` !`cmd` `` calls `ExecCommand` in the current session environment
  with a 10,000 ms timeout. Only captured stdout survives, with
  trailing line feeds removed. A failure can still supply text.
- `@file` starts at the beginning of the body or after a space, tab,
  line break, carriage return, or opening parenthesis. Trailing
  punctuation listed in `pathTrailingPunctuation` stays in the text.
  The reader checks locality, resolves symlinks, and opens the file
  under the resolved working directory via `os.Root`. This direct read
  skips the [file tool's sandbox and denylist checks](../../agent/execenv/local_files.go).
  The reader applies the [whole-file limit](../../agent/execenv/read_capped.go) of 128 MiB.
  Refusals, read errors, and NUL-containing files yield inline markers.
- Each directive contributes up to 30,000 bytes of content, cut at
  a rune boundary, plus a marker on truncation. If `Expand` itself
  returns an error, the typed route emits a warning and leaves the
  original input unexpanded. Explicit selections can fail the input.

Exercise [discovery](../../agent/plugin/evenerwide_test.go),
[ambiguity](../../agent/plugin/commands_test.go),
[expansion](../../agent/command/expand_test.go), and
[session routing](../../agent/session_slash_command_test.go) together.
Check the [launch catalog](../../cmd/evener-hub/app_spawn_slashcatalog_test.go)
and [hub catalog](../../cmd/evener-hub/app_command_list_test.go)
separately. Retain cases with zero plugins and with a project
command shadowing a user file and a plugin suffix.
