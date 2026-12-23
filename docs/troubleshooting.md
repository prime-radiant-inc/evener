# Troubleshooting

Find what you're seeing below, run the check, and apply the fix. Use this page when Evener won't connect, a provider call fails, a setting is ignored, or a session won't do what you expect.

Keep the session and workspace as they are before you retry. A failed connection does not prove that the last command, provider request or remote deployment did nothing. Check the recorded outcome before repeating anything that writes files, spends money or changes a remote host.

## First checks

Run these on the host that owns the session, as the same user and with the same environment as the hub. They send no model request.

```sh
evener --version
EVENER_OFFLINE=1 evener providers list
EVENER_OFFLINE=1 evener models inspect openai/gpt-5.6
curl -fsS http://127.0.0.1:9180/api/health
```

Use your own model reference for `models inspect`.

- A healthy `/api/health` means a hub is answering. It says nothing about model credentials or whether a task succeeded.
- `providers list` shows configured instances and their sources. It does not test that they can generate.
- `models inspect` explains how a model reference resolves and needs no hosted key.

`EVENER_OFFLINE=1` only stops the catalog refresh; it is not a network sandbox. Credential command expressions in your configuration may run while these commands resolve. They mask credentials, but check custom URLs and diagnostics before you share the output.

## The browser can't connect or says unauthorized

**Check:** the health command above, then the tunnel or VPN, the listener address and which host you selected.

**Fix:** restore the connection, then open the private authorization URL for that hub. "Unauthorized" is about the hub's own token or cookie, so changing provider API keys won't help. Never paste the hub token into a report.

## You lost a paired phone or a hub token leaked

**Check:** which hub service owns the token, and its effective `hub_state_root`.

**Fix:** follow [shared-token rotation](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device). It affects every client that shares the token.

## The hub says another hub is running

**Check:** the existing supervisor and listener for the same state root.

**Fix:** use the running hub, or stop that exact process through its supervisor. Do not delete `hub.lock`.

## A session won't start with a sandbox on Linux

The message says no sandbox backend is available, or that bubblewrap is not usable.

**Check:** `bwrap --unshare-user --unshare-pid --ro-bind / / --proc /proc --dev /dev --argv0 true -- true && echo works` on the host that runs the session.

**Fix:** [set up bubblewrap](sandboxing.md#set-up-bubblewrap-on-linux). You need version 0.9.0 or later, and Ubuntu 24.04 needs an extra step after installing it. Choosing **Full access** starts the session with no limits at all, so don't use it as a workaround.

## A provider is missing

**Check:** `evener providers list`, the credential source, and any required region or resource variables.

**Fix:** connect the provider on the host that runs the session. Connecting it on your laptop does nothing for a remote host. See [Connecting a provider](connecting-a-provider.md).

## Authentication fails with 401 or 403

**Check:** which instance is active and where its credential comes from. `openai` uses an API key; `openai-codex` uses OAuth. A subscription login is not a platform API key. If you point an endpoint at a different destination, Evener stops inheriting the vendor's key variables so the secret isn't sent to a gateway.

**Fix:** check or restart the sign-in that matches your provider:

| Sign-in | Commands |
| --- | --- |
| OpenAI Codex | `evener openai status`, `evener openai login` |
| GitHub Copilot subscription | `evener github-copilot status`, `evener github-copilot login` |
| MCP server OAuth | `evener mcp status`, `evener mcp login`, `evener mcp logout` |

## Saving a key worked but the check failed

The credential may already be stored, and cancelling does not undo the save. Correct the endpoint or the account access, then check again. A passing model-list check does not prove you have quota or permission to generate with a particular model.

## Rate limit or quota errors

A temporary rate limit can be retried as the provider's guidance says. An exhausted quota or usage limit needs action on your account, or waiting for the reset. Repeated requests won't fix it.

If the provider names a reset time and the session is persistent, the session waits inside its current turn and continues at that time. While it waits it makes no requests, its status says it is waiting for quota and when it resumes, and background updates and an active goal stay pending. You can:

- switch models, which resumes at once on the new model;
- send a message, which tries the provider once more;
- use **Stop** to end the wait.

One-shot CLI runs, and quota errors with no reset time, fail at once.

Other errors in this family: a context-length error needs less input, compaction or a correctly declared context window. An unsupported request field needs a provider or model configuration change.

## A turn timed out or the stream stopped

The default idle timeout is ten minutes with no response bytes. It is not a limit on the whole request, and a heartbeat resets it.

After a timeout or interrupted stream, you don't know what the provider did. Check the transcript and the files before you send the task again. Change `provider_idle_timeout` only if your endpoint's behavior calls for it.

## Testing a provider with live requests

These contact the provider and may cost money. Don't start with them on a production setup that holds secrets.

- `evener providers list --check` tests reachability.
- `evener providers probe INSTANCE` can send small generation requests.
- `evener providers probe INSTANCE --write` also changes your provider configuration.
- `evener providers add` probes by default. Use `--no-probe` to write configuration without a live request.

## A setting did not take effect

**Check:** the selected host, the working directory, where the launch value came from, and any explicit default. See [Configuration](configuration.md) for which layer wins. Launch settings, provider settings and credentials each have their own precedence.

**Fix:** change the layer that wins. A running process doesn't pick up later shell exports, and reloading the browser doesn't reload a session. Restart the hub with the environment you want in its supervisor, then start a new session.

If a repository's launch file is ignored, check that you trust the repository and read the resolver's diagnostics. Review the changed content, approve it if you mean to, and fix invalid paths.

To see whether `EVENER_PROVIDERS_CONFIG` is set, check that one variable rather than printing your whole environment. Unset uses the default file, a path uses that file, and an empty value turns the user layer off.

## A provider file will not load

**Check:** the TOML diagnostic, which names the file and key.

**Fix:** keep the file and correct the named field. The hub notices edits within about five seconds. If an edit is invalid it keeps the last valid configuration, shows the load error, and refuses writes that would overwrite your file. If the file is invalid when the hub starts, only the built-in (implicit) providers are available. Don't delete the file to clear the error.

For an old layout or old schema, preview the conversion first:

```sh
evener migrate --dry-run --verbose
```

Review the reported paths privately. Before you run `evener migrate`, stop anything writing to the files and [back up](security.md#storage-and-backups). The converter keeps your old provider file as `providers.toml.pre-registry`. Review its comments and any renamed instances. Migration does not repair saved sessions in general.

## A session won't resume

| Message | Fix |
| --- | --- |
| Unknown instance | Compare the instance name saved with the session against your current providers. Restore that instance, or deliberately start a new session. |
| Unknown model on Codex | Choose a supported model. Codex does not accept model IDs it doesn't know. |

## Ollama connection refused

**Check:** that the server is running on the host that runs the session, and that the URL and model are right.

**Fix:** see [Ollama troubleshooting](ollama.md#troubleshooting).

## The sandbox denied a command

**Check:** the sandbox startup line or the session's **About** tab, and the denied path. See [what is in force](sandboxing.md#check-what-is-in-force).

**Fix:** use an allowed path, or start a new session with a different sandbox setting. The setting can't be loosened inside a running session.

## A remote host will not attach

**Check:** SSH, the target platform, the build identity and the deployment policy.

**Fix:** follow [remote operations](evener-hub-remote-operations.md).

## The host operation store is refused or quarantined

**Check:** the hub startup log, which names the file and its mode, and the quarantine notice in **Settings → Hub**.

**Fix:** if the file has group or other permissions, run `chmod 600` on the named file and restart the hub. If the store is quarantined, inspect the file set aside, named in **Settings → Hub**. See [remote operations](evener-hub-remote-operations.md).

## An external harness will not start

**Check:**

```sh
evener doctor harnesses
evener harness check claude
```

Replace `claude` with your harness ID. **Settings → Agent setup → External harnesses** shows the same failures per harness.

**Fix:** correct the program, profile or environment it reports. Use **Copy diagnostics** if you need to share it. See [External harnesses](external-harnesses.md#diagnose-launch-failures).

## The interface disconnected

Reconnect to the same session before you create another. Compare the transcript, job status, file changes and any external service. A shell exit code tells you how that command ended, not whether the whole task succeeded. See [Daily work](daily-work.md) for reviewing results.

## Inspect a saved session

`evener doctor` reads what was saved to disk. Get a session ID or full ref from `sessions` and use it in place of `SESSION`:

```sh
evener doctor sessions --json
evener doctor locate SESSION
evener doctor transcript SESSION --format outline
evener doctor jobs SESSION
evener doctor apilog SESSION --summary
```

If an ID matches more than one project, use its `proj:PROJECT_ID:SESSION_ID` ref. `current` is not accepted. For a short window, use `evener doctor transcript SESSION --range last:10`. A live process may not have finished writing what you're reading. The output can contain private task content, so review it before sharing. See [session selectors](cli.md#doctor-session-selectors).

### A provider call failed, stalled or cost too much

`evener doctor apilog` reads the log of provider attempts, which the transcript does not contain:

```sh
evener doctor apilog SESSION --summary    # attempts, tokens, latency
evener doctor apilog SESSION --errors     # failed attempts by class
evener doctor apilog SESSION --empty      # responses that carried no content
evener doctor apilog SESSION --cache-spikes --threshold 50000
evener doctor apilog SESSION --health     # one-line verdict
evener doctor apilog SESSION --validate   # whole-history integrity scan
```

API request logging is off by default, so the log may be empty even for a failed session. Turn it on before you reproduce the problem: the hub's `api_log` setting for sessions the hub starts, or `--api-log on` for a one-shot run. It records full request and response bodies; see [Share diagnostics safely](security.md#share-diagnostics-safely).

If an attempt ended with no usable response, look for a quota, authentication or transport failure. An attempt record shows what Evener observed. It does not prove a generation happened, and after an interrupted stream the provider's side is unknown.

### Other read-only checks

| Command | Use it for |
| --- | --- |
| `evener doctor tree SESSION` | Parent, delegate and observer relationships. `--observers` includes observer edges; `--depth N` limits expansion. |
| `evener doctor watches SESSION` | Watch deliveries and where they came from. `--self-loops` shows only watches stopped for looping. |
| `evener doctor plugins` | Plugin store health. |
| `evener doctor schedules` | Scheduled jobs: next run, overdue or stuck runs, missing sessions, file errors. See [Scheduled jobs](schedules.md). |
| `evener doctor harnesses` | External harness launch readiness and latest failure. |

The [CLI reference](cli.md#doctor-subcommands) lists every subcommand and flag.

## Reconstruct a lost transcript

Use `evener doctor reconstruct` only when an external **AgentsView `sessions.db`** archive holds the missing conversation and the root session's metadata file still exists. The hub's `index.db` is not this archive. If you still have the original transcript, use a backup and the [history restore rehearsal](security.md#rehearse-history-restoration) instead.

You need the session ID, a consistent private copy of the AgentsView database, a copy of that root session's `.meta.json`, and an output directory that does not exist yet, under a private parent. Stop whatever writes the archive, or use SQLite's backup operation, before copying the database; copying the main file alone while it is live can lose WAL contents. Keep the originals and their checksums, and work only on copies. Forked or delegated histories and mismatched metadata are refused.

1. Set `session`, `archive_copy` and `meta_copy` to the copied inputs. Set `staging` to a new path outside your live state root. Don't create it yourself: the command creates it privately and won't overwrite it.
2. Stage the reconstruction:

   ```bash
   evener doctor reconstruct "$session" \
     --agentsview-db "$archive_copy" --meta "$meta_copy" \
     --output-dir "$staging" --json
   ```

   If the matching mutation journal survives, copy it too and add `--mutations "$mutations_copy"`. This recovers the identities of your inputs; it does not give you a runnable input queue. If the command exits nonzero, keep the inputs and work out why the archive was refused. Don't edit it until it passes.
3. Read `report.json` in the staging directory. Compare `recovered_through` with `metadata_updated_at`: the metadata can describe later work that the archive lacks. Review `missing_tool_outputs`, `historical_attention_records` and `limitations`. Verify `transcript_sha256` and `source_snapshot_sha256` against the staged files. The second hashes the normalized `source-snapshot.json`, not the original database. Recheck the hashes of the original and copied inputs.
4. Read the result without starting an agent:

   ```bash
   evener doctor sessions --state-dir "$staging" --json
   evener doctor transcript "$session" --state-dir "$staging" --format outline
   evener doctor transcript "$session" --state-dir "$staging" --range last:10
   ```

   You should see the expected session and its work up to the reported boundary. A missing tool output tells you nothing about whether the tool succeeded. Keep the staged transcript apart from your original state.

The result is readable history, copied metadata, a source snapshot and a report. It does not recover jobs, delegates, task lists, queues, running processes or pending attention notices. It cannot restore media or provider replay identifiers and signatures. Attention resolution records stay in the source snapshot and are not replayed to the model. Formatting may differ from the lost transcript.

Readable staged history is not a full backup and does not mean the session can safely resume. Check current files and external effects yourself, then hand off to a new task if you need to. This procedure does not install anything over live state, and it does not migrate [retired delegate or watch state](../UPGRADING.md#before-shutting-down-an-older-session).

## Report a reproducible problem

Include the build version, OS, selected host, model or instance name, the exact command or click, what you expected, the actual error, and whether retrying could repeat a write. Add a short excerpt you have reviewed instead of a whole state directory or API log. Never include a key, cookie, authorization URL, OAuth record or full environment dump.

For a problem that appeared after an upgrade, keep both build versions and the migration preview. Don't restore an old backup over newer state just to try an older version. Test recovery on an isolated copy first.
