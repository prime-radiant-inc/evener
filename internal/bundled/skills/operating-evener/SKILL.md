---
name: operating-evener
description: Use when your human partner wants to set up, change, extend, or troubleshoot Evener itself, including its models, hub, scheduled jobs, sandbox, memory, skills, plugins, hooks, MCP servers, or other agents running in it.
user-invocable: false
---
# Operating Evener

Your human partner describes the outcome; you handle the file formats, defaults, and checks.

Load the reference for the topic before you change anything: `use_skill(skill_name="operating-evener", doc="references/<name>.md")`.

| Topic | Document |
| --- | --- |
| Structured results, workflow decisions, or missing fields on stdout | `references/results.md` |
| Scheduled jobs | `references/schedules.md` |
| Running commands in the web app | `references/browser-commands.md` |
| Launch settings, and why one did not apply | `references/configuration.md` |
| Choosing, inspecting, or troubleshooting models and providers | `references/providers.md` |
| Editing `providers.toml`, or which credential is used | `references/provider-config.md` |
| Azure, Bedrock, Vertex, and Google | `references/cloud-providers.md` |
| Local models with Ollama | `references/ollama.md` |
| Browser preferences, shared shortcuts, or running the hub | `references/hub.md` |
| Adding or updating a remote machine | `references/remote-hosts.md` |
| Sandbox modes and refusals | `references/sandboxing.md` |
| Claude Code, Codex, and other external harnesses | `references/external-harnesses.md` |
| Asking for a decision or checking an answer | `references/questions.md` |
| Watching or controlling other sessions as a Manager | `references/managers.md` |
| Writing or fixing a skill or slash command | `references/skills.md` |
| Installing, building, or troubleshooting a plugin or delegate role | `references/plugins.md` |
| Writing or debugging a hook | `references/hooks.md` |
| Hook input fields, output, and exit codes | `references/hook-events.md` |
| Adding, signing in to, or troubleshooting an MCP server | `references/mcp.md` |
| Memory storage and settings | `references/memory.md` |
| Worktrees that are locked, kept, or ready to retire | `references/worktrees.md` |
| HTML previews that will not publish or run | `references/html-previews.md` |
| Inspecting a saved session or recovering a transcript | `references/troubleshooting.md` |

- Check which browser, hub, or session host owns the setting. For project changes, confirm the working directory on that host.
- Read the current file and keep every setting your partner did not ask to change.
- Settle what only your partner knows, such as the project, the time zone, or the account to use.
- Access is your partner's decision: sandbox and network limits, hub exposure, pairing, and trusting a repository or plugin. Explain the effect and let them choose.
- Your partner enters secrets in Settings or their own secret manager, so they stay out of the conversation.
- Run the reference's check after each change and report what it says.
- Finish with what changed, when it takes effect, and how to undo it, in plain words.
