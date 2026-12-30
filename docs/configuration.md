# Configuration

Change how new sessions run: the model, reasoning effort, sandbox, limits and extensions.

## Change a setting

| To change | Go to |
| --- | --- |
| Defaults for all new sessions on a host | **Settings → Agent setup → Session defaults** |
| Defaults for one project | the project's menu in the sidebar, **Project settings** |
| Just one session | the options on **New session** |
| Models, endpoints and API keys | [Connect a model](connecting-a-provider.md) |
| Plugins | **Settings → Extensions → Plugins** for defaults or [choose plugins for one session](extensions.md#choose-plugins-for-one-session) |
| MCP servers | **Settings → Extensions → MCP servers** |
| [Standing instructions](#give-new-sessions-standing-instructions) | **Settings → Agent setup → AGENTS.md** |
| Custom agents | **Settings → Agent setup → Agents** |
| [External harnesses](external-harnesses.md) | **Settings → Agent setup → External harnesses** |

A choice on **New session** beats project settings, which beat session defaults. Pick the host first; settings belong to the host that runs the session.

You can also ask Evener to do it:

> In /srv/projects/myapp, make new sessions use high reasoning effort. Leave my other settings alone.

## Give new sessions standing instructions

Open **Settings → Agent setup → AGENTS.md**. Choose the host where
you run Evener and check the path above the editor. For a preference
you want across projects, add a short instruction such as this one.

> When you change a calculation, include a worked example with the result.

Choose **Save** and start a new Evener session. A running session keeps
its instructions. A native Evener session normally keeps them on
resume too. To undo a change, edit and save the file again. **Revert**
only discards an unsaved edit.

**Save** replaces the entire file. Copy your draft before switching
hosts or loading another version. If Evener reports a change, **Load
current** shows the copy the browser last received. For edits made
outside Evener, reopen the page to read the file again. Compare the
copies before saving. Keep secrets out. The text goes to the model,
and the saved file can be readable by other users on the host.

For rules specific to a project, add `AGENTS.md` to the repository instead. Evener
reads personal instructions first, then project files from the Git
root down to the session's working directory. Outside Git it checks
only that directory. Keep the personal file and the combined project
files within 32 KiB each. If you see **Instruction docs truncated**,
shorten the files it names or move details into a [skill](skills.md).

The built-in `explorer` role omits these files. An external harness
normally supplies its own prompt. In Full mode, Evener builds a prompt
with personal and project instructions when it opens the tools host.
That can happen on resume too.

These instructions guide the model. They grant no access. Use a
[hook](hooks.md) for a check that must run every time.

## Set a project default

1. Start a session in the project's directory so it appears in the sidebar.
2. Open the project row's menu and choose **Project settings**.
3. Under **Local overrides**, change the setting, then select **Save project overrides**. Evener writes `.evener/launch.local.toml` in that directory. Keep it out of version control.
4. Start a new session and check its settings.

## Override one command-line run

Pass [CLI flags](cli.md#one-shot-options). They leave your launch files unchanged. Evener still saves the session.

```sh
evener --model "$MODEL" --reasoning-effort high 'Summarize the README'
```

Set `MODEL` to a configured `provider/model`. A direct `evener` command **doesn't read** the hub's `launch.toml` files, including a sandbox you set there.

## When a change takes effect

- Launch settings and plugin defaults apply to new sessions. A resumed session keeps its plugin directories. Changes to the files there can affect it.
- Provider file edits are picked up by the hub. If an edit is invalid, the hub keeps the last good version.
- Changes to `hub.toml` or the shell environment need a hub restart.

## Session spawning

Session spawning is a host-wide default (`session_spawning`), off by default. Set it under **Settings → Agent setup → Session defaults**. A fresh native launch can override it with `sessionSpawning`: `Default` follows the host default, `On` allows spawning, and `Off` withholds it even when the host default is on. Use **Session spawning** on **New session**, or `evener serve --session-spawning` on the command line. It is not a project setting.

The per-launch choice is saved with the session and survives resume, restart and Clear. Changing the host default affects new sessions only; existing sessions keep their saved allowance. Each session started by another session resolves the host default in effect at its own start and does not copy the starter's per-launch override. With the host default on, those sessions can start further sessions; there is no hub-wide or depth limit.

A native root session allowed to spawn sessions can [start an independent ordinary session](automation.md#sessions-that-start-sessions) with `start_session(task)`. That session is not a delegate and the starter gains no management or supervision authority over it.

The new session uses the starter's model and reasoning effort while that provider instance is enabled. If the starter leaves effort unset, the new session uses the model's reported default when available. If you disable the instance, new sessions use the usual launch defaults for both settings. The hub refuses the start if there's no enabled default model.

The new session uses the stricter of the starter's sandbox and the current host sandbox. If neither mode satisfies both sets of restrictions, the hub refuses the start. Tools stay offline if either sandbox blocks network access.

## Trust a repository's settings

A repository can come with its own Evener settings. Evener doesn't use them until you trust them. Your session still starts, and tells you what it left out.

Review the two launch files in the selected directory's `.evener`
folder and the MCP file in the Git root's `.evener` folder.

- `launch.toml`: settings shared with everyone who uses the repository.
- `launch.local.toml`: settings for your copy only. When you save **Project settings** in Evener, your version is approved for you. If an unapproved `launch.local.toml` is already on disk, saving refuses to replace it until you approve or delete it.
- `mcp.json`: [MCP servers](mcp.md).

If an approved launch file names another MCP config file, review that
file separately. A file you also name in **Session defaults** skips
this additional check. If you name a file inside the project in
**New session**, Evener remembers that choice when you resume that
session. Other sessions still need approval if only the project names
the file. A browser draft can keep your choice for another launch.
Clear one-time entries from **Advanced → MCP config files**.

Until you approve a file, nothing in it applies, not even a stricter sandbox. Once approved, `launch.toml` and `launch.local.toml` can set the same things. Where both set the same single value or environment variable, `launch.local.toml` wins. Skill folders, plugin folders and MCP servers from both files are combined. Paths in `launch.toml` must be relative to the folder that holds `.evener`, without leading out of that folder or escaping through a symlink. Paths in `launch.local.toml` can also be absolute. A path that starts with `~/` is ignored in both.

Open **Project settings** and review **Repository settings**. Read the commands, MCP servers, extension folders, environment variables and prompt files, because they can run code. Select **Trust this file** only if you want all of it. New content needs approval. Evener remembers approved hashes for the project across branch changes and linked worktrees.

Approval covers the settings file itself. It doesn't cover the programs, plugins or prompt files it points to, and Evener won't ask again when those change.

<a id="merge-rules"></a>

## Require a sandbox for new sessions

If a host's session defaults turn the sandbox on, choosing a weaker mode on **New session** is refused. You can still choose a stricter one.

## Keep secrets out of launch settings

Put API keys in the provider connection form or the credential store. Evener refuses launch environment variables whose names look like keys or tokens, but that check only reads the name.

## If a setting didn't take effect

Check that you're on the right host and working directory, that you started a new session, and whether a project setting or **New session** choice overrides it. Or ask Evener why. [Troubleshooting](troubleshooting.md) has more.

Editing the files yourself? See the [configuration reference](../internal/bundled/skills/operating-evener/references/configuration.md).
