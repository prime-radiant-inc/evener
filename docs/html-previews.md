# HTML previews

An agent can build a small interactive page, such as a diagram, calculator or UI prototype, and run it inside the web conversation so you can click through it.

## Ask for one

```text
Build an interactive HTML preview of this state machine that I can click through.
```

The preview appears in the conversation. To keep it next to the chat, use **open** on its header. That tab stays on that version; newer ones don't replace it.

Each version is saved, so later edits don't change earlier previews. Archiving a session keeps them. Deleting it releases them.

## If you don't get a preview

- Previews need an interactive session in a project. Delegates, unattended command-line runs and sessions with a custom `--state-dir` can't publish them.
- If you see HTML source instead of the app, your browser can't enforce the network block previews rely on. The viewer says why.
- The iPhone app doesn't run previews.

## What a preview can do

A preview runs its own scripts in an isolated frame. It has no cookies, no access to the hub page and no channel back to the session, and it's blocked from loading or sending anything over the network.

That stops ordinary traffic from the page's scripts. It isn't a substitute for real network isolation if you don't trust the HTML. See [security](security.md).

For the file rules and failure reasons, see the [HTML preview reference](../internal/bundled/skills/operating-evener/references/html-previews.md).
