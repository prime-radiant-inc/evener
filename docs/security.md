# Security

Where your data goes, how to protect your hub and keys, and how to back up what Evener stores. Read this before you give a session sensitive work.

**Evener runs commands with your account's access, doesn't ask before running them, and has sandboxing off by default.** Asking the agent to be careful in a prompt doesn't restrict it.

## Choose a sandbox

Use `read-only` for review, `workspace-write` for code changes, or `restricted` to limit reads too. Turn network off when tools don't need it; MCP servers you launched with keep their network access. [Sandboxing](sandboxing.md) covers turning it on, what it hides and what it doesn't protect against.

A sandbox doesn't protect against other processes running as your user. It can't take back data already sent to a provider, erase earlier conversation, or make an allowed command harmless. External harnesses such as Claude Code and Codex run outside it.

## Know where data goes

The host you pick runs the session and stores its state. Your browser or phone talks to that host's hub.

- **Your model provider** receives prompts, conversation history, tool results, source files and images. That includes anything the session reads. Retention and training follow the provider's policy, so review it for the endpoint you actually use, including gateways and proxies.
- **Tools and MCP servers** have their own destinations and access. A local model doesn't make network tools local.

The sandbox doesn't stop model requests. `EVENER_OFFLINE=1` stops catalog refreshes only, not model requests or other networking.

## Protect access

- Keep API keys in the provider connection form, the credential store, or a securely supplied environment. Never put them in prompts, screenshots, shell arguments, shared launch files or ordinary headers.
- Treat `credentials.toml`, sign-in records, hub authorization URLs, cookies and rendezvous files as secrets. Evener writes credentials and new token files with mode `0600`, but doesn't repair the permissions of an existing hub token file.
- Anyone with the hub token has full access; there are no per-user permissions. Keep the hub on loopback or behind an encrypted, access-controlled connection. See [remote access](evener-hub-remote-operations.md).
- Review credential command expressions before you save them. They run shell code as Evener. Their output becomes the credential, and their error output can appear in diagnostics, so a helper must not print secrets there.
- Review a repository's launch settings, plugins, hooks and MCP servers before you enable them. Trusting a repository's launch file is not an audit of its extension code.

## If something leaks

- **An API key or sign-in:** revoke or rotate it with whoever issued it first, then replace it in Evener. Deleting your copy doesn't revoke it. Don't delete the whole state directory to fix a sign-in.
- **A lost browser, phone or other paired device:** [sign it out](evener-hub.md#cut-off-a-lost-browser) from a browser. If it was signed in or paired with an older version of Evener, rotate the hub token instead.
- **A hub token:** [rotate the hub token](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device). You have to stop the hub and sign every trusted client in again. Canceling an invitation or editing the token file alone isn't enough.

<a id="storage-and-backups"></a>

## Storage and backups

Settings default to `~/.config/evener` and data to `~/.local/state/evener`.
With absolute XDG paths, check `$XDG_CONFIG_HOME/evener` for settings
and `$XDG_STATE_HOME/evener` for data. Evener ignores relative XDG paths.
Check individual store overrides before copying.

| Data | Location | When backing up |
| --- | --- | --- |
| Provider, launch, hub and extension settings | config directory | keep referenced files too |
| API keys | `credentials.toml` in the config directory | encrypt, restrict readers |
| Sign-in records | `auth/` and `mcp-oauth/` in the state directory | treat as secrets; you may need to sign in again after a restore |
| External harness lists | `acp-harnesses.toml`, `acp-harnesses-managed.toml` in the state directory | |
| Hub token | `auth-token` under `hub_state_root` | a copy grants access |
| Signed-in browsers and paired devices | `browser-sessions.json` under `hub_state_root` | protect the saved hashes and keep this file with the token to preserve sign-ins and pairings |
| Sessions and project state | `projects/` in the state directory | copy whole project folders |
| Memory | the state directory | needed if restored sessions should remember |
| Hub identity, archive decisions, favorites, pins, and seen markers | `past_index_db`, normally `index.db` in the state directory | keep the database and its SQLite companions together |
| Search indexes | `<past_index_db>.session-search.db` beside that database and `search.db` under the hub state root | contain private text, can be rebuilt from saved sessions |
| Running-process records and daemon logs | `run/` in the state directory | can hold tokens; can't restore a running session |
| Your code and worktrees | the repository and worktree paths | back up separately |

There's no tested one-command backup or restore. Copying a live state directory is **not** guaranteed to be consistent: sessions can keep writing even with the hub stopped. A copy can't preserve running processes, connections or detached jobs.

For a careful backup:

1. Note the Evener version, hosts, config and state paths, and repository locations. Don't write down secret values.
2. Finish your work, then choose **Shut down** on each session and confirm its process has exited. **Stop** isn't enough. For sessions from an older version, read [this note](../UPGRADING.md#before-shutting-down-an-older-session) first. Check running jobs and remote hosts.
3. Stop the hub and keep its service manager from restarting it.
4. Make a private, encrypted backup of the settings, state, extension files and repositories, preserving permissions. Follow your backup tool's procedure for SQLite files; copying only the main database file isn't enough.
5. Restore to an isolated location, with no live listeners or provider keys, and check that the files and sessions read back.

To check that a backup's history is readable, follow [Check that a backup restores](troubleshooting.md#check-that-a-backup-restores).

Restoring old state over newer state can lose work or bring back old tokens. Keep both copies, stop everything writing to them, and work out which store is damaged before you overwrite anything. Older Evener versions may not read state written by newer ones.

<a id="share-diagnostics-safely"></a>

## Share diagnostics safely

Leave API logging off unless you need to investigate a provider call.
The log can include whole prompts, source files, tool results, images, and
responses. Evener filters known provider credentials, but a password in a
prompt or an ordinary header can still reach disk. Protect the log and
its backups as you would the original material. Delegates can write
their own `.api.jsonl` files. An early model listing can also leave a
record in `unattributed.api.jsonl`. Protect these files too.

In **New session**, open **Advanced**, select the Evener harness,
and set **Log API requests** to **On**. The browser can reuse this
choice for the directory. To limit recording to one launch, reopen
the form for the same directory and choose **Off** before starting
another session. Changing `api_log` in `hub.toml` can affect other
launches. For a single CLI run, pass `--api-log on`. Find the session with
`evener doctor sessions --json` on the session host. Replace `SESSION`
in `evener doctor apilog SESSION --summary` with its ID or full selector.
A failed connection can leave a partial recording. Turning logging off
preserves earlier records and the conversation transcript.

Start with timestamps, version numbers and the smallest failing command, and read the output yourself before you share it. Redacted credential fields don't mean every error, URL, header, transcript or third-party error message is safe. Hub startup output can include an authorization link; keep it private.

See [Troubleshooting](troubleshooting.md) for diagnostic steps, and [hub upgrades](evener-hub.md#upgrade-the-hub) for maintenance.
