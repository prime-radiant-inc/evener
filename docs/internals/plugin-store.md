# Plugin storage and session recovery

A new session selects directories. An existing session may still need
those directories after a change to the registry. Preserve their paths
and contents, including hook scripts, MCP configuration, and files beside
a skill. Read the [user guide](../plugins.md#when-a-saved-session-cant-find-a-plugin)
for recovery steps.

## Which record answers the question?

The [manager](../../internal/plugins/) owns one host account's store.
The default is `$XDG_CONFIG_HOME/evener/plugins`, usually
`~/.config/evener/plugins`. Check the actual root first. A hub and CLI
using different roots can report different installations.

| Question | Where to look |
| --- | --- |
| Where can I fetch a plugin? | `known_marketplaces.json` records the marketplace source and location. A fetched catalog lives under `marketplaces`. A directory catalog stays where the user keeps it. |
| What is installed now? | `installed_plugins.json` maps `plugin@marketplace` to entries. Install writes one entry in the array. Read `installPath`, `gitCommitSha`, `enabled`, and `autoUpgrade`. |
| Which files did a native session select? | The session's saved `config.plugin_dirs`. These paths can differ from today's registry even after a restart. |
| Which files did a parked delegate select? | Its durable start descriptor holds a separate configuration. Check that copy even if the parent is running. |
| Is an old directory safe to delete? | No current inventory can establish this. The first metadata save can fail. A stopped session can live in another state root or on an offline volume. |

The store lock serializes mutations. A clone lock also protects Git
work that can outlive the store lock during an update check. Take
the store lock first if both are needed. Release the store lock
before broadcasting accumulated changes, including partial writes.
See [locks.go](../../internal/plugins/locks.go).

## Publish a managed revision

1. [Resolve the source](../../internal/plugins/source.go). A directory
   marketplace serves local folders in place. Edits and deletions there
   affect later reads directly. A fetched catalog cannot select a local
   directory. Its relative sources and all `git-subdir` selections must
   stay inside the clone and outside `.git`. The Git helpers filter ambient
   repository selectors such as `GIT_DIR` and disable terminal prompts.
2. [Stage the download](../../internal/plugins/install.go) under
   `publishing/<marketplace>/<plugin>/.staging-*/payload`, outside
   the content roots. The container has an ownership marker. For a whole
   repository record HEAD and remove the root `.git`. For a sparse clone
   record HEAD and copy the selected subtree from a private sibling.
   For a relative source in a fetched marketplace record the Git tree
   ID of the selected path and copy from that checkout. Thus the
   `gitCommitSha` field can hold a [tree ID](../../internal/plugins/git.go).
   It doesn't attest to the installed bytes. A branch can advance
   after review, and a copied link target can change outside the
   selected tree. [Verify the installed revision](../plugins.md#verify-the-installed-revision)
   against both the reviewed source and the published files.
3. A subtree copy skips `.git` entries at every depth, ignoring case.
   A link to a checked-out regular file in the repository outside its
   Git metadata becomes a copy of the file. Recreate other links for
   the audit. Reject special files such as named pipes. A whole clone
   keeps its links for the audit.
4. [Audit the staged payload](../../internal/plugins/publication.go)
   before reading it for manifest synthesis or validation. Reject a
   remaining `.git` entry. Walk without following links and remove
   links that fail `os.Root.Stat` from the payload root. This includes
   dangling, absolute, and escaping links. Report the dropped paths on
   successful publication through CLI stderr or the hub log.
5. Upgrade stops for an in-place source or an unchanged revision ID,
   even when the registered path has disappeared. Otherwise, as for
   installation, apply manifest fallback where supported and validate
   before publishing. A failure leaves the prior selection intact.
6. Publish under `cache/<marketplace>/<plugin>/<revision>`. Use the
   revision ID if its destination is free in that marketplace. If
   the destination exists or the revision has no ID, reserve a fresh
   `revision-*` sibling. Never replace a published tree.
   On a cross-device rename, first make an exact copy in a marked
   `.publish-*` sibling and rename that into place. A subsequent
   publication there can reclaim abandoned marked copies.
7. Save the registry. A failed save can leave an unselected revision.
   Upgrade preserves the two switches. Reinstallation enables the
   plugin and turns off automatic upgrades. No change here reloads
   an existing session.

[Bundled plugins](../../internal/plugins/resolve.go) have their own
lock. Publication stages embedded content in `publishing/bundled`,
audits the payload, and uses a digest in the destination under
`bundled`. Keep this separate from user installations and from
[bundled skills](skills.md), which read the embedded files directly.

## Keep paths stable through marketplace changes

[Automatic migration](../../internal/plugins/marketplace_migration.go)
runs inside `lockStore` before the caller's operation. Even a listing
can take the lock to finish a pending rename. Doctor inspects the
recorded names without migrating them. A failed name migration blocks
the operation. For example, a corrupt marketplace file can stop a
change to an unrelated plugin's enabled flag.

- Process nested names and overlapping `@name` suffixes in dependency
  order. Strip dot and parent components, join path components with
  hyphens, replace `@` with a hyphen, and drop the leading dot from
  a reserved clone name. Fall back to `marketplace` if needed. Try
  `-2`, `-3`, and so on to avoid existing names and leftover clones,
  caches, or registry keys.
- Record the automatic rename in `marketplace-rename.json`. Only an
  owned clone can move. Leave a directory source in place. If another
  source owns the clone or it lies outside the store, a Git marketplace
  can become unfetched. Change registry keys first, then marketplace
  records. Preserve valid install paths. A failed rollback can leave
  the marker for the next lock holder.
- `marketplace-migration.json` links aliases by derived clone and
  cache directories and exact source. The same proposed spelling
  alone proves nothing. Merge logical keys, keeping the destination's
  existing installation on a duplicate. Preserve both trees. Fresh
  merges can retry the two writes without creating a move marker.
- Recover an older interrupted physical move only with evidence from
  its marker. Reconcile a missing install path only to the matching
  moved destination after containment and ownership checks. Preserve
  surviving original trees. If ownership is uncertain, keep the
  operation pending.
- [Explicit edits](../../internal/plugins/marketplaces.go) have their
  own collision checks and rollback. A retained cache alone permits
  reuse of a name, including a rename back. An existing marketplace,
  a leftover clone, or a conflicting registry entry can block it.
  Preserve published paths here too. A new revision can land under
  the new name while older sessions still read the old path.

## Move legacy Git metadata out of readable content

Enable sandboxing to use its masks. With the default denylist,
the config mask protects registry files, credentials, clones, and
staging in the store under Evener's config root.
It allows read access to `cache` and `bundled` subject to the
[mask rules](sandbox-internals.md#the-denylist-secrets-and-pseudo-filesystems).
[The sandbox probe](../../agent/sandbox/probe.go) derives both the
mask location and the content directories from the config root.
`evener serve --plugin-root` changes where the plugin manager looks.
A store elsewhere follows the sandbox rules for its location.
Verify that the policy protects its private files from both file
tools and child processes. In `read-only` and `workspace-write`,
reads can reach unmasked paths even outside the workspace.

Update every hub and CLI that writes the store before relying on the
audit. A later external edit or old writer can invalidate its assumptions.

After marketplace migration, `lockStore` attempts the
[metadata migration](../../internal/plugins/metadata_migration.go)
if the [format check](../../internal/plugins/store_format.go) cannot
read a version 1 `store-format.json` with `managed_content` set to `clean`. It takes the bundled
lock second with a two-second wait. A lock or audit failure leaves the
ordinary scan in force and allows the store operation to continue.
The next `lockStore` retries.

1. Inventory both trees, including old revisions, scratch directories,
   and conflict slots. Stop at each `.git` name regardless of case.
   Skip traversal through links. Keep cache marketplace and plugin
   namespaces in place. A directory must look like Git administration
   (HEAD, core config, and objects) to move.
2. Move only the metadata entry itself into
   `managed-git-archive/<root>/<relative path>`. Append a number if
   necessary. Never move a link or pointer's target. Leave a pointer
   to ordinary managed content where it is. Check lexical paths,
   resolved targets, and existing ancestor identities, including
   macOS data-volume aliases. Unreadable or oversized pointer files
   (over 64 KiB) also prevent verification.
3. Across filesystems copy first, then record the exact source in
   `managed-git-archive/.journal` before deletion. Recovery can finish
   removing a partial source directory with a matching record. Keep
   the journal separate from archived Git refs. An archived filename
   ending in `.pending` carries no cleanup authority.
4. Walk both trees again. Record `clean` only if the entire pass
   succeeded with no remaining Git names. Check the local log for
   failures. Creating a managed namespace named `.git` invalidates a
   clean record first. The audit cannot identify arbitrary metadata
   already copied or hard-linked under ordinary names.

[Policy resolution](../../agent/sandbox/resolve.go) samples the
default store's state. Both backends can skip the per-spawn Git walk
for an exact clean root in its configured, resolved, or recorded
on-disk spelling. A prefix match gives no exemption. Other roots,
including user skills, keep their scans. File tools retain their
name checks and Seatbelt retains its Git rule. A policy already in
use does not poll the marker.

## Recover a missing source

Startup and skill invocation take different paths.

- [Session initialization](../../agent/session_init.go) discovers skills
  from valid manifests and loads other components independently with
  `plugin.LoadAllFailSoft`. Resume can replay an old directory list.
  Neither step retargets that list. `EVENER_NO_USER_SKILLS=1` excludes
  plugin skills from the native session catalog even for explicit
  directories. The component loader still scans skills for the startup
  count (`len(p.Skills)`). A bad hook can leave skills readable.
  An absent directory can generate both a skill diagnostic and an uncoded
  plugin warning. Healthy sources and ordinary conversation can continue.
- A [fresh invocation](../../agent/session_skill_source.go) with an
  existing descriptor tries the recorded file first. Only a missing file
  (`fs.ErrNotExist`) for a qualified plugin skill with the expected
  `skills/<directory>/SKILL.md` layout permits another lookup. An
  unreadable file or a changed identity does not qualify.
- [UpdatedInstallDir](../../internal/plugins/updated_install.go) derives
  the store and registry pair from the absolute cache path. It requires a
  single current entry with an absolute path resolving to a different
  revision in the same plugin directory. A disabled default still
  qualifies. No search across renamed marketplaces, network fetch, or
  package installation takes place.
- Validate the replacement manifest name, rediscover the exact qualified
  skill, and reparse its metadata. The [activation path](../../agent/session_skill_activation.go)
  checks invocation controls and authorization against the loaded source.
  This recovers a read. It does not repair the saved selection, regenerate
  old bytes, or redirect other components. A continuation with an explicit
  `Source` never takes the fallback.

[Cold delegate restore](../../agent/delegate_restore_idle.go) copies
the descriptor's configuration into metadata and arranges the environment
before restoring the session. A shared child can reuse the parent's
environment. When [building a per-delegate sandbox](../../agent/sandbox_delegate.go),
the parent supplies its own configuration snapshot to `SessionInfraRoots`.
Do not infer access to an arbitrary child path from a successful skill
lookup. If you change recovery, test the child's own companion script
under confinement with different parent and child revisions. Include an
inherited sandbox. Keep frozen descriptors, admission checks, and network
policy intact.

## Diagnose repeated messages

Separate repeated emissions from repeated display of one emission.
Compare the source, component, warning code, and overlay identity before
counting failures. Two messages about one missing folder can come from
different readers. Retain independent errors for a malformed skill or
component. A successful retry and a later failure are separate events.

The [web client](../../appwire-client/typescript/warnings.ts) and
[iPhone client](../../ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/SystemNotices.swift)
treat `plugin_compatibility` as informational at Full detail.
`skill_diagnostic` and warnings without a code stay actionable. Check
both direct warnings and overlay notices. Preserve the code when storing
a warning so a change of detail level can reveal it. Avoid promising a
single warning per outage or automatic startup recovery.

Keep recorded turns separate from the live overlay. The
[TypeScript reducer](../../appwire-client/typescript/transcriptHistory.ts)
and [Swift client](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/OverlayDisplay.swift)
derive display turns from both. Never feed them back as recorded history.
A tool can have a recorded body and an overlay key at once. Filtering
every item with that key would discard the tool.

When changing reconciliation, replay the same notice through refresh,
paging, and reconnect. Expect one visible row, then none after resetting
an unrecorded notice. Verify history and cursor ownership across stale
reads, full-turn omissions, and updates spanning turns. Change detail
level, follow the live end, and apply another overlay. Check that trimmed
payloads stay bounded, recorded tool bodies survive subsequent deltas,
and an older page, reading position, and draft survive a same-session
reconnect. Exercise a service replacement with a live mutation and a
reread requested during open.

## Account for disk use

[Gc](../../internal/plugins/gc.go) runs in hub startup maintenance and
through `evener plugin gc`. It checks both store files, then sweeps
unreferenced marketplace clones, protecting registered directory
sources and reserved scratch names. Its returned list covers only
removed clones. It also tries to remove marked `.staging-*` containers
at least an hour old from private plugin staging. It retains every
published cache revision and the metadata archive. A registry scan
cannot substitute for durable ownership recorded before first access
and released after successful deletion.

[Doctor](../../internal/plugins/doctor.go) reads the files without
seeding or migrating them. It probes an existing store with a temporary
file and checks Git availability. It checks component loading on enabled
entries, identifies stale fetched catalogs after 30 days, and flags
automatic upgrades that appear to target an in-place source. This
uses the saved plugin source and today's marketplace kind. Always
verify the actual path and current catalog before recommending a
reinstall. An edit can redirect the catalog without moving the plugin.
An explicit directory source skips the automatic sweep. A relative
source can change from a local path to a Git repository, which the next
sweep can install without a new confirmation.

For the retained-revision check alone, Doctor waits up to one second
for the existing store lock and rereads the registry. It recognizes
manifest-bearing directories even under nested legacy names.
`retained_cache_revision` is an OK finding. The walk can skip unreadable
subdirectories, so absence from the result cannot establish that a
revision is unused. Explicit uninstall saves the registry first and
then tries to delete the current path under the cache. This can break
a session that reads a file later. Removing a marketplace unregisters
the catalog separately and leaves installed entries.

## Verify changes

Run the affected cases using disposable roots and local Git fixtures.

- [Revision tests](../../agent/plugin_revision_preservation_test.go)
  exercise saved, unsaved, and delegate selections across upgrade and
  GC. Verify the actual skill, hook, and companion file from A after
  B becomes current. Repeat across automatic migration and restart.
- [Source tests](../../agent/session_skill_source_refresh_test.go)
  cover new paths, authorization, invalid files, and unavailable skills.
- [Migration tests](../../internal/plugins/migration_preservation_test.go)
  exercise aliases, missing paths, ownership, and interrupted writes.
  [Metadata tests](../../internal/plugins/metadata_migration_test.go)
  exercise pointers, journal recovery, and retry.
- [Sandbox tests](../../agent/sandbox/managed_content_clean_test.go)
  check both backend policies and the user-skills walk. Native case
  and Unicode spelling tests need a suitable filesystem.
