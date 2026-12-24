# Choose an extension

This page helps you pick how to teach Evener your procedures, run your own code, or give it new tools.

| You want to… | Use | Start here |
| --- | --- | --- |
| Have the agent follow your checklist or instructions | Skill | [Create a skill](skills.md#create-and-use-a-skill) |
| Type a short command that fills in a prompt, with arguments | Command | [Create a command](skills.md#create-a-command-with-arguments) |
| Run code every time something happens, or block a tool call | Hook | [Hooks](hooks.md#add-and-verify-a-startup-hook) |
| Give the agent tools backed by a program or service | MCP server | [Connect a server](mcp.md#connect-a-local-server) |
| Install or share a set of these | Plugin | [Plugins](plugins.md#load-a-local-plugin) |
| Give a delegate its own specialist prompt and tools | Plugin agent role | [Add a delegate role](plugins.md#add-a-delegate-role) |
| Run Claude Code, Codex or Gemini inside Evener | External harness | [External harnesses](external-harnesses.md) |

If you're unsure, start with a skill. It's one Markdown file, and the agent picks it up when the task fits. A skill is advice the model can ignore, so use a hook when a step has to happen every time. Hooks and agent roles only come in plugins.

You can ask Evener to write these for you:

> Turn the release steps we just did into a project skill called release-check.

Evener also ships with [built-in skills](skills.md#bundled-skills) and two [bundled plugins](plugins.md#bundled-plugins) that are off until you enable them.

## Know what you're trusting

Read an extension's files before you enable it.

- **Plugins, hooks and MCP servers run code.** Installing a plugin means trusting its author.
- **A repository can bring its own.** MCP servers in its `.evener/mcp.json` wait for [your approval](mcp.md#approve-a-projects-servers), then run on your machine. Its skills and commands go into the model's context.
- **Remote MCP servers get what the agent sends them.** Your sandbox doesn't limit what they do with it.
- **External harnesses run outside Evener's sandbox** and don't load your skills, hooks or plugins.

Your [sandbox](sandboxing.md) and tool settings still apply to extension code Evener runs on your machine.

## Manage them in the web app

Under **Settings → Extensions**, choose **Plugins**, **Skill directories** or **MCP servers**, and the host. Files must already be there. Start a new session after a change. Removing an extension doesn't remove instructions already in a conversation or undo what it did.
