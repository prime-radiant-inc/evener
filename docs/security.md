# Security, privacy, and storage

This page tells you where your data goes, how to protect access to your hub and keys, and how to back up what Evener stores. Read it before you give a session sensitive work.

Evener runs commands with your account's access, and sandboxing is off by default. Choose the host, provider, sandbox and extensions deliberately. Asking the agent to be careful in a prompt does not restrict it.

## Know where data goes

```mermaid
flowchart LR
  Browser[Browser or phone] --> Hub[Selected host hub]
  Hub --> Daemon[Session daemon on that host]
  Daemon --> Provider[Configured model endpoint]
  Daemon --> Tools[Commands and MCP servers]
  Daemon --> State[Host session state and logs]
```

The host you select runs the session and stores its state. Model requests can include prompts, conversation history, tool results, source files, and images. Tools and MCP servers have their own destinations and access. Using a local model does not make network-enabled tools local-only.

Evener's sandbox controls the tool plane; it does not prevent the daemon from contacting the model provider. `EVENER_OFFLINE=1` disables catalog refresh, not model requests or all networking. Provider-side retention, training, and account policies are the provider's responsibility. Review those policies for the endpoint you actually use, including gateways and proxies.

## Protect access

- Keep API keys in the provider connection form, credential store, or a securely supplied process environment. Never put them in prompts, screenshots, shell arguments, shared launch TOML, or ordinary headers.
- Treat `credentials.toml`, OAuth records, hub authorization URLs, cookies, and rendezvous files as secrets. Credential and new token files are written with mode `0600`; do not assume an existing hub token file's permissions are repaired automatically.
- The hub capability grants full hub access. It is not a per-user authorization system. Keep the listener on loopback or behind an encrypted, access-controlled connection. Follow [remote access](evener-hub-remote-operations.md).
- Review credential command expressions before saving them. They execute shell code as the Evener process. Their stdout becomes a credential, but failure diagnostics can contain their stderr; a helper must not print secrets there.
- Review repository launch settings, plugins, hooks, and MCP servers before enabling them. Repository launch trust is not a blanket security audit of extension code.

If a credential leaks, revoke or rotate it with its issuer first, then replace it in Evener. Deleting a local copy does not revoke access. Do not delete the whole state directory to repair authentication.

For a lost paired device or leaked hub capability, follow the
[shared-token rotation runbook](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device).
It requires stopping the hub and reauthorizing every trusted client sharing the
token. Canceling an invitation or changing the token file alone is insufficient.

## Choose a sandbox

Use `read-only` for review, `workspace-write` for code changes, or `restricted` to narrow reads as well. Turn network off when tools don't need it; MCP servers you launched with keep their network access. A non-off `sandbox` in the host's global `launch.toml` is a floor: a per-launch choice can match or tighten it, never weaken it.

[Sandboxing](sandboxing.md) covers how to turn it on, check what is in force, and what it does not protect against, including the hosts where a read-only delegate's shell runs unconfined.

### Which Evener credentials are masked

Every sandboxed mode masks Evener's config root. It also
masks the credential-bearing paths under its state root
(`${XDG_STATE_HOME:-$HOME/.local/state}/evener`): the hub's `auth-token`, OAuth
records under `auth/`, secrets in `run/`, and MCP OAuth credentials under
`mcp-oauth/`. They are unreadable by file tools
and spawned processes, including through a symlink to the state root. The rest
of the state root stays accessible, since managed delegate worktrees live under
it. A standalone session masks only its own state root (including
`<state-dir>/mcp-oauth` when `--state-dir` is used), so a `hub_state_root`
elsewhere is outside this mask; a hub-spawned session also masks the
hub-selected root's `auth-token`, `auth/`, `run/`, and `mcp-oauth/`, along with
the hub-stamped `EVENER_MCP_OAUTH_STORE_ROOT`. `run_dir` is independent
of both and can place rendezvous credentials outside either mask. Provider and
MCP OAuth records follow the host's XDG-derived state root
(`${XDG_STATE_HOME:-$HOME/.local/state}/evener`), not `hub_state_root`. Check
the effective policy for those paths. Other files outside the masked paths
remain readable in these modes. `--sandbox-net off` does not stop file-tool
reads or keep read content out of model context.

### What sandboxing cannot do

Sandboxing does not protect against other processes running as your user. It also cannot retract data already sent to a provider, erase earlier conversation, or make an allowed command harmless. An unsandboxed shell retains its normal filesystem access even if a particular tool is unavailable.

## Storage and backups

The default config root is `${XDG_CONFIG_HOME:-$HOME/.config}/evener`; the default state root is `${XDG_STATE_HOME:-$HOME/.local/state}/evener`. Overrides can move individual stores. Inventory the effective paths before copying anything.

| Data | Default location | Backup implication |
| --- | --- | --- |
| Provider, launch, hub, extension configuration | Config root | Preserve authored settings and referenced files |
| API keys | `credentials.toml` in config root | Encrypt backups and restrict readers |
| OAuth records | State root `auth/` | Sensitive refresh credentials, may need fresh sign-in on restore |
| MCP OAuth credentials | State root `mcp-oauth/` | Mode `0600` OAuth tokens and client registrations; treat as secrets and encrypt backups |
| ACP external harnesses | State root `acp-harnesses.toml` and `acp-harnesses-managed.toml` | Configured external harness definitions and hub-managed harness metadata |
| Hub capability | State root `auth-token` | A copied token grants access, treat backup as a credential |
| Saved sessions and project state | State root `projects/` | Preserve full project buckets, not just rendered transcripts |
| Personal/project memory | Under the owning host's state root | Include it if you expect restored sessions to retain memory |
| Search index | State root `index.db` | An index is not the transcript source |
| Runtime discovery and daemon logs | State root `run/` | Can contain bearer tokens, not a portable running-session checkpoint |
| Repository changes and worktrees | Repository and managed worktree paths | Back up separately from configuration |

There is no verified one-command, transactional backup/restore procedure documented here. Copying a live state directory is **not** guaranteed consistent: daemons can still append transcripts and mutate state while the hub is stopped. A filesystem copy cannot preserve running processes, open connections, or detached external jobs.

For a conservative maintenance backup:

1. Record the build version, selected hosts, effective config/state paths, and repository/worktree locations. Do not record secret values in the inventory.
2. Read the [older-session note](../UPGRADING.md#before-shutting-down-an-older-session) before shutting down an older daemon. Finish work, then use each session's **Shut down** action and confirm its process has exited; the composer's **Stop** is not enough. Check owned jobs and remote hosts too. Stop the hub through its supervisor and prevent automatic restart while copying.
3. Make a private, encrypted backup of configuration, durable state, referenced extension content, and repositories. Preserve permissions. Follow the backup tool's consistency procedure for SQLite files; do not copy only the main database while ignoring live sidecars.
4. Verify the backup by restoring to an isolated location with no production listeners or provider credentials active. Check files and saved-session readability before considering a production restore.

Restoring old state over newer state can lose work or reintroduce credentials and authorization tokens. Preserve both copies, stop writers, and investigate the specific damaged store rather than overlaying a backup blindly. Do not infer that every older binary can read state written by a newer one.

### Rehearse history restoration

This provider-free check proves that a consistent backup contains readable
history. It does **not** prove that an agent can resume, restore a live process,
or recover workspace files. A full backup includes the configuration, credentials,
memory, project buckets, referenced files, and repositories listed above.
Specialized [AgentsView reconstruction](troubleshooting.md#reconstruct-a-lost-transcript)
is a different operation for missing transcripts.

You need the intended Evener build, a completed backup, enough private disk space,
and `diff`. Verify the backup tool's checksum manifest before and after the
rehearsal. Set `backup_bucket` to one **backed-up project bucket** containing
`sessions/`, not the live project directory. Set `session` to a known saved
session ID. Keep all output private; transcripts may contain secrets.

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

Require the expected session ID in the listing, no unreadable-session entries,
and the expected recorded work in the transcript. Both `diff` calls must exit
zero, and the backup's original hashes must still match. Stop on missing,
ambiguous, or unreadable history; do not launch a daemon to make the check pass.
`--state-dir` confines these doctor reads to the copied bucket, without loading a
hub or making a provider call.

Keep the backup unchanged. The rehearsal directory is disposable after review;
remove only that directory under your data-retention policy. A production restore
needs a separate decision about compatibility and newer work. Never copy the
rehearsal over the live root as the final step of this check.

## Share diagnostics safely

API logging is off by default. Enabling `api_log` or `--api-log on` records full provider request and response bodies in session `.api.jsonl` files. This can include private source, prompts, tool results, and provider handles. Turning logging off stops future recording; it does not remove existing logs.

Start with metadata, timestamps, build identifiers, and the smallest failing command. Inspect diagnostic output locally before sharing it. Redacted credential fields do not imply that every error, URL, custom header, transcript, or third-party stderr is safe. Hub startup logs include an authorization URL and must remain private.

See [Troubleshooting](troubleshooting.md) for read-only checks and [hub upgrades](evener-hub.md#upgrading-and-migrating-safely) for maintenance steps.
