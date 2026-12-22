# Evener documentation

Put a coding task in Evener's hands without losing sight of what changed or how it was checked. Start with a small, disposable project, then use the same pattern in your own repository: state the goal, follow the work, and verify the result.

**New here? [Get started](getting-started.md)** takes you from installation and provider setup to a repaired program with an independent acceptance check. You need basic terminal and Git knowledge, not previous experience with coding agents.

This documentation follows **main**, not a fixed release. Use a snapshot, the latest successful build from main, for the closest match. The [installation guide](getting-started.md#install-evener) explains the release alternative.

## Start

- [Get started](getting-started.md): install, authenticate, and finish your first task.
- [How Evener works](concepts.md): the few concepts behind the interface.

## Use Evener

- [Daily work](daily-work.md): send and steer requests, triage Needs you, attach files and `@` mentions, inspect documents, manage parallel work, resume, fork, and review.
- [Worktrees](worktrees.md): isolate root-session and delegate edits in managed Git worktrees.
- [External harnesses (ACP)](external-harnesses.md): run Claude Code, Codex, Pi, OpenCode, Antigravity, or custom ACP harnesses on your workspace host.
- [Code Mode](code-mode.md): batch tools, filter large artifacts, and orchestrate sub-LM and subagent workflows in sandboxed JavaScript.
- [HTML previews](html-previews.md): author and inspect interactive single-page HTML snapshots inside web transcripts.
- [Native app](native-app.md): obtain the Swift iPhone client and connect it to your hub (plus a pointer to the separate Playdate client).
- [Device pairing](device-pairing.md): authorize a phone or other device to connect to your hub via QR, link, or sound.
- [Memory](memory.md): retain useful lessons, garden and correct pages, understand scope, or opt out per session.

## Configure

- [Connect a provider](connecting-a-provider.md): configure and verify a model connection.
- [Environment variables](environment-variables.md): set the execution host's process environment.
- [Provider configuration and launch](llm-provider-config-and-launch.md): resolve provider instances and launch settings.
- [Configuration](configuration.md): providers, credentials, launch layers, scope, and trust.
- [Model providers](llm-providers.md) and [Ollama for local models without a hosted-provider key](ollama.md): choose where to run your model.
- [Sandboxing](sandboxing.md): understand file, process, network, and host-floor boundaries.

## Extend

[Extend Evener](extensions.md) helps you choose between reusable instructions, plugins, hooks, external tools, and external harnesses:

- [Skills](skills.md): reusable playbooks, slash commands, and bundled guides.
- [Plugins](plugins.md): marketplaces, Settings management, and custom delegate roles.
- [Hooks](hooks.md): shell and prompt hooks on session and tool lifecycle events.
- [MCP servers](mcp.md): external tool servers, configuration layers, and OAuth sign-in.

## Automate and integrate

- [CLI reference](cli.md): commands, options, and output contracts.
- [Automation](automation.md): scripting recipes and Manager sessions.
- [Scheduled jobs](schedules.md): recurring cron sessions managed by the hub and `/schedules`.
- [Integrations](integrations.md): connect a client and understand its lifecycle.
- [Subagent runtime contracts](subagent-runtime-contracts.md): understand delegate lifecycle and execution rules.
- [AppWire protocol](appwire-protocol.md): the exact client/server contract.

## Operate and troubleshoot

- [Security](security.md): review trust boundaries, credentials, and backups.
- [Troubleshooting](troubleshooting.md): start with the symptom you see.
- [Hub runbook](evener-hub.md): run the service, manage updates, and understand its configuration.
- [Hub endpoints](evener-hub-endpoints.md): listener, client destination, public URL, and discovery commands.
- [Daemon idle retirement](daemon-idle-retirement.md): why an idle session's process stops, and how it comes back.
- [Remote operations](evener-hub-remote-operations.md): work across hosts, deploy remote hubs, and provision host configuration.
- [Job control](job-control.md): exact delegate, shell-job, and watch contracts.
- [Upgrading](../UPGRADING.md): breaking changes and migration notes between builds.

## Develop Evener

These references live in the repository rather than on this site.

[Developing Evener](developing-evener/README.md) covers building and testing the product. The [subsystem map](product/subsystems.md) points to source owners; it is an implementation reference, not an additional setup guide.
