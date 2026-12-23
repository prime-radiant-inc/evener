# Configuration

Change how new sessions run: the model, reasoning effort, sandbox, limits and extensions.

## Change a setting

| To change | Go to |
| --- | --- |
| Defaults for all new sessions on a host | **Settings → Agent setup → Session defaults** |
| Defaults for one project | the project's menu in the sidebar, **Project settings** |
| Just one session | the options on **New session** |
| Models, endpoints and API keys | [Connect a provider](connecting-a-provider.md) |
| Plugins | **Extensions → Plugins** |
| MCP servers | **Settings → Extensions → MCP servers** |
| Custom agents | **Settings → Agent setup → Agents** |
| [External harnesses](external-harnesses.md) | **Settings → Agent setup → External harnesses** |

A choice on **New session** beats project settings, which beat session defaults. Pick the host first; settings belong to the host that runs the session.

You can also ask Evener to do it:

> In /srv/projects/myapp, make new sessions use high reasoning effort. Leave my other settings alone.

## Set a project default

1. Start a session in the project's directory so it appears in the sidebar.
2. Open the project row's menu and choose **Project settings**.
3. Under **Local overrides**, change the setting, then select **Save launch defaults**. This is private to you.
4. Start a new session and check its settings.

## Override one command-line run

Pass [CLI flags](cli.md#one-shot-options). They apply to that run and save nothing.

```sh
evener --model "$MODEL" --reasoning-effort high 'Summarize the README'
```

Set `MODEL` to a configured `provider/model`. A direct `evener` command **doesn't read** the hub's `launch.toml` files, including a sandbox you set there.

## When a change takes effect

- Launch settings and plugins apply to new sessions. Running and resumed sessions keep what they started with.
- Provider file edits are picked up by the hub. If an edit is invalid, the hub keeps the last good version.
- Changes to `hub.toml` or the shell environment need a hub restart.

## Trust a repository's settings

A repository can ship settings in `.evener/launch.toml`. They do nothing until you trust the file.

Open **Project settings** and review **Repository settings**. Read the commands, MCP servers, extension folders, environment variables and prompt files, because they can run code. Select **Trust this file** only if you want all of it. If the file changes, you may be asked again.

Trusting it doesn't audit the plugins or hooks it points to.

<a id="merge-rules"></a>

## The sandbox floor on a single launch

If the host's session defaults set a sandbox other than off, a single launch can match or tighten it, and the hub refuses a weaker one.

## Keep secrets out of launch settings

Put API keys in the provider connection form or the credential store. Evener refuses launch environment variables whose names look like keys or tokens, but that check only reads the name.

## If a setting didn't take effect

Check that you're on the right host and working directory, that you started a new session, and whether a project setting or **New session** choice overrides it. Or ask Evener why. [Troubleshooting](troubleshooting.md) has more.

Editing the files yourself? See the [configuration reference](../internal/bundled/skills/operating-evener/references/configuration.md).
