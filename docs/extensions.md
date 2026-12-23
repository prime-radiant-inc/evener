# Choose an extension

Use this page to pick how to add your own instructions, automation or tools to Evener. Find the row that matches your job, then follow its link to a working example.

| You want to… | Use | Start here |
| --- | --- | --- |
| Have the agent follow your checklist or instructions | Skill | [Create and use a skill](skills.md#create-and-use-a-skill) |
| Type a short command that fills in a prompt, with arguments | Command | [Create a command](skills.md#create-a-command-with-arguments) |
| Run your own code every time a session starts or a tool runs, or block a tool call | Hook | [Add a startup hook](hooks.md#add-and-verify-a-startup-hook) |
| Give the agent new tools backed by a program or service | MCP server | [Connect a local server](mcp.md#connect-a-local-server) |
| Share skills, commands, hooks, roles or MCP servers as one package | Plugin | [Load a local plugin](plugins.md#load-a-local-plugin) |
| Give a delegate a specialist prompt and its own tool list | Plugin agent role | [Add a delegate role](plugins.md#add-a-delegate-role) |
| Run another coding agent (Claude Code, Codex, Gemini) inside Evener | External harness (ACP) | [External harnesses](external-harnesses.md) |

## If you're still unsure

- Start with a skill. It is one Markdown file, and the agent can pick it up on its own when the task fits.
- Pick a command when you want to decide when it runs and pass it arguments.
- Pick a hook when the step has to happen whether or not the model chooses it. A skill is advice the model can ignore.
- Pick an MCP server when the model needs to do something it has no tool for.
- Add a plugin when you want to install the same set on another machine or give it to someone else. Hooks and agent roles only come in plugins.

Evener ships with [bundled skills](skills.md#bundled-skills) and two [bundled plugins](plugins.md#bundled-plugins) that are off until you enable them.

An external harness runs under its own runtime. It does not load Evener skills, hooks or plugins, though you can opt it into Evener MCP tools and child delegation.

## Know what you are trusting

Review an extension's code, configuration and requested credentials before you enable it.

- Skills and project commands add untrusted text to the model's context. Their wording cannot enforce permissions.
- Plugin commands can run shell commands and read files. Command hooks run processes.
- MCP `stdio` servers run on the session host. `http` and `sse` servers run wherever their endpoint is, receive your tool arguments and enforce their own permissions. See [OAuth sign-in](mcp.md#oauth-sign-in) for where sign-in tokens are kept.
- External harnesses run outside Evener's sandbox, under the other agent's permission model. Opting one into Evener MCP tools or child delegation gives that runtime those capabilities.

Your sandbox and tool policy still apply to local execution in native Evener sessions. Installing an extension does not let it bypass them. Read [sandboxing](sandboxing.md) before you give a server or plugin access to private data.

## Manage extensions in the web app

Open **Settings → Extensions** for the host you want:

- **Plugins**: browse marketplaces, install, enable, upgrade and remove plugins, and edit plugin directories. See [Manage plugins in Settings](plugins.md#manage-plugins-in-settings).
- **Skill directories**: see where skills are discovered and add directories. See [Skills](skills.md#skills).
- **MCP servers**: check servers, sign in and out, and add config files or inline servers. See [Sign in and sign out](mcp.md#sign-in-and-sign-out).

Files you want to use must already be on the host; the browser does not upload them. Start a new session after changing extensions. Removing one does not retract instructions already in a conversation or undo what it did.
