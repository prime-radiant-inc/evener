# Plugin catalogs and installations

Use the user's [marketplace example](../plugins.md#share-a-plugin-through-a-marketplace)
to check a change from authoring through installation. The host
account owns its marketplaces and installations. A project can supply
plugin directories through launch settings. Checking out a project
does not register a marketplace or install its dependencies.

## Parse the catalog

[ParseCatalog](../../internal/plugins/catalog.go) reads
`.claude-plugin/marketplace.json` under the catalog root. A
[metadata read](../../internal/plugins/source.go) limits the file to
8 MiB. Invalid JSON or an incompatible header, such as an object in
place of the `plugins` array, fails the read. The decoder skips unknown
fields. It accepts catalogs without an owner or plugin list. The
manager checks the marketplace name separately when registering it.

Decode `plugins` one entry at a time. A type error in `author` or an
unknown source kind puts the name in `skippedPlugins`, or `(unknown)`
if the name cannot be read. Other entries survive. A missing source
can decode to a zero value. Browsing alone cannot prove that a plugin
will install. Look up the **first exact name match** among the
entries that decoded.

| Entry source | Meaning |
| --- | --- |
| `"./plugins/check"` | Directory relative to the catalog root. The decoder accepts strings without `./` and records `rel: true`. `metadata.pluginRoot` does not change the path. |
| `{"source":"directory","path":"/opt/check"}` | Use the directory in place. Only a directory marketplace may supply such a local path. |
| `{"source":"github","repo":"team/check"}` | Clone `https://github.com/team/check.git`. |
| `{"source":"url","url":"https://example.org/team/check.git"}` | Clone the given Git remote. This endpoint must serve a repository. |
| `{"source":"git-subdir","url":"https://example.org/tools.git","path":"check"}` | Request a blobless clone, set cone-mode sparse checkout, and copy the selected folder. |

A relative entry in a local marketplace stays live. Its path can
reach outside the catalog. A relative entry in a Git marketplace
comes from the marketplace checkout. For a `git-subdir` marketplace,
join its own subdirectory first. Check containment against the
repository and exclude Git metadata. Keep that distinction when
validating links or deciding whether a source needs publication.

Put `ref` (branch or tag) and `sha` (commit) inside the Git source
object. For example, replace the sample SHA below with a commit in
the plugin repository.

```json
{
  "name": "check",
  "source": {
    "source": "github",
    "repo": "team/check",
    "ref": "main",
    "sha": "0123456789abcdef0123456789abcdef01234567"
  }
}
```

A relative entry follows the marketplace checkout. To pin that
entry in a Git marketplace, pin the marketplace itself. Adding
`ref` or `sha` beside a relative source string has no effect.

The [Git helpers](../../internal/plugins/git.go) check out a whole
repository's `ref` before a supplied `sha`. Sparse checkout selects
the `sha` directly when both are set. Git gets a two-minute deadline
per invocation if the caller supplied none. Evener disables terminal
prompts. Configure credentials for the account that actually fetches.

The catalog can describe a plugin with `description`, `author`,
`category`, and `homepage`. A staged plugin missing its own manifest
can use [fallback declarations](../../internal/plugins/manifest_fallback.go)
for `commands`, `agents`, `hooks`, and `mcpServers`. The decoder also
retains `skills` and `strict`, but the fallback ignores both. Ship
skills under `skills/`. A catalog cannot override an existing
manifest through `strict: false`.

## Determine what changed

The [CLI](../../cmd/evener/plugincmd.go) splits an installation key
at the last `@`. A catalog key can include `@` in its plugin part.
A marketplace name cannot. [Both names](../../internal/plugins/paths.go) must be safe
single path components. The marketplace also reserves `.old` and
`.staging` for clone replacement.

The [manifest parser](../../agent/plugin/plugin.go) accepts only
lowercase ASCII letters and digits in groups separated by single
hyphens. Suppose the marketplace `tools` lists an entry whose literal
name is `kit@team`. If it ships a manifest named `kit`, install with
`kit@team@tools` and select `kit`. A generated manifest would inherit
`kit@team` and fail validation.

A catalog's `renames` map has no effect. If a publisher removes the
old plugin name, [catalogPlugin](../../internal/plugins/install.go)
returns `ErrPluginNotFound` for that name. Verify the replacement's
source and obtain approval for a separate installation. Preserve the
old files for sessions that need them. Check default selection for
duplicate manifest names. Renaming the marketplace itself is a
different operation that can rewrite installation keys.

The display version follows the manifest, the **plugin source's**
`ref`, up to twelve characters of `gitCommitSha`, then `unknown`.
[computeVersion](../../internal/plugins/version.go) never receives the
catalog entry's `version`. A tag, a branch, or a reused manifest
version can conceal a change. Compare the full revision instead.

- For a whole Git plugin or `git-subdir` plugin, the revision is
  the repository commit. Changes elsewhere in that repository
  can advance it.
- For a relative plugin in a Git marketplace, it is the tree ID
  of the selected path. A catalog-only change outside that tree
  can leave the installed manifest unchanged. A symlink in the
  plugin can point to a regular file elsewhere in the same checkout.
  Installation copies the target's bytes. A change to that file
  alone leaves the plugin tree ID unchanged, so Upgrade keeps the
  old copy. Keep shared release files in the plugin tree or change a
  tracked file there, such as the manifest version, with each release.
- A directory served in place has no recorded revision, even if
  the directory itself is a Git working tree.

## Find a plugin at launch

The [resolver](../../internal/plugins/resolve.go) does not scan the
children of `.evener/plugins` or the user store for loose plugin
folders. A symlink placed there does not register a plugin. For a
development copy, pass its root with `--plugin-dir` or configure a
launch directory. Keep the path and link target available for later
reads. Start a new session to change the selection.

1. Load explicit directories in order. Load installed entries with
   `enabled` set before those with it off. Within each group, sort
   by plugin key then marketplace. For requested names still missing,
   consult the bundled plugins.
2. Keep the first successful load under a manifest name. Two paths to
   the same plugin still compete. Report the competing paths, even
   when a symlink makes them point at the same files. A load error
   leaves the name available, but a skipped component in an otherwise
   usable plugin does not.
3. Use the defaults when the selection is absent. For an explicit
   selection, match by manifest name, including installations with
   the default off. Test unreadable directories and link cycles beside
   a working plugin. Check diagnostics separately from missing names
   and store failures.

## Keep the two registries consistent

[Known marketplaces](../../internal/plugins/marketplaces.go) form a
JSON object keyed by name. Each value has `source`, `installLocation`,
and `lastUpdated`. An unfetched registration has an empty location.
For `git-subdir`, the location names the clone. The catalog root
is the subdirectory.

[Installed plugins](../../internal/plugins/registry.go) use a separate
object with `version` and `plugins`. An absent file yields an empty
version 2 registry. Load accepts versions 1 and 2. Save writes 2.
Each `plugin@marketplace` key maps to an array. Install writes a
single entry. Listing takes the first and ignores empty arrays.
The array shape confers no project or managed scope. Never copy
this registry to reproduce a team's installation. It records local
paths, timestamps, and the account's launch and upgrade choices.

An unsupported source object such as `{"source":"git"}` or
`{"source":"npm"}` in either registry can fail the **whole file**.
Only catalog parsing isolates failures by entry. Preserve the file
and diagnose the original error. An unreadable marketplace registry
can also block unrelated installation changes because the store
checks for old marketplace names under lock.

- [Writers](../../internal/plugins/locks.go) generally allow
  30 seconds to acquire the store lock. Linux and macOS use
  `flock` with capped backoff. Other platforms reject the lock
  attempt. Never unlink a lock to clear contention.
- [Atomic replacement](../../internal/plugins/atomic.go) covers one
  file at a time. An error syncing the directory after publication
  leaves the new file visible and counts as success here. Publication
  of a plugin directory can precede a failed registry write. Its
  presence alone does not prove that the installation succeeded.
- Install writes both timestamps together, sets `enabled`, and
  clears `autoUpgrade`, even on reinstallation. A changed upgrade
  keeps `installedAt` and both switches, updates `lastUpdated`, and
  saves the new source and path. The previous published revision
  stays available for older sessions.
- `UpdateAll` attempts eligible pairs in key order. It skips direct
  directory sources, counts successful no-ops, and continues after
  individual errors. The CLI returns the error before printing its
  success summary. Reread the list after a partial failure.

## Verify a change

Use temporary roots and local Git repositories. Run the
[browser lifecycle check](../../test/scenarios/web-plugin-lifecycle.md)
and exercise [decoding](../../internal/plugins/catalog_test.go),
[revision selection](../../internal/plugins/version_test.go),
[installation](../../internal/plugins/install_test.go),
[registry errors](../../internal/plugins/registry_test.go), and
[lock contention](../../internal/plugins/locks_test.go). Include a
mixed catalog with an unsupported entry, a failed fetch beside a
working upgrade, and a release that changes files without changing
the version. Check the prior path as well as the current registry.
