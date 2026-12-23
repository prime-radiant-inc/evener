# Evener documentation

Evener runs coding agents on your own machines and gives you one place to follow them. These guides get you from an empty terminal to a first finished task, then cover each part when you need it.

**New here?** [Set up Evener and finish your first task](getting-started.md). It takes one small practice project, a model you have access to, and basic terminal and Git knowledge. To look around before installing anything, [try the demo](https://evener.org/try.html).

## What do you want to do?

- **Get good work out of an agent.** [Daily work](daily-work.md) covers asking, steering, answering questions and reviewing the result.
- **Connect a different model.** [Connect a model](connecting-a-provider.md) covers API keys, subscriptions, cloud accounts and your own server. For local models, see [Ollama](ollama.md).
- **Run several agents on one repository.** Give each its own checkout with [worktrees](worktrees.md).
- **Use Claude Code, Codex or another agent inside Evener.** See [external harnesses](external-harnesses.md).
- **Limit what an agent can touch.** Start with [access and sandboxing](sandboxing.md), then read the wider [security guide](security.md).
- **Work on another machine.** Attach it as a [remote host](evener-hub-remote-operations.md).
- **Reach Evener from your phone.** Set up the hub's address, then [connect the iPhone app](native-app.md).
- **Run something every morning.** Create a [schedule](schedules.md).
- **Teach it how your team works.** [Choose between a skill, plugin, hook and MCP server](extensions.md).
- **Call it from a script or CI.** See [automation](automation.md).
- **Fix something that's broken.** Find your symptom in [troubleshooting](troubleshooting.md).

## Understand it

[How Evener works](concepts.md) explains hosts, the hub, sessions, delegates and jobs in a few minutes. It helps once you have run a task or two.

## Look something up

- [Command line](cli.md) and [environment variables](environment-variables.md)
- [Configuration](configuration.md), [providers and models](llm-providers.md) and [provider configuration](internals/llm-provider-config-and-launch.md)
- [Hooks](hooks-reference.md), [skills and commands](skills-reference.md), [MCP](mcp-reference.md) and [Managers](managers.md)
- [Hub runbook](evener-hub.md), [hub endpoints](internals/evener-hub-endpoints.md), [device pairing](device-pairing.md) and [idle retirement](internals/daemon-idle-retirement.md)
- [AppWire protocol](appwire-protocol.md), [job control](internals/job-control.md) and [delegate contracts](internals/subagent-runtime-contracts.md)
- [Upgrading](../UPGRADING.md)

## Work on Evener itself

[Developing Evener](developing-evener/README.md) covers building and testing. The [subsystem map](product/subsystems.md) shows which code owns what.
