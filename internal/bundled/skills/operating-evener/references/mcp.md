# MCP server reference

Config files, server fields, OAuth, and server states. [MCP servers](https://evener.org/docs/mcp.html) is the short guide for people.

A `stdio` server is a program that runs on the session host. A remote server receives the tool arguments and any configured headers, and the local sandbox does not limit what it does with them. Adding a server is the user's decision.

## Where servers are configured

Later entries replace a whole server entry of the same name; fields are not merged.

1. `$XDG_CONFIG_HOME/evener/mcp.json` (default `~/.config/evener/mcp.json`).
2. `.evener/mcp.json` at the Git repository root. Outside a repository there is no project file.
3. `--mcp-config` files, in order (repeatable).
4. `--mcp 'name:command args...'` (repeatable). It splits on spaces and ignores shell quoting, so use a file for paths with spaces.

The project file is used only after the user approves its exact content, because its servers run on their machine. Until then a session starts without them and shows a warning. The user approves it in **Project settings** with **Trust this file**, or in a terminal:

```sh
evener mcp trust                  # show each file and its hash
evener mcp trust --approve HASH   # approve that content
```

After you add or change a project server, tell the user the file is waiting for their review; approving it is their decision. For unattended runs, `evener --trust-project-mcp "task"` or `evener serve --trust-project-mcp` accepts the project's MCP files for that run and records nothing.

A missing global or project file is fine, and `logout` reads the project file without approval. A malformed one is skipped with a warning. A bad `--mcp-config` file or `--mcp` value stops the run. A file inside the project that only its launch settings name in `mcp_configs` follows the project file's rules instead: approval first, no `$(command)`, and skipped with a warning if missing or malformed. `EVENER_NO_USER_SKILLS=1` also turns off the global file. Plugins add servers from `.mcp.json` and the manifest's `mcpServers` (the manifest wins), named `plugin_<plugin>_<server>`.

**Settings → Extensions → MCP servers** also edits two lists for a host: **MCP config files** (absolute paths, `mcp_configs`) and **Inline MCP servers** (`name command args...`, with spaces and no colon).

There is no switch to disable one server: remove its entry and start a new session. Changes to server definitions reach new sessions only.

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

Variables must be set on the session host before launch; for the web app, in the environment that starts the hub. Keep tokens out of committed files.

## Expansion and sandbox

String fields expand `$NAME`, `${NAME}`, `${NAME:-default}` (used when unset or empty), and `$$` (a literal dollar). An unresolved variable drops only that server from the global file, with a warning; elsewhere it normally fails the whole file. The global file and `--mcp-config` files also expand `$(command)`, which **runs on the host when the config loads**. Project and plugin files reject `$(command)`.

With a sandbox on, `stdio` servers run inside it, so the executable must be readable there. The sandbox removes secret environment variables; values in `env` are passed in. `.evener/mcp.json` grants no extra filesystem access.

## Tools and failures

Tools are named `<server>__<tool>`, sanitized where a provider requires it: `example__echo`, not `mcp__example__echo`. Hook matchers see the same name.

Each server has 10 seconds to start, connect, and list tools. Servers connect independently. A server that failed at startup is retried with backoff at the start of later rounds, and announced when it connects. A server must write only protocol messages to stdout and its logs to stderr.

A failed or interrupted call may still have taken effect on the service, so check before repeating a call that changes data. Removing a server does not cancel a call in progress or undo its work.

A run shows a tool call on stderr as `[tool] <server>__<tool> ...` and `[tool] <server>__<tool>: done`. An answer without those lines did not call the tool.

## OAuth

An `http` or `sse` server uses OAuth with no configuration when it has no `Authorization` header and no credentials in its URL. Either of those makes it static authentication, and combining them with `oauth` is invalid. `stdio` servers never use OAuth.

A server needing sign-in shows `needs_auth` and offers no tools. A running session picks up a new sign-in at its next round.

Signing in needs the user. They can use **Sign in** on the server's row under **Discovered servers** in Settings, or:

```sh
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

```json
"oauth": {
  "clientId": "...",
  "clientSecret": "...",
  "clientMetadataUrl": "https://example.test/client.json",
  "redirectUri": "http://127.0.0.1:18901/mcp-oauth/callback",
  "scopes": ["files:read"]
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
| `unreachable`, `failed`, `degraded` | A connection problem, not a sign-in problem |
| `connected` | Working in a session |
| `available` | A remote server answered. For `stdio`, only that the command was found: the program was not started |
| `missing` | The `stdio` command was not found |
| `pending_scopes` | The server refused a call for lack of permission; other calls work |
| `denied_scopes` | Sign-in asked for these and did not get them |

`evener mcp status` prints `oauth=none` for servers that do not use OAuth and `oauth=error` with `error=` when stored state cannot be read.
