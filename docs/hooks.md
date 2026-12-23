# Hooks

Use a hook to run your own code at a point in a session: add context at startup, check or block a tool call, or react when the agent stops. Hooks ship in [plugins](plugins.md), run on the session host under its sandbox policy and grant no extra permissions.

Every field and edge case is in the [hooks reference](hooks-reference.md).

## Add and verify a startup hook

You need Evener with a [working provider](getting-started.md), `bash` on the session host, and the [example checkout](getting-started.md#optional-disposable-exercise). From the `evener-docs` directory, replacing `provider/model` with a model you have:

```bash
evener --model provider/model --sandbox read-only --plugin-dir ./docs/examples/extensions/hello-plugin "Reply briefly."
```

On stderr you should see a `[hook] SessionStart startup` line and a warning that says `hello-plugin startup hook ran`. The warning shows the hook ran. The command makes a real provider call and may incur charges. The read-only sandbox blocks writes to the checkout, but reads outside it are still possible.

To write your own, make a directory with these two files and pass it to `--plugin-dir`.

`.claude-plugin/plugin.json`:

```json
{"name":"hello-plugin"}
```

`hooks/hooks.json`:

```json
{
  "hooks": {
    "SessionStart": [{
      "matcher": "startup",
      "hooks": [{
        "type": "command",
        "command": "printf",
        "args": ["%s\n", "{\"systemMessage\":\"hello-plugin startup hook ran\"}"]
      }]
    }]
  }
}
```

Start a new session after you change a hook. To stop using it, leave off `--plugin-dir` or disable the installed plugin. End running sessions before deleting files their hooks may still use. Deleting a declaration does not stop a hook that is already running.

If nothing appears, read the startup warnings, check that the manifest loaded and check the matcher. For tool hooks, [match `Bash`, not `shell`](hooks-reference.md#the-1-mistake-shell--bash).

## Check or block a tool call

Change the event to `PreToolUse` and the matcher to `Bash|Edit`. Your program gets the call as JSON on stdin. To deny it, print this and exit 0:

```json
{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"Explain why"}}
```

Writing the reason to stderr and exiting 2 does the same. `PostToolUse` can only observe: the tool has already run. Parse stdin as JSON and never paste tool input into shell code.

Hooks cannot bypass policy. No rewrite or decision gets past the effective tool policy, a delegate's capability limits, provider and model feature policy, or session cancellation. Rewritten input is still validated and checked.

## Hook reference

The [hooks reference](hooks-reference.md) has every rule:

- <a id="how-evener-discovers-your-hooks"></a>[How Evener discovers your hooks](hooks-reference.md#how-evener-discovers-your-hooks)
- <a id="file-shape"></a>[File shape](hooks-reference.md#file-shape)
- <a id="which-events-evener-fires"></a>[Which events Evener fires](hooks-reference.md#which-events-evener-fires)
- <a id="claude-compatibility-caveats"></a>[Claude-compatibility caveats](hooks-reference.md#claude-compatibility-caveats)
- <a id="when-pretooluse-runs-input-rewriting"></a>[When `PreToolUse` runs (input rewriting)](hooks-reference.md#when-pretooluse-runs-input-rewriting)
- <a id="the-1-mistake-shell--bash"></a>[The #1 mistake: `shell` → `Bash`](hooks-reference.md#the-1-mistake-shell--bash)
- <a id="matchers"></a>[Matchers](hooks-reference.md#matchers)
- <a id="matcher-targets-by-event"></a>[Matcher targets by event](hooks-reference.md#matcher-targets-by-event)
- <a id="go-re2-not-javascript-regex"></a>[Go RE2, not JavaScript regex](hooks-reference.md#go-re2-not-javascript-regex)
- <a id="handlers"></a>[Handlers](hooks-reference.md#handlers)
- <a id="common-handler-fields"></a>[Common handler fields](hooks-reference.md#common-handler-fields)
- <a id="the-command-handler"></a>[The `command` handler](hooks-reference.md#the-command-handler)
- <a id="shell-form-vs-exec-form"></a>[Shell form vs. exec form](hooks-reference.md#shell-form-vs-exec-form)
- <a id="selecting-the-shell"></a>[Selecting the shell](hooks-reference.md#selecting-the-shell)
- <a id="command-environment-variables"></a>[Command environment variables](hooks-reference.md#command-environment-variables)
- <a id="the-prompt-handler-evener-native-sugar"></a>[The `prompt` handler (Evener-native sugar)](hooks-reference.md#the-prompt-handler-evener-native-sugar)
- <a id="the-input-your-hook-receives"></a>[The input your hook receives](hooks-reference.md#the-input-your-hook-receives)
- <a id="what-your-hook-returns"></a>[What your hook returns](hooks-reference.md#what-your-hook-returns)
- <a id="failed-sessionstart-hooks"></a>[Failed `SessionStart` hooks](hooks-reference.md#failed-sessionstart-hooks)
- <a id="exit-codes-per-event"></a>[Exit codes per event](hooks-reference.md#exit-codes-per-event)
- <a id="misconfiguration-warnings-loud-not-silent"></a>[Misconfiguration warnings (loud, not silent)](hooks-reference.md#misconfiguration-warnings-loud-not-silent)
