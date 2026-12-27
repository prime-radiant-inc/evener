# MCP server reference

Config files, server fields, OAuth, and server states. [MCP servers](https://evener.org/docs/mcp.html) is the short guide for people.

A `stdio` server is a program that runs on the session host. A remote server receives the tool arguments and any configured headers, and the local sandbox does not limit what it does with them. Adding a server is the user's decision.

## Where servers are configured

In a session, later entries replace the whole server of the same name. Check these sources in order.

1. Each selected plugin's `.mcp.json`, then its manifest's `mcpServers` map. Evener names these servers `plugin_<plugin>_<server>`.
2. `$XDG_CONFIG_HOME/evener/mcp.json` (default `~/.config/evener/mcp.json`). `EVENER_NO_USER_SKILLS=1` skips this file.
3. `.evener/mcp.json` at the Git repository root, if any.
4. Config files from launch settings (`mcp_configs`) or `--mcp-config`, in order.
5. Inline definitions (`mcps` or `--mcp 'name:command args...'`). Evener splits the command and arguments on whitespace without shell quoting or variable expansion. Use a file for paths with spaces.

`evener mcp` commands apply their own flags after the inherited launch settings. Repeat the flags from the session when diagnosing it. **Settings → Extensions → MCP servers** edits two host defaults, **MCP config files** (absolute paths) and **Inline MCP servers** (`name command args...`, without the colon).

## Review project files

Automatic discovery requires approval of the exact contents of `.evener/mcp.json`. A file named only by the project's launch settings also needs separate approval. Evener warns and skips unapproved files. One approval covers all currently listed files with the same hash. Have the user inspect the contents and choose **Trust this file** in **Project settings** or review the hashes in a terminal.

```sh
evener mcp trust                  # show each file and its hash
evener mcp trust --approve HASH   # approve that content
```

Leave approval to the user. A path the user also chooses in their defaults, in **New session**, or with `--mcp-config` counts as their own explicit file. Evener can remember that choice for an in-project file on resume. For a one-time selection, remind the user to clear the path from **Advanced → MCP config files** before reusing a browser draft. Never add the path to work around a pending review. In unattended runs, `evener --trust-project-mcp "task"` or `evener serve --trust-project-mcp` accepts the project files for that run without recording approval. Named logout can read an unapproved file to remove credentials.

A bad user-supplied `--mcp-config` file or malformed `--mcp` value stops startup. An unreadable or malformed project file normally costs that file's servers. In a valid global map, an entry that fails to expand leaves its siblings available. A bad plugin MCP source leaves the other source and the plugin's other contributions available.

Remove an entry and start a new session to disable a server. Check for shadowed entries that could reappear.

## Server fields

```json
{
  "mcpServers": {
    "local": {"command": "/usr/local/bin/my-server", "args": ["--stdio"]},
    "service": {
      "type": "http",
      "url": "${MY_MCP_URL}",
      "headers": {"Authorization": "Bearer ${MY_MCP_TOKEN}"}
    }
  }
}
```

| Field | Meaning |
| --- | --- |
| `type` | `stdio` (default), `http` (streamable HTTP), or `sse` |
| `command` | Required for `stdio`: an executable, not a shell command line |
| `args` | Arguments passed to it |
| `env` | Variables added to its environment |
| `url` | Required for `http` and `sse` |
| `headers` | HTTP headers for `http` and `sse` |
| `oauth` | Optional OAuth settings, below |

## Expansion and sandbox

In files, `command`, each argument, `env` values, `url`, and header values expand `$NAME`, `${NAME}`, `${NAME:-default}` (unset or empty), and `$$` (a literal dollar). A server's `env` configures its child process. It doesn't supply variables for expansion. Set them before launch. Project and plugin checks in Settings and `evener mcp` use only the launch environment overlay for those files. A variable inherited by a running session can be missing from a check.

**Inspect user-supplied files before discovery.** The global file and files the user names can run `$(command)` on the host when loaded. Project and plugin files reject command expressions. In a sandbox, Evener scrubs inherited secrets, adds configured `env` values, and applies sandbox restrictions. A local MCP server authorized at launch [keeps network access](https://evener.org/docs/sandboxing.html#hooks-and-mcp-under-a-sandbox) even with `--sandbox-net off`. An automatically discovered `.evener/mcp.json` grants no extra file access. Keep credentials out of the repository.

When importing a config, spell streamable HTTP `http`. In plugin files, `${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` refer to the selected plugin directory. Supply project and data paths explicitly. Evener doesn't inject `CLAUDE_PROJECT_DIR` or `CLAUDE_PLUGIN_DATA` for MCP. Replace `${user_config.KEY}` with a reference to a valid environment variable.

## Tools and failures

Evener joins `<server>__<tool>` and replaces hyphens with underscores. Match the registered name in hooks, for example `example__echo`. In hybrid mode with `run_code`, call `tools.example__echo` there. Without `run_code`, authorized MCP tools stay on the direct list. Verify the call and result in the transcript. The outer tool name alone can hide a nested call.

Each server gets 10 seconds to connect and list tools. Keep stdout for protocol messages and send logs to stderr. Fix conflicting names and restart after a registration failure. For a failed connection, later rounds retry with backoff. Check access policy if a recovered server still offers no tools.

A tool can fail while its server stays `connected`. Read the error and inspect the arguments. In the web transcript, use **Copy arguments** where available to preserve the original text. A specialized view can omit arguments. On a transport drop, a successful reconnect can replay the call once. Verify any external change before retrying. Removing an entry won't undo work in progress.

## OAuth

An `http` or `sse` server uses OAuth with no configuration when it has no `Authorization` header and no credentials in its URL. Either of those makes it static authentication, and combining them with `oauth` is invalid. `stdio` servers never use OAuth.

An initial `needs_auth` refusal prevents registration. A later refusal can leave tools listed. A running session picks up a new sign-in at its next round.

Signing in needs the user. They can use **Sign in** on the server's row under **Discovered servers** in Settings, or:

```text
evener mcp status
evener mcp login [--no-browser] [--scope S] [--client-id ID] <server>
evener mcp logout <server>
evener mcp logout --all
```

`login` opens the authorization page (`--no-browser` only prints the URL), then reads the redirect URL from stdin. The browser lands on a `127.0.0.1` address where nothing is listening; the user copies the full URL and pastes it. The same applies to the Settings dialog. `--client-id` is for a client the user registered, and prompts for its secret. A sign-in attempt expires after 15 minutes.

For a server from `--mcp`, `--mcp-config`, `--plugin-dir`, or `--enabled-plugins`, pass the same flag to these commands; Settings cannot see it. `--dir` resolves servers for another project.

Settings row actions: **Sign out**, **Reconnect** (sign-in expired or rejected), **Grant scopes** (the server wants more permission), and **Clear credentials** (stored sign-in is damaged). A row can offer **Sign in** while reading `available`, because some servers connect anonymously and refuse individual tools.

`logout` removes the stored tokens and tries to revoke them, warning if revocation fails; `--all` also removes cached client registrations. It works offline.

### Optional settings

Example for a registered public client. Add the `oauth` field to the server entry.

```json
{
  "oauth": {
    "clientId": "${MY_MCP_CLIENT_ID}",
    "redirectUri": "http://127.0.0.1:18901/mcp-oauth/callback",
    "scopes": ["files:read"]
  }
}
```

| Field | Meaning |
| --- | --- |
| `clientId` | A client ID registered with the provider |
| `clientSecret` | Its secret; requires `clientId` |
| `clientMetadataUrl` | HTTPS URL, with a path, of a Client ID Metadata Document. Instead of `clientId` |
| `redirectUri` | Replaces the default shown above. HTTPS or loopback HTTP; must match the registration |
| `scopes` | Scopes to request |

### Tokens

Tokens live on the session host in `mcp-oauth/` under `$XDG_STATE_HOME/evener` (default `~/.local/state/evener`), readable only by the user. Every session, the hub, and the CLI on that host share them, one account per server; to switch accounts, sign out first. Removing a server from config does not delete its token. Sandboxed tools cannot read the store. Tokens never appear in config, logs, transcripts, model context, or the browser. For a remote host they stay on that host, though the pasted redirect URL and any client secret pass through the user's hub.

Tokens go only to the configured endpoint over HTTPS or loopback HTTP, and a redirect to another scheme, host, or port drops them. The authorization server must support PKCE `S256`. A project server that a sandboxed delegate brings in without authorization gets no tokens.

## States

| Shown | Meaning |
| --- | --- |
| `needs_auth`, `unsigned` | Sign in |
| `reauth_required` | Sign in again |
| `refreshing` | A token refresh is in progress |
| `unreachable` | Probe failed |
| `failed` | Session could not connect or register tools |
| `degraded` | Check the error for a dropped connection or an OAuth configuration problem |
| `connected` | Session has a connection. Inspect individual call errors |
| `available` | A remote server completed initialization. For `stdio`, only that the command was found: the program was not started |
| `missing` | The `stdio` command was not found |
| `pending_scopes` | The server refused a call for lack of permission; other calls work |
| `denied_scopes` | Sign-in asked for these and did not get them |

`evener mcp status` prints `oauth=none` for servers that do not use OAuth and `oauth=error` with `error=` when stored state cannot be read.
