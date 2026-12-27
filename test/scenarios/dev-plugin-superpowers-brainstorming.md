# Check plugin selection with a brainstorming skill

Verify how a plugin directory reaches the launch preview, slash menu,
and running session. The test fixture uses the names `superpowers` and
`brainstorming`. It includes no third-party code or startup hook.

## Pre-state

Follow the [setup checklist](../../docs/developing-evener/agentic-testing.md#setup-checklist).
Use a disposable home, isolated config and state roots, a private
loopback hub, and an empty project as `cwd`. Leave `EVENER_NO_USER_SKILLS`
unset. For the live session check, configure a local scripted provider
and model. The draft checks need no model.

## Steps and expected results

Create the plugin in the test environment on the hub host, outside
the project. Keep the printed absolute path for `pluginDirs`.

```bash
fixture=$(mktemp -d)
plugin="$fixture/superpowers"
mkdir -p "$plugin/.claude-plugin" "$plugin/skills/brainstorming"
printf '%s\n' '{"name":"superpowers","version":"0.1.0"}' >"$plugin/.claude-plugin/plugin.json"
cat >"$plugin/skills/brainstorming/SKILL.md" <<'SKILL'
---
name: brainstorming
description: Identify the blue lantern in this test.
---
Report the color of the lantern.
SKILL
printf '%s\n' "$plugin"
```

[Connect and initialize AppWire](../../docs/developing-evener/agentic-testing.md#driving-appwire-directly-the-browser-free-lever).
Use the following parameters for `evener/plugin/preview`. Substitute
the two absolute paths. Point `pluginDirs` at the plugin root, one
level above `skills`.

```json
{"cwd":"/path/to/project","launchOverrides":{"pluginDirs":["/path/to/superpowers"]}}
```

Send the same parameters plus `"harness":"evener"` to
`evener/spawn/slashCatalog`. Check both methods for each row.
Vary only `launchOverrides.enabledPlugins`.

| Selection | Preview result | Slash catalog result |
| --- | --- | --- |
| Omit the field | `superpowers` selected, `skillCount` 1 | `superpowers:brainstorming` present |
| `[]` | Same candidate and count, `selected` false | Skill absent |
| `["superpowers"]` | Candidate selected again | Skill present again |

Each time the skill appears, check `available` and `userInvocable`
are true and the description mentions the blue lantern. Try preview
with `["missing"]`. Expect `selectionErrors` to name `missing`.
A diagnostic about some other plugin cannot satisfy that check.

For the live check, send `thread/start` with the named selection,
the test model, and no initial prompt.

```json
{"harness":"evener","cwd":"/path/to/project","model":"provider/model","input":[],"launchOverrides":{"pluginDirs":["/path/to/superpowers"],"enabledPlugins":["superpowers"]}}
```

Read `result.thread.evener.ref`. Call `thread/read` with this `ref`
and `includeTurns: false`. Match the returned reference. Under
`result.thread.evener.diagnostics`, require `superpowers` in `plugins`
and the same named skill and description in `skills`. Fail if the
live inventory is absent or disagrees.

Start a second thread with the same parameters except for
`"enabledPlugins":[]`. Require a different reference. Read that
thread by its own reference and match it again. Require both
inventory arrays. Neither `superpowers` in `plugins` nor
`superpowers:brainstorming` in `skills` should appear. This catches
workers that ignore the selection and load the default set.
If you could only check the draft, report the live checks as untested.

To check compatibility with a particular Superpowers release, repeat
in a fresh environment with a reviewed local checkout. Record the
revision, verify its manifest and skill frontmatter, and adjust the
expected names, counts, and description to match. Review hooks and
servers before starting. A hook message alone cannot prove skill
discovery. This test never asks a model to perform brainstorming.

## Cleanup

Send `thread/shutdown` for each test reference. Stop the isolated hub
and the scripted provider. Dispose of the temporary fixture and test
environment together once no session needs them. Keep any borrowed
checkout intact.
