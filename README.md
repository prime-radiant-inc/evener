# Evener

Evener is a coding agent that works in your project: it reads files, runs commands, edits code, and checks the result. Use the browser workspace to follow and steer work across local and remote hosts, the CLI to run tasks from scripts, or the native iPhone client to reach your hub away from your desk. The hub connects these clients to native Evener sessions, external ACP harnesses, and recurring scheduled jobs.

**[Get started](docs/getting-started.md)** to install Evener, connect a model provider, and repair a small program with a check you can run yourself.

```sh
curl -fsSL https://evener.org/install.sh | sh
evener hub
```

These guides track **main**, and the installer picks the latest tagged release, which can lag them. [Get started](docs/getting-started.md) also covers installing the newest snapshot. To look around first, [try the demo](https://evener.org/try.html).

Start the service with `evener hub`. Its listener (`--addr`, `EVENER_HUB_LISTEN_ADDR`, or TOML `addr`), a client's destination (`--hub-url` or `EVENER_HUB_URL` where supported), and the advertised `public_url` are separate settings. See [hub endpoints](docs/internals/evener-hub-endpoints.md) for discovery and migration.

## Find your next step

| You want to… | Read |
| --- | --- |
| Install and finish a first task | [Get started](docs/getting-started.md) |
| Steer work, triage Needs you, resume, or review changes | [Daily work](docs/daily-work.md) |
| Understand sessions, delegates, jobs, worktrees, and memory | [How Evener works](docs/concepts.md) |
| Isolate parallel edits with Git worktrees | [Worktrees](docs/worktrees.md) |
| Run Claude Code, Codex, Pi, OpenCode, or Antigravity via ACP | [External harnesses](docs/external-harnesses.md) |
| Batch tools and subagents in sandboxed JavaScript | [Code Mode](docs/code-mode.md) |
| Build and view interactive single-page HTML snapshots | [HTML previews](docs/html-previews.md) |
| Choose models and configure access | [Configuration](docs/configuration.md) |
| Add skills, plugins, hooks, or MCP servers (with OAuth) | [Extend Evener](docs/extensions.md) |
| Run recurring sessions on a cron schedule | [Scheduled jobs](docs/schedules.md) |
| Run Evener from a script or orchestrate with Managers | [CLI reference](docs/cli.md) and [Automation](docs/automation.md) |
| Work across remote hosts and provision configuration | [Remote operations](docs/evener-hub-remote-operations.md) |
| Connect a custom client | [Integrations](docs/integrations.md) |
| Connect an iPhone | [Native app](docs/native-app.md) |
| Diagnose a problem | [Troubleshooting](docs/troubleshooting.md) |
| Upgrade an existing install | [Upgrading](UPGRADING.md) |

The [documentation home](docs/index.md) brings these paths together. The [evener.org website and published guide](https://evener.org/) uses the same Markdown sources.

## Work with evidence

Give Evener a goal, boundaries, and a way to check success. Read its changes and rerun the relevant checks before accepting the result. A model's summary is not a test result, and stopping a session does not undo its edits.

Evener can send project content to your selected model provider and execute tools on the session's host. Review [sandboxing](docs/sandboxing.md) before using an unfamiliar repository or granting broader access. Keep credentials out of prompts and source files.

## Contribute

For source builds, architecture, and test requirements, start with [Developing Evener](docs/developing-evener/README.md). [The subsystem map](docs/product/subsystems.md) connects product behavior to its implementation. User documentation lives in `docs/`; implementation proposals and historical records are not promises of shipped behavior.

## License

Evener is free and released under the [MIT License](LICENSE). It includes code from Kilroy, also under the [MIT License](LICENSE-kilroy).
