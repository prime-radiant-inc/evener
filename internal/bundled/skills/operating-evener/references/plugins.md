# Plugin reference

Plugin layout, commands, and roles. [Plugins](https://evener.org/docs/plugins.html) is the short guide for people.

A plugin can run commands on the user's machine. Installing one, or turning on auto-upgrade, is the user's decision.

## Manage a plugin on the user's behalf

Work on the host that will load the plugin. Use the same account,
config root, and CLI as the hub. Identify the marketplace and plugin
separately. Evener keeps an installation registry. A folder named
after the plugin under `.evener/plugins` does not install it.

1. Run `evener plugin marketplace list --json` and
   `evener plugin list --json`. Check the registered sources
   and installed paths. For the default CLI selection, use
   `evener plugin list --effective --json`. Repeat any `--plugin-dir`
   flags there. Check session overrides separately. For a web
   launch, inspect the plugin selection in the new session form.
2. To register a missing marketplace, show the user the source.
   With their approval, run `evener plugin marketplace add --yes SOURCE`.
   Use `evener plugin marketplace browse --json MARKETPLACE` to
   find the entry. If it is missing, report what the catalog lists.
   For fetch failures, report the host and error without credentials.
3. Review the plugin's source and what can run on load. For a
   separate Git source, record the full commit ID you reviewed.
   For a relative plugin in a fetched catalog, save the plugin
   directory's Git tree ID during review. Keep the reviewed files,
   linked targets, and catalog declarations used to generate a
   manifest. The checkout can change before installation, even
   outside the tree that the ID covers. For a local
   project, a reviewed `--plugin-dir` can serve one launch. Check for an
   existing installation. Reinstalling can reset the user's switches.
   Once the user approves the installation, run
   `evener plugin install --yes PLUGIN@MARKETPLACE`. Leave credential
   setup to the user.
4. Before an upgrade, refresh the relevant catalog and review any
   change of source. Use `evener plugin upgrade PLUGIN@MARKETPLACE`
   for one target. Reserve `upgrade --all` for a request covering
   all upgradable installations, including those with automatic
   upgrades off.
5. Before removal, confirm the pair and check for sessions that
   still need its files. Consider disabling it for new sessions.
   Use `evener plugin remove PLUGIN@MARKETPLACE` for removal. Leave
   the registry and cache to Evener.
6. List again. Report the path, version, revision, enabled state,
   and automatic upgrade choice when available. Before launching,
   compare `gitCommitSha` with the reviewed commit for a separate
   Git source or with the saved tree ID for a relative
   path in a fetched catalog. For an in-place directory, expect an
   empty revision. Check the files at `installPath` in every case.
   Without the original files, review the installed copy directly.
   Stop and report unexpected changes. Even on a match, repeat step 1
   before launch. Check the selected source and load diagnostics.
   Evener tries explicit directories first. The first copy that loads
   wins by manifest name. Review any override or remove it with the
   user's approval. The preview cannot pin a revision. Recheck the
   path, revision, and files on the target host if they could have
   changed. For load failures, run
   `evener plugin doctor` on the same host.

### Check an automatic upgrade

Check `enabled` and `autoUpgrade` independently. To stop unattended
upgrades for one plugin, use `evener plugin auto-upgrade --off
PLUGIN@MARKETPLACE`. Disabling its default selection does not stop
updates. Editing a source can redirect later upgrades.

The hub uses `plugin_auto_upgrade` and `plugin_auto_upgrade_interval`
in `hub.toml`. With the defaults it refreshes all marketplaces at
startup and every 12 hours, then upgrades eligible installations.
A plugin used in place already reflects changes to its files.

- To check for updates in the web app, open plugin settings.
  This can contact Git hosts. A missing update flag can mean a failed
  lookup.
- To run the CLI upgrade pass for all opted-in plugins, use
  `evener plugin check-now --json`. This can change installed code.
  It skips the hub's initial catalog refresh. Check both `updated`
  and `error` even on exit code zero.
- AppWire `evener/plugin/checkNow` includes the refresh. Check
  `updated` and `errors`, which can both be present. After a lost
  response, reread installations before retrying.

## Layout

```text
hello-plugin/
  .claude-plugin/plugin.json
  commands/hello.md
  skills/<directory>/SKILL.md
  hooks/hooks.json
  agents/reviewer.md
  .mcp.json
```

```json
{"name":"hello-plugin","version":"0.1.0","description":"A local extension example"}
```

| Component | Location and behavior |
| --- | --- |
| Manifest | `.claude-plugin/plugin.json`, falling back to `.codex-plugin/plugin.json` only when the first is absent. A malformed first manifest does not fall back |
| Name | Required: lowercase letters and digits, words separated by single hyphens |
| Descriptive fields | `version`, `description`, `author`, `homepage`, `repository`, `license`, `keywords` |
| Skills | `skills/<directory>/SKILL.md`, named `plugin:skill` |
| Commands | `commands/*.md`, named `plugin:command`. Manifest `commands` can add paths |
| Agent roles | `agents/*.md`, named `plugin:agent`. Manifest `agents` can add paths |
| Hooks | Manifest `hooks` (a path or an inline object), otherwise `hooks/hooks.json` |
| MCP servers | `.mcp.json` plus manifest `mcpServers`; manifest entries win. Named `plugin_<plugin>_<server>` |

`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` expand where a component supports them. Evener does not implement every manifest field, and behavior from another agent's plugin system may not carry over. A malformed hook file can prevent the plugin from loading.
A session can use the rest of a plugin with a skipped agent or command
file. Install and upgrade validation reject a copy with skipped files.
MCP warnings alone can coexist with a successful load.

Formats for the parts: `use_skill(skill_name="operating-evener", doc="references/skills.md")`, `doc="references/hooks.md"`, and `doc="references/mcp.md"`.

### A marketplace plugin has no manifest

A source used in place needs its own manifest. For an install that
copies the plugin into the cache, Evener can generate
`.claude-plugin/plugin.json` when both recognized manifests are
absent. It uses the catalog name, description, `commands`, `agents`,
`hooks`, and `mcpServers`. The catalog's `strict` flag and custom
`skills` paths have no effect here. Existing manifests take precedence.
An empty component list can be valid.

If the entry omits `mcpServers` and the plugin lacks `.mcp.json`,
inspect `package.json` too. Evener may register a packaged `bin`
script as a Node MCP server. It doesn't build the package. Check
the install note and verify the resulting server list.

## Commands in plugins

Review the command file, including code blocks. Verify the exact
`plugin:name` key in the session before typing `/plugin:name`.
A missing key or a bare `/name` can select a different source.
Give the file a simple name without whitespace or colons. A later
file with the same basename can replace it.

- Evener finds directives in the original template. It substitutes
  `$ARGUMENTS` and `$1` through `$9` only outside those directives.
  A shell span cannot take command arguments through those placeholders.
- `` !`cmd` `` runs in the session's working directory with a ten-second
  timeout. Evener inserts captured stdout and strips trailing newlines.
  Empty output can mean failure. Verify the result separately.
- `@file` reads relative to the session's working directory. Absolute
  paths and links that lead outside it are refused. Review included
  files separately. Expansion reads directly, skipping the file tool's
  sandbox and denylist checks. Check for refusal,
  read-error, binary-file, and truncation markers. Each inclusion or
  shell result contributes at most 30,000 bytes plus a truncation marker.
- These actions happen during expansion. A tool allowlist in command
  frontmatter cannot prevent them. Keep secrets out of files and output.
  If a selected command reports an uncertain outcome, check for effects
  before resending. A fresh submission can run it again.

## Delegate roles

`agents/reviewer.md`:

```markdown
---
name: reviewer
description: Review a change without editing it.
tools: [Read, Grep, Glob]
---
Inspect the requested change. Report defects with file locations and evidence.
Do not edit files. Report what you could not verify.
```

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `name` | Yes | | Role name |
| `description` | Yes | | When to delegate to it |
| `model` | No | `"inherit"` | Preferred delegate model. Can select another provider |
| `color` | No | `"blue"` | Display color |
| `tools` | No | | A list (`[Read, Grep]`), a comma-separated string, one tool name, or `all` |
| `skills` | No | | Skill names as a list or comma-separated string. The child checks availability |
| `tasks` | No | | List of templates with `title`, `prompt`, and optional `reasoning_effort`, `type`, or `insert` |

Use a unique name and a nonempty body. A later file can overwrite
a role of the same name. Put the instructions in the body.
`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` expand to the plugin
directory there. Name plugin roles as `plugin:role` except for
`coordinator-workflow`, which exposes bare role names. Use the names
offered by the session's `delegate` tool.

- `tools: all` requests the full set the child may use. A list
  containing `all` or `*` fails, as does scalar `*`. An empty list
  leaves the default policy in force. Use an explicit nonempty list
  to narrow the role. Claude names like `Read` map to Evener tools.
  A role can also receive tools to manage tasks, use skills, and
  watch its own jobs. Check the role summary under `agent_type`
  when available. The `tools` in a launch result give the initial
  ceiling. Parent policy, delegation allowance, and sandbox limits
  still apply.
- Use catalog names for `skills`. A parent can skip a missing skill.
  When building a new prompt, a leaf omits `using-worktrees` because
  it lacks `manage_worktree`. Delegates omit `gardening-memory`
  because they cannot save memory. On restore, check the actual
  prompt. It can retain old instructions even after the preload
  disappears from the inventory.
- In a private task store, `insert: parent_tasks` marks where to put
  the caller's `task_list`. Without a marker the tasks follow the
  role's templates. Give the marker a title and prompt of its own.
  It becomes an ordinary task when the caller supplies no tasks.
  A delegate sharing the parent's task store rejects a nonempty
  `task_list`.

### Check where the delegate will run

Read `model` before delegating sensitive work. Check the user's
permitted providers, accounts, and budget. A role can switch instances
even when it gives only a model ID. That instance can receive the
task and context. A caller's explicit model cannot force an override
of a usable role preference. Avoid the role if the destination is
uncertain and the task must stay on a particular provider.

1. A usable role model wins. For a bare ID the registry picks one
   candidate. It prefers the current instance and looks for a ranked
   alternative only if the current instance has no match. If the
   candidate fails its check, go to step 2. A qualified `instance/model`
   can select another instance. A slash can also
   belong to the current instance's own model ID. Don't assume
   `sonnet`, `opus`, or `haiku` maps to a particular model.
2. For `inherit`, a missing preference, or a rejected preference,
   Evener tries the caller's `model` if supplied. Resolution errors
   here stop the launch. Otherwise the delegate inherits the parent's
   model. `fork_context` requires the same instance and model as the
   parent.
3. Check the parent's `model_fallbacks` before launch, even with
   `inherit` or `fork_context`. A failure during a model call can send
   the request and history to another configured instance.
4. Check `model` and `warnings` in the `delegate` result when present.
   The model names the selected primary. The warning text identifies
   a rejected preference and its replacement. The separate diagnostic
   event has the title `plugin agent model unavailable`. Check the
   actual provider attempts if the destination matters.
5. A saved delegate records its model choice, role prompt, and
   prepared skills. Start a new delegate in a new session
   to test changes to the role file.

To check a role, start a new session and ask for a delegate with the `hello-plugin:reviewer` role. A reply that only describes a review is not evidence that the delegate ran.

## Check a catalog before sharing it

Use a clean account on the intended host. Keep any credentials out of
the catalog and Git URLs. Use `.claude-plugin/marketplace.json` under
the catalog root. Give each plugin a stable, unique name and a source
such as `"./plugins/release-check"`. Include the full relative path.
Evener does not prepend `metadata.pluginRoot`.

1. Confirm the source with the user. Register the reviewed catalog
   with `evener plugin marketplace add --yes SOURCE`. Use `--ref TAG`
   before the source for a Git tag. Verify the registration using
   `evener plugin marketplace list --json`. This returns an object
   keyed by name.
2. Use `evener plugin marketplace browse --json MARKETPLACE`. Compare
   `plugins` with the intended entries. Check `skippedPlugins` and
   reject duplicates. An unsupported object such as a `git` or `npm`
   source can disappear from the installable list. Use `url` for a
   Git URL.
3. After the user approves a test install, run
   `evener plugin install --yes PLUGIN@MARKETPLACE`. Compare the
   path and full revision in `evener plugin list --json` with the
   expected files. For a relative source in a Git marketplace, compare
   the Git tree of the plugin directory. For a separate Git source,
   compare the commit. A local folder used in place has no recorded
   revision. The CLI list shows an empty `gitCommitSha` in that case.
4. To test a relative source, register a test catalog on a moving
   Git branch. Confirm the commit changing the plugin's files is
   available on that branch at the registered source. Check that
   the plugin directory's tree ID changed. If a symlink in the
   plugin points outside it, changing only the target can leave
   the old bytes installed. Ask the publisher to keep the file in the plugin
   tree or commit a tracked change there too. Then run
   `evener plugin marketplace refresh MARKETPLACE`. Review the change
   and use `evener plugin upgrade PLUGIN@MARKETPLACE` for the approved
   test. Compare revisions even if the version stays the same. After a failed
   `evener plugin upgrade --all`, list again. Other pairs can succeed.
   Retry just the failures after diagnosing them.
5. If the publisher changed a plugin's name, review the replacement
   as a new installation. Evener does not follow a `renames` map.
   Preserve the old installation for sessions still using it.

## Loading a local plugin

Use a reviewed local plugin. Inspect it first. The second command
starts a session and may run hooks and incur charges. Confirm that
this is the user's intent and supply a configured model.

```sh
evener plugin list --effective --plugin-dir "$PWD/hello-plugin"
evener --model provider/model --sandbox read-only --plugin-dir "$PWD/hello-plugin" --enabled-plugins=hello-plugin "/hello-plugin:hello world"
```

Give `--plugin-dir` an absolute path. The CLI can save a relative path
as given. Resuming from a different working directory could then load
another plugin. Repeat `--plugin-dir` for additional roots. For hub launches,
`plugin_dirs` adds roots from approved launch settings. A directory
adds a candidate. To load just that plugin, also select its name.
Keep files needed by running and saved sessions.

## Choose plugins for one native session

Identify the plugins the user wants to run. A plugin can start hooks and
servers even if the user only asks for a skill. Keep a one-session
choice out of Settings and TOML.

1. Check the host and working directory. Use the manifest name,
   e.g. `hello-plugin`. A marketplace key such as `hello-plugin@demo`
   identifies an installation. It isn't a launch name.
2. For a direct command, inspect `evener plugin list --effective
   --json` with the same `--plugin-dir` arguments. This lists the
   default selection. Also read `evener plugin list --json` and the
   manifests under the reported `installPath` values. Even a disabled
   installation can take precedence over a requested bundle. For the
   hub, call `evener/plugin/preview` on the target host with the
   intended `cwd` and `launchOverrides`. Preview can write to the
   plugin store. Check the sources and diagnostics.
3. Leave the selection out for defaults. Otherwise supply every name
   to keep. The first loadable copy of each name wins. Check for an
   explicit directory shadowing an installed or bundled plugin.
   A selection never pins the source or version.
4. If preview returns `selectionErrors`, restore the missing plugin
   or agree on a revised list. Never silently drop a name, load all,
   or enable the plugin globally. Retry the preview after any change.
5. For a direct run, look for `[plugin] loaded` on stderr. With
   `--verbose`, check the `name` and `dir` in `PLUGIN_LOADED` events
   instead. Keep those logs private. For a hub session, check
   `thread.evener.diagnostics` from a live `thread/read`. Look at
   `plugins`, `commands`, and `skills`. A missing inventory leaves
   the result unverified. A plugin can load with one component
   missing. Check the session warnings.

| Intent | CLI | AppWire `launchOverrides` |
| --- | --- | --- |
| Use defaults | omit `--enabled-plugins` | omit `enabledPlugins` |
| No plugins | `--enabled-plugins=` | `"enabledPlugins":[]` |
| Only two named plugins | `--enabled-plugins=one,two` | `"enabledPlugins":["one","two"]` |

Repeat flags append names. An empty flag after a name leaves that
name in the list. Use lowercase ASCII letters and digits, with
single hyphens between words. Avoid spaces and duplicate names.
A named plugin can load even if disabled by default. These choices
leave independent skill directories, commands, and MCP servers alone.

On `--resume` or `--resume-last`, omit the flag. Evener reads the
saved plugin directories again. Warn the user if files moved or
changed. To choose again with earlier context, use `--resume-with`.

## Marketplaces and installed plugins

Put options before positional arguments.

| Command | Purpose |
| --- | --- |
| `evener plugin marketplace add --yes [--ref REF] [--replace] SOURCE` | Register a catalog. Use `--replace` to allow replacing a registered source |
| `evener plugin marketplace list [--json]` | List marketplaces |
| `evener plugin marketplace browse [--json] MARKETPLACE` | Browse its catalog |
| `evener plugin marketplace refresh MARKETPLACE` | Refresh the catalog |
| `evener plugin marketplace remove MARKETPLACE` | Unregister the marketplace. Keep its installed plugins |
| `evener plugin install --yes PLUGIN@MARKETPLACE` | Install with enabled on and auto-upgrade off |
| `evener plugin list [--effective] [--plugin-dir DIR] [--json]` | Installed entries, or default CLI selection with the given directories under `--effective` |
| `evener plugin enable PLUGIN@MARKETPLACE` or `evener plugin disable PLUGIN@MARKETPLACE` | Change the default |
| `evener plugin upgrade PLUGIN@MARKETPLACE`, or `upgrade --all` | Try one upgrade, or all eligible installations regardless of automatic opt-in |
| `evener plugin auto-upgrade [--off] PLUGIN@MARKETPLACE` | Opt in or out of automatic upgrades |
| `evener plugin check-now [--json]` | Run one upgrade pass for opted-in plugins |
| `evener plugin remove PLUGIN@MARKETPLACE` | Uninstall |
| `evener plugin doctor [--json]` | Diagnose the plugin store without changing it |
| `evener plugin gc [--json]` | Remove leftover marketplace clones |

Both add and install stop without `--yes`. Pass it only for an
approved source and action. Use HTTPS, `git@…`, or GitHub `owner/repo`.
For a local marketplace supply its absolute path on that host.
The store retains the path. Relative paths can resolve to another
folder on the next run. The CLI can read a path with just one slash as GitHub
shorthand. For a directory directly under the filesystem root,
include a trailing slash, for example `/plugins/`. For a Git source, `--ref` takes a branch or tag name.
A branch follows updates on refresh. A tag pins the checkout.
`refs/heads/main` is invalid.

A new store seeds `claude-plugins-official`
(`anthropics/claude-plugins-official`) and `superpowers-marketplace`
(`obra/superpowers-marketplace`) as unfetched entries. The hub's
startup refresh, manual refresh, browse, or install can fetch them. Removing one leaves it out of the list.
The store defaults to `~/.config/evener/plugins/` under the host
account. An absolute `XDG_CONFIG_HOME` replaces `~/.config`. Use
the CLI or Settings to change the store.

For a web install, use the selected host's hub account and match its
`HOME` and `XDG_CONFIG_HOME`. Check `evener plugin marketplace list
--json` against the marketplace heading. Match the source address,
subdirectory, and pin (`sha` or `ref`). Check **Manage → Install
location** after a fetch. A matching name
alone can identify a different catalog. Stop if you cannot verify
the same store. Redact credentials in URLs before sharing results.

Check `evener plugin marketplace browse --json MARKETPLACE` before
installing. The web sheet's source identifies the marketplace.
Install and upgrade use the first exact name match in `plugins`.
Inspect that entry's `source` for a separate repository, pin, or
directory. Review both the entry's component declarations
and the source files.

For `source.rel: true`, run `evener plugin marketplace list --json`
again after browsing. A first fetch fills in `installLocation`. Start
there, append the marketplace's `source.path` for a `git-subdir`
registration, then follow the plugin's `source.path`. A leading slash
still starts at the catalog root. An omitted path means that root.
Inspect the files on the host. Check links and `..`, especially in local
catalogs, which can point outside their roots. For a `directory`
source without `rel: true`, stop if the path is relative. The hub
and CLI can resolve it from different working directories.

Check `evener plugin list --json` before installing. When a catalog
points to a local folder used in place, `upgrade` keeps the previous
`installPath` even if the folder changed. To switch folders, confirm
the new source and reinstallation with the user. Record both switches,
reinstall, verify `installPath`, and restore the approved settings.
Reinstalling resets enabled to true and auto-upgrade to false.

## Diagnose a missing plugin

1. Match the host, account, and store. Use `evener plugin list --json`
   for installations and `evener plugin marketplace list --json` for
   sources. A plugin can outlive its marketplace. It can still load
   from disk even though upgrades from that marketplace fail.
2. Check the working directory and launch settings. `list --effective`
   shows the default CLI selection. Repeat `--plugin-dir` for each
   explicit directory. For a hub launch check **New session → Plugins**
   and its preview diagnostics. Read the source and version before
   changing a switch.
3. Selection uses the **manifest name**. The first loadable copy wins.
   Explicit directories come first, then installations enabled by
   default, then disabled ones. A requested bundled plugin fills a
   name still missing. Inspect duplicate warnings before relying on
   the source. `--enabled-plugins=a,b` selects just those names, even
   if disabled by default. `--enabled-plugins=` selects none.
4. In **Settings → Extensions → Plugins**, open the installed entry.
   Contents lists bare names. For example, invoke `hello` from
   `hello-plugin` as `/hello-plugin:hello`. Check warnings for skipped
   components and hook events Evener won't fire. Retry a failed read.
   A plugin load error calls for `evener plugin doctor` and inspection
   of the files on that host.

## Check an update or removal

- For plugins in the marketplace repository, refresh the checkout with
  `evener plugin marketplace refresh MARKETPLACE` before a CLI upgrade.
  Review the updated entry. Compare `gitCommitSha` in `evener plugin
  list --json` before and after. An unchanged revision also prints
  “Upgraded”. An upgrade preserves the switches.
- The web **Upgrade** button depends on a revision check. If it's
  absent, verify the registration and catalog, the plugin's source,
  and any fetch warnings. A plugin used in place needs no download.
  `evener plugin check-now` can **install** updates. With `--json`,
  inspect `error` as well as `updated` even on exit code zero.
- Renaming a marketplace changes installed references. List them
  again before issuing a command. Replacing the source can redirect
  upgrades. Review the replacement and any auto-upgrade settings
  with the user.
- Upgrade preserves previous revisions. `gc` keeps published plugin
  revisions and can delete unused marketplace clones. Uninstall can
  delete the current cached revision. Protect sessions that may
  need it on resume. If cleanup fails after removal, list plugins
  and marketplaces again before retrying. The registry change may
  already have succeeded.

## Bundled plugins

Both load only when named, for example `--enabled-plugins=evener-feedback`.

| Plugin | Purpose |
| --- | --- |
| `coordinator-workflow` | Coordinator and implementation delegate roles |
| `evener-feedback` | The `evener-feedback:reporting-feedback` skill, which reports problems to `prime-radiant-inc/evener`. Its Python 3 helper searches issues and recent merged PRs, adds a +1 to an open duplicate, checks for a newer build, and attaches build information to what it posts |

## Investigate a saved session

Use a trusted terminal on the session's host. If you lack access,
ask the operator to check. A sandbox can hide the registry and make
an installation list look empty.

1. Match the host account, `HOME`, and `XDG_CONFIG_HOME`.
   Check which store supplied the session. For the default store use
   `evener plugin doctor --json`. If `evener serve` used `--plugin-root`,
   use `evener doctor plugins --store-root PATH --json` with that absolute
   path. With sandboxing enabled, the config mask stays at the config
   root. Verify the session cannot read a custom store's private files.
   Even `read-only` allows reads outside the workspace on unmasked paths.
   Both commands probe writability with a temporary file in an
   existing store. Neither creates the store or runs its migrations.
   Read `level` and `check` on each finding.
   A successful command can return `FAIL` findings.
2. For a native session, use `evener doctor locate SESSION --json` and
   inspect only `config.plugin_dirs` in the file at `meta_path`.
   For a custom state root, use `evener doctor locate SESSION
   --state-dir PATH --json`. Keep paths private. A missing field or
   file gives no proof that a cached revision is safe to delete.
3. `evener plugin` targets the default store. Only if it matches,
   compare the saved directories with `installPath` in `evener plugin
   list --json`. Listing can finish a pending marketplace rename.
   Use the resulting marketplace name when referring to the plugin.
   Disabling a plugin changes its default for new sessions. It does
   not withdraw access from a session that already selected it.
4. If a plugin loads without its skills, check the launch environment
   for `EVENER_NO_USER_SKILLS=1`. It excludes plugin skills from the
   native session catalog even for `--plugin-dir`. The startup count
   can still include these skills. Check the session's skill list.
5. Check access to the exact directory, manifest, skill, and companion
   files. A missing source can produce both a skill diagnostic and a
   skipped-plugin warning. Keep the other plugins available. A fresh
   invocation of a known skill may find a replacement under the same
   cache key. Resuming a session does not search for a newer folder.
   A continuation that requires the old source cannot substitute one.

| Doctor check | What to do |
| --- | --- |
| `retained_cache_revision` | Leave it in place. A stopped session or delegate may need it. |
| `orphan_scan_skipped` | Read the lock error. Wait for a competing writer or check access and filesystem locking support, then rerun Doctor. |
| `marketplace_pending_rename` | For the default store, run `evener plugin marketplace list` when ready to migrate. Use the new name. |
| `install_path_inaccessible` or `install_path_not_directory` | Check mounts and permissions. Preserve anything at the path. Restore a missing local folder from its original source. |
| `version_mismatch` | Compare the manifest and registry. Local edits can explain the difference. An unchanged Git revision skips the upgrade even if the installed files changed. |
| `auto_upgrade_in_place` | Check the current catalog. A relative entry can switch from local files to Git. Review the new source before letting automatic upgrades run. |
| `component_invalid` | Inspect the named component. Disabling the plugin can help future launches. |

Before reinstalling, verify the CLI targets the correct store. Confirm
the catalog and plugin source with the user. A directory entry may have
moved or disappeared. Check that it still points to the intended files.
Record both switches. Reinstalling with `evener plugin install --yes
"PLUGIN@MARKETPLACE"` starts enabled with auto-upgrade off.
Check the new path and switches. Reinstallation may use another path.
Never promise it will repair a saved session.

`evener plugin gc --json` changes the store. The result lists removed
marketplace clones. An empty list can accompany cleanup of abandoned
staging or a store migration. Keep published revisions and the private
Git archive intact.
