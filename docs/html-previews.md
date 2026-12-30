# HTML previews

An agent can build a small interactive page, such as a diagram, calculator or UI prototype, and run it inside the web conversation so you can click through it.

## Ask for one

```text
Build an interactive HTML preview of this state machine that I can click through.
```

The preview runs automatically when it loads in the web conversation, including when you revisit it. To keep it next to the chat, use **open** on its header. That tab stays on that version; newer ones don't replace it.

Each version is saved, so later edits don't change earlier previews. Archiving a session keeps them. Deleting it releases them.

## If you don't get a preview

- Previews need an interactive session in a project. Delegates, unattended command-line runs and sessions with a custom `--state-dir` can't publish them.
- A direct link to the saved source shows plain text. Open the conversation to use the preview.
- The iPhone app doesn't run previews.

## What a preview can do

A preview runs its own scripts in an isolated frame. It can't read the conversation or the hub's cookies. The browser blocks ordinary web requests and external resources.

Keep secrets out of previews and anything you type into them. Some browsers still allow connections such as WebRTC, which a script could use to send that data elsewhere. If you need to guarantee a preview stays offline, use independent network isolation. See [security](security.md).

For the file rules and failure reasons, see the [HTML preview reference](../internal/bundled/skills/operating-evener/references/html-previews.md).
