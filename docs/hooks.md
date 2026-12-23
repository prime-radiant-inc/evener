# Hooks

Use a hook when something has to happen every time, such as adding context when a session starts, or checking a command before it runs. A hook is your code, run by Evener at that point.

Hooks come in [plugins](plugins.md). They run on the session's machine, under its [sandbox](sandboxing.md) if one is on, without asking each time.

<a id="add-and-verify-a-startup-hook"></a>

## Set one up

Ask Evener, and say when it should run, what it should do and what it must never do:

> Write a hook in a plugin at ~/evener-hooks that blocks any shell command containing "git push". Show me the files before I enable it.

Read the files. The script runs with your access. Then add the folder under **Settings → Extensions → Plugins → Directories** and start a new session. On the command line, use `--plugin-dir ~/evener-hooks`.

A hook on a shell command is a check on what the agent asks for, and a determined command can get around pattern matching. For a limit that has to hold, use a sandbox.

## Check that it runs

Try the thing it should react to, in a harmless way. `[hook]` lines appear on the command line when hooks run. A blocked call shows your reason as its error.

If nothing happens, read the startup warnings, or ask Evener:

> My hook in ~/evener-hooks didn't block the push. Find out why.

A common cause is a matcher that names Evener's `shell` tool. Hooks see it as `Bash`.

## Turn it off

Disable or remove the plugin, or take its folder out of **Directories**, then start a new session. A session that's already running keeps its hooks, so end it before you delete the files.

## Hooks from other people

A plugin's hooks run as soon as you load it. Read them first. Hooks written for Claude Code mostly work, with some events and behaviours missing. Keep secrets out of what a hook prints, because warnings can show it.

<a id="how-evener-discovers-your-hooks"></a><a id="which-events-evener-fires"></a><a id="claude-compatibility-caveats"></a><a id="the-1-mistake-shell--bash"></a><a id="matchers"></a><a id="go-re2-not-javascript-regex"></a><a id="the-command-handler"></a><a id="command-environment-variables"></a><a id="the-prompt-handler-evener-native-sugar"></a><a id="the-input-your-hook-receives"></a><a id="what-your-hook-returns"></a><a id="misconfiguration-warnings-loud-not-silent"></a>

Writing one yourself? See the [hook reference](../internal/bundled/skills/operating-evener/references/hooks.md) and [hook input and output](../internal/bundled/skills/operating-evener/references/hook-events.md).
