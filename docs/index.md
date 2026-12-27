# Evener documentation

Evener is an agentic coding studio that runs on your own machines. Its agent reads your project, edits code, runs commands and checks the result, and the tools around it are included.

**New here?** [Install Evener and finish your first task](getting-started.md), or [try the demo](https://evener.org/try.html) without installing anything.

## What do you want to do?

- **Get good work out of an agent:** [daily work](daily-work.md)
- **Connect a model:** [connect a model](connecting-a-provider.md), or [Ollama](ollama.md) for local models
- **Run several agents on one repository:** [worktrees](worktrees.md)
- **Use Claude Code, Codex or another agent:** [external harnesses](external-harnesses.md)
- **Limit what an agent can touch:** [sandboxing](sandboxing.md) and [security](security.md)
- **Work on another machine:** [remote machines](evener-hub-remote-operations.md)
- **Use your phone:** [iPhone app](native-app.md)
- **Run something every morning:** [scheduled jobs](schedules.md)
- **Teach it how your team works:** [skills, plugins, hooks and MCP](extensions.md)
- **Call it from a script or CI:** [automation](automation.md)
- **Fix something broken:** [troubleshooting](troubleshooting.md)
- **Understand a term:** [how Evener works](concepts.md)

## Look something up

- [Command line](cli.md) and [environment variables](environment-variables.md)
- [Configuration](configuration.md) and [providers and models](llm-providers.md)
- [Running a hub](evener-hub.md) and [upgrading](../UPGRADING.md)

Building a client? See [integrations](integrations.md), the [AppWire protocol](appwire-protocol.md) and [device pairing](device-pairing.md). Exact file formats are under **Reference** in the sidebar.

## Using the guide from an agent

Start with [the Markdown index](https://evener.org/llms.txt). Follow its links
to complete chapters, including the [CLI reference](cli.md) and [AppWire
catalog](appwire-protocol.md). The index follows `main`. Check
`evener --version` and the installed command's help before relying on a flag.

If you run inside Evener and need to change its settings, start with the
[operating skill](../internal/bundled/skills/operating-evener/SKILL.md).
Confirm which machine runs the session before editing files. For scripts,
[check the result](automation.md#capture-one-result) before reporting success.

Changing Evener's code? See [internals](internals/README.md) and [developing Evener](developing-evener/README.md).
