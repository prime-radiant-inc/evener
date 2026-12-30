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
| Run Claude Code, Codex or Pi inside Evener | External harness | [External harnesses](external-harnesses.md) |

Start with a skill if you need only instructions. A skill can be
a single Markdown file. The model can ignore advice. To check a
tool call before it runs, use a hook. Hooks and delegate roles can
travel together in a plugin.

Try asking Evener to make one.

> Turn the release steps we just did into a project skill called release-check.

Evener also ships with [built-in skills](skills.md#bundled-skills) and two [bundled plugins](plugins.md#bundled-plugins) that are off until you enable them.

## Know what you're trusting

Read an extension's files before you enable it.

- **Plugins can run code.** A startup hook can run before you ask
  the agent to do anything. Check commands, hooks, and servers even
  if all you want is a skill.
- **Projects can supply instructions and tools.** Review skills and
  commands. Evener waits for [your approval](mcp.md#approve-a-projects-servers)
  before using a project's `.evener/mcp.json`. Check what it points to.
- **Remote MCP servers receive what the agent sends them.** Your
  [sandbox](sandboxing.md) cannot limit what they do with it.
- **External harnesses run outside Evener's sandbox.** A harness in
  [Full mode](external-harnesses.md#give-a-harness-eveners-tools-or-child-agents)
  can use Evener tools, including plugin skills. Check for hooks too.

## Manage them in the web app

Under **Settings → Extensions**, choose **Plugins**, **Skill directories**,
or **MCP servers**. Check the host. Local files must exist on the machine
that will run the session. Start a new session after a change. Removing an
extension leaves earlier instructions in the conversation and cannot
undo actions it took.

## Choose plugins for one session

Suppose you usually use a review plugin, but want to try a different
one on a single change. You can switch them for this session without
changing either installation.

1. In **New session**, choose the host, working directory, and Evener
   as the harness. Open **Plugins**. In the iPhone app, set the working
   directory first, then open **Options → Plugins**.
2. Check the source and contents. In the browser, expand any preview
   diagnostics. In the iPhone app, open **Plugin contents** for each
   plugin. If you can't tell which copy will run, check the files on
   the host before you start.
3. Turn off the usual plugin and turn on the one you want. A switch
   covers the whole plugin, including its hooks and servers. You can
   choose an installed plugin even when **Enabled by default** is off.
4. In a mobile browser, choose **Done** to apply the selection or
   **Cancel** to discard your edits. In the iPhone app, the switches
   change the draft directly. **Use project defaults** restores the
   default selection.

Leave the switches alone to use the defaults. Changing one gives
Evener a list of names. In the browser, **All** selects every plugin
in the preview, including ones off by default. **None** leaves out
even plugins supplied by directory. You can still use separate
skills, commands, and MCP servers.

Check the list again after changing the host or folder. If inspection
fails, retry. If a selected plugin disappears, restore it or remove
its name from the selection before starting. A name can refer to a
different copy by the time you start. The first working copy wins,
starting with explicit directories, then installed plugins enabled
by default, then other installations.

### From a terminal

Give `--plugin-dir` an absolute path. Evener can save a relative path
as you typed it. If you resume from another directory, you could load
a different plugin. Use `--enabled-plugins` to
choose exactly which names to load. For the [local example](plugins.md#load-a-local-plugin),
run these from the example checkout with your own `provider/model`.
The first command lists the default selection. The second runs a session,
including the example's startup hook, and can incur provider charges.
It requires a working [read-only sandbox](sandboxing.md).

```bash
evener plugin list --effective --plugin-dir "$PWD/docs/examples/extensions/hello-plugin"
evener --model provider/model --sandbox read-only --plugin-dir "$PWD/docs/examples/extensions/hello-plugin" --enabled-plugins=hello-plugin "/hello-plugin:hello world"
```

For several plugins, separate names with commas. To start without
plugins, pass `--enabled-plugins=` by itself as the only selection.
A regular resume reuses the saved folders, so keep those files
available. To select again with previous context, start a new session
with `--resume-with SESSION_ID`.
