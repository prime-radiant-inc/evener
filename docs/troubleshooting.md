# Troubleshooting

Find what you're seeing, then apply the fix. If a session still works, you can also ask Evener to look into it.

Before you retry something that failed, check what already happened. A dropped connection doesn't mean the command, the model request or the install did nothing.

## First checks

Run these on the machine that runs the session, as the same user as the hub. They send nothing to a model.

```sh
evener --version
curl -fsS http://127.0.0.1:9180/api/health
EVENER_OFFLINE=1 evener providers list
```

A health reply only means the hub is running. `providers list` shows what's configured, not whether it works.

## Browser and hub

| What you see | Fix |
| --- | --- |
| Can't connect | Check that the hub is running, then your SSH tunnel or VPN and the address. |
| Unauthorized | This is the hub's own sign-in, so provider keys won't help. Run `evener hub login-url` on the hub's machine and open the link. Each link signs in one browser and lasts ten minutes. |
| Another hub is running | Use it, or stop it through whatever started it. Don't delete `hub.lock`. |
| Every page is a 503 | The hub was built from source without the web app. Build with `make build`. |
| Sessions die when the service restarts | Set `KillMode=process`. See [Keep it running](evener-hub.md#keep-it-running). |
| A session's process stopped after being idle | Expected. Send a message to resume it. |
| The interface disconnected | Reconnect to the same session before starting another, and check what it did. |
| Lost browser or phone | [Sign it out](evener-hub.md#cut-off-a-lost-browser-phone-or-other-device). |
| Leaked token | [Replace the token](evener-hub.md#replace-a-leaked-token). |

### A transcript won't load

After a disconnect, reconnect to the same session. If you still see
**Loading transcript** or a message such as “thread history failed at
entry 0”, check the saved file on the session's host. A failed read
doesn't mean the conversation is empty. **Repairing session history**
means the index is rebuilding. Give it time to finish.

Use the service's state settings on that host. Doctor searches its own
environment and ignores the hub's `state_glob`. If the service uses a
different state location, add `--state-dir DIR` to each command.
Set `DIR` to the project directory containing `sessions/`. A missing
result in your shell's default location can mean you searched the
wrong directory.

```sh
evener doctor sessions --json
```

Check `sessions` and `unreadable` for the `transcript_ref`. Missing
metadata can leave a session out of both arrays. Set `session` to
the [selector](cli.md#doctor-session-selectors) for your layout.

- Under `evener/projects/`, use `proj:PROJECT_ID:SESSION_ID` when you
  know the project. Otherwise use the session ID.
- In a standalone directory with its own `sessions/`, use the returned
  `local:SESSION_ID` or the bare ID. Keep `--state-dir DIR` on each command.

Run `evener doctor locate "$session"` and check the transcript path.
The listed project and the one holding the transcript can differ
for the same ID. Once you confirm the path, run
`evener doctor transcript "$session" --format outline`. If Doctor reports
`unsupported transcript format`, keep the original files. Evener
reads version 2. An operator can
[check for version 1 and convert a private copy](../cmd/evener-transcript-v2-upgrade/README.md).
If the file is missing, follow [A transcript is gone](#a-transcript-is-gone).

## Providers and models

| What you see | Fix |
| --- | --- |
| A provider is missing | Connect it on the machine that runs the session, not just your laptop. Cloud providers also need their region or resource variables. See [Connect a model](connecting-a-provider.md). |
| 401 or 403 | Check which sign-in is in use. `openai` takes an API key and `openai-codex` a subscription sign-in. For subscriptions, run `evener openai login` or `evener github-copilot login`. For MCP servers, `evener mcp login`. A custom endpoint doesn't get the vendor's key variables. |
| Saved key, but the check failed | The key is still saved. Fix the endpoint or account access and check again. |
| Waiting for quota | The session continues at the reset time by itself. Switch models or send a message to try now, or **Stop** to give up. |
| Rate limit or quota error | Wait, or raise the limit on your account. Retrying won't help an exhausted quota. |
| Context length error | In a native session, send `/compact` without attachments or chips, shorten the message, or correct the model's context window. |
| Timed out or stream stopped | By default Evener gives up after ten minutes of silence. Check files and the transcript before sending the task again. |
| Unknown model or unknown instance on resume | Restore the provider the session was saved with, or start a new session. Codex only accepts models it knows. |
| Ollama connection refused | See [Ollama troubleshooting](ollama.md#troubleshooting). |

To test a provider for real, `evener providers list --check` asks for its model list. `evener providers probe INSTANCE` can send small requests that cost money, and `--write` also changes your settings.

## A message is waiting or came back

Return to the same session on the device and browser profile that
sent the message. Check the conversation and any work the agent
may have started. Keep local drafts and original attachments until
you know what arrived. Clearing site data can destroy the only copy.

| In the browser | What to do |
| --- | --- |
| **Waiting to send** | Reconnect. If **Edit message** or **Remove from queue** is available, you can use it while offline for a message still on this device. |
| **Canceled by Stop** | Choose **Retry** to put the message at the end of the line. You can also edit or remove a local message. |
| **Delivery uncertain** | Wait for the session to catch up. If needed, use **Retry** when available. Changing the message or typing a new copy can run the work twice. Removing it locally cannot recall a send. |
| A refused message returns | First check whether a previous attempt already started the work. Editing and sending the returned text can repeat it. If you're writing something else, look for the refused message below the conversation. **Edit message** adds its text after your draft. Check the combined request before sending. |
| **Destination deleted** | Use **Copy** to save the words. Keep the original files separately. |

On iPhone, look above the message box for a waiting card. **Discard**
may be its only button. **More** appears when the card has several
actions. If Edit warns the message may still be queued, check the
queue and conversation before sending the draft.
See [how to steer or stop work](daily-work.md#send-steer-or-stop).

## Settings and files

| What you see | Fix |
| --- | --- |
| A setting has no effect | Another layer wins ([Configuration](configuration.md)), or the running process is old. Variables you export later don't reach it. Restart the hub and start a new session. |
| A project's launch settings are ignored | Trust the repository and review the file, then fix any errors Evener reports. |
| A provider file won't load | Fix the line named in the error. Don't delete the file. The hub keeps the last good settings until you do. |
| An old config layout is refused | Run `evener migrate --dry-run --verbose`, [back up](evener-hub.md#back-up), then `evener migrate`. |
| "Host operation store" refused or quarantined | If the log mentions permissions, run `chmod 600` on the named file and restart the hub. A quarantine notice in **Settings → Hub** names the file set aside. |

## Sessions and tools

| What you see | Fix |
| --- | --- |
| No sandbox backend, or bubblewrap not usable | [Set up bubblewrap](sandboxing.md#set-up-bubblewrap-on-linux) 0.9.0 or later. Ubuntu 24.04 needs an extra step. **Full access** removes every limit, so don't use it as a workaround. |
| The sandbox denied a command | Use an allowed path, or start a new session with a different setting. A running session can't be loosened. |
| An external harness won't start | Run `evener doctor harnesses`, or open **Settings → Agent setup → External harnesses**, and fix what it names. See [External harnesses](external-harnesses.md#diagnose-launch-failures). |
| A remote host won't connect | See [When a host won't connect](evener-hub-remote-operations.md#when-a-host-wont-connect). |
| A scheduled job didn't run | See [Scheduled jobs](schedules.md). |

## Inspect a saved session

Choose a [session selector](cli.md#doctor-session-selectors).
For a known project under `evener/projects/`, set `session` to
`proj:PROJECT_ID:SESSION_ID`. For a standalone directory containing
`sessions/`, set it to `local:SESSION_ID` or the bare ID. Add the same
`--state-dir DIR` to every command, including the checks below.

Confirm the transcript and log paths with
`evener doctor locate "$session"` before reading. Even a single
row in `evener doctor sessions --json` can refer to metadata in another
project. These commands leave saved state unchanged.

```sh
evener doctor transcript "${session:?}" --format outline
evener doctor apilog "${session:?}" --errors
```

Check the output for private information before sharing it.

### Check a missing reply

[Set `session` and check the path with `locate`](#inspect-a-saved-session).

Run `evener doctor mutations "$session" --json`. Find the receipt in `journal`.
If Evener rejected the request, read the rejection message.

- For the first message in a local `thread/start`, match the returned
  `result.turn.id` to `stable_turn_id` when available. Check only entries
  whose `method` is `turn/start`. A Stop can mention the same turn.
  The hub assigns the first input its own mutation ID.
- For a direct turn request, match `params.clientMutationId` to
  `client_mutation_id`. If you have a browser outbox record, use
  `payload.clientMutationId` when nonempty. Otherwise use the row's
  `clientMutationId`. Retrying an unchanged message can give it a new
  row while keeping the original request ID.

Look for the same `client_mutation_id` in `input_queue` for messages
waiting their turn and in `pending_executions` for unfinished work.
After **Stop**, `queue_held` means the queue is paused. If `steering_held`
is true, pending steering waits for you to resume it.

Doctor reads the session's mutation journal. Older requests to an
external ACP harness can have receipts only in `acp.json`. If you have
the original client mutation ID, an AppWire client can ask the hub for
`evener/mutation/status` to check both stores.

A missing receipt leaves the outcome open. The request may never have arrived,
the daemon may have failed before saving it, or an older version may have
discarded the record. Check the conversation, files, and any external service
before you send the request again.

### Check provider attempts

[Set `session` and verify the API log path with `locate`](#inspect-a-saved-session).

Evener leaves API logging off by default. An empty or missing log tells you
nothing about how many requests reached the provider. If you need a new
recording, review what the task will send first. Logs may contain private
request and response bodies, including in separate delegate files. In **New session**,
open **Advanced**, choose the Evener harness, and set **Log API
requests** to **On**. The form can remember your choice. Reopen it
for that directory and select **Off** before the next launch.
For a CLI run, use `--api-log on`.
Repeating a request can incur charges.

Run `evener doctor apilog "$session" --summary` for totals. Use `--errors` to
inspect failed attempts and `--health` to see retries and unsettled groups.
Several attempts can belong to one model call. An interrupted stream can
leave the provider's outcome unknown. Use `--validate` to check the file
itself. It reports an incomplete last line separately from corrupt records.

## Check that a backup restores

This proves a backup holds readable history. It doesn't prove a session can resume, and it says nothing about your repositories.

You need the same Evener version and `diff`. Set `backup_bucket` to one project folder *inside the backup* (the folder under `projects/` that contains `sessions/`), never the live one. Set `session` to an ID you know is in it.

```bash
(
  set -euo pipefail
  umask 077
  rehearsal=$(mktemp -d "${TMPDIR:-/tmp}/evener-history-check.XXXXXX")
  printf 'Private rehearsal directory: %s\n' "$rehearsal"
  mkdir "$rehearsal/state"
  cp -pR "$backup_bucket/." "$rehearsal/state/"
  diff -qr "$backup_bucket" "$rehearsal/state"
  evener doctor sessions --state-dir "$rehearsal/state" --json
  evener doctor transcript "$session" --state-dir "$rehearsal/state" --format outline
  evener doctor transcript "$session" --state-dir "$rehearsal/state" --range last:10
  diff -qr "$backup_bucket" "$rehearsal/state"
)
```

It passes if your session is listed with nothing unreadable, the transcript shows the work you expect, and the command ends without error. If it fails, don't start an agent on the copy to force it. Delete the rehearsal folder afterward; it holds your transcripts. Never copy it over your live data.

<a id="reconstruct-a-lost-transcript"></a>

## A transcript is gone

Keep the session stopped. Resuming with only the metadata can create
an empty transcript. First [check your backup](#check-that-a-backup-restores).
Preserve any surviving files before you restore anything.

If you have no usable backup, you may still be able to read a copy.
You need an AgentsView `sessions.db` archive of the conversation and
the original root session's `.meta.json`. The hub's `index.db` won't
work. Evener refuses forked or delegated histories.

Follow the [reconstruction guide](../cmd/evener-doctor/RECONSTRUCTION.md)
to run `evener doctor reconstruct` on private copies. It writes a new
folder. Check `report.json` for missing tool outputs and compare the
archive's end time with the last work you remember. The archive may
end early. A readable transcript gives you no assurance that it's
safe to resume the session. Check the actual files and any external
changes before repeating work. Keep the copy offline. Restarting
the hub can run work that a crashed session already accepted.

## Report a problem

Include your Evener version, OS, model, what you did, what you expected, the exact error, and whether retrying could repeat a change. Add a short excerpt you've read through. Never send keys, sign-in links, cookies or a dump of your environment.
