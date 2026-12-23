# Connect MCP tools

Connect an MCP (Model Context Protocol) server when the agent needs a tool it does not have, such as access to an external service or your own program. Evener runs local `stdio` servers and connects to remote streamable HTTP (`http`) and SSE (`sse`) endpoints.

Every field and edge case is in the [MCP reference](mcp-reference.md).

## Connect a local server

This example uses a small [echo server](examples/extensions/mcp-server/main.go) that returns its input and contacts nothing. You need Go, Evener with a [working provider](getting-started.md) and the [example checkout](getting-started.md#optional-disposable-exercise). From the checkout root on the session host, replacing `provider/model` with a model you have:

```bash
example_dir=$(mktemp -d)
go build -o "$example_dir/echo-server" ./docs/examples/extensions/mcp-server
export EVENER_EXAMPLE_MCP_SERVER="$example_dir/echo-server"
evener --model provider/model --mcp-config ./docs/examples/extensions/mcp.json \
  'Call example__echo with message "extension check", then report the result.'
```

The configuration file is:

```json
{
  "mcpServers": {
    "example": {"command": "${EVENER_EXAMPLE_MCP_SERVER}"}
  }
}
```

On stderr you should see the call and its completion:

```text
[tool] example__echo {"message":"extension check"}
[tool] example__echo: done
```

An answer that repeats “extension check” without those lines did not call the tool. The run makes a real provider call and may incur charges.

If the server does not connect, check the path and execute permission and read the MCP warnings. A server must write only protocol messages to stdout and its own logs to stderr. If a sandbox is on, the executable must be allowed by it.

To clean up, drop `--mcp-config` next time and delete the binary once no session uses it:

```bash
rm "$EVENER_EXAMPLE_MCP_SERVER"
rmdir "$example_dir"
unset EVENER_EXAMPLE_MCP_SERVER example_dir
```

Start a new session after you change server definitions.

## Connect a remote server

```json
{
  "mcpServers": {
    "service": {
      "type": "http",
      "url": "${MY_MCP_URL}",
      "headers": {"Authorization": "Bearer ${MY_MCP_TOKEN}"}
    }
  }
}
```

Set both variables on the session host before launch; for the web app, set them in the environment that starts the hub. Leave out `headers` if the server uses [OAuth sign-in](#oauth-sign-in). Keep tokens out of committed files. Headers and tool arguments go to that service, and your local sandbox does not limit what it does with them.

## Configuration locations and precedence

Later entries replace a whole server entry of the same name; fields are not merged.

1. `$XDG_CONFIG_HOME/evener/mcp.json` (default `~/.config/evener/mcp.json`).
2. `.evener/mcp.json` at the Git repository root. Outside a repository there is no project file.
3. `--mcp-config` files, in order (repeatable).
4. `--mcp 'name:command args...'` (repeatable). It splits on spaces and ignores shell quoting; use a file for paths with spaces.

A missing global or project file is fine. A malformed one is skipped with a warning. A bad `--mcp-config` file or `--mcp` value stops the run. `EVENER_NO_USER_SKILLS=1` also turns off the global file.

[Plugins](plugins.md) add servers from `.mcp.json` and the manifest's `mcpServers` (the manifest wins). Their names become `plugin_<plugin-name>_<server>`. A bad plugin configuration is skipped with a warning; the rest of the plugin still loads.

## Server fields

| Field | Meaning |
| --- | --- |
| `type` | `stdio` (default), `http` or `sse`. |
| `command` | Executable for `stdio`. Not a shell command line. |
| `args` | Array of arguments. |
| `env` | Variables added to a `stdio` server's environment. |
| `url` | Endpoint for `http` and `sse`. |
| `headers` | HTTP headers for `http` and `sse`. |
| `oauth` | Optional [OAuth settings](#optional-oauth-settings). |

## Expansion and trust

String fields expand `$NAME`, `${NAME}`, `${NAME:-default}` (used when unset or empty) and `$$` (a literal dollar). An unresolved variable fails that configuration.

The global file and `--mcp-config` files also expand `$(command)`. **The command runs on the host when the configuration loads**, so read these files before using them. Project and plugin configurations reject `$(command)`.

`stdio` servers run on the session host, inside the session sandbox when one is on. The sandbox removes secret environment variables; values you put in `env` are passed in. A server's configuration grants no extra filesystem access, and its tools are still subject to session policy. See [sandboxing](sandboxing.md).

## OAuth sign-in

An `http` or `sse` server can use OAuth with no configuration, as long as it has no `Authorization` header and no credentials in its URL. Either of those makes it static authentication. `stdio` servers never use OAuth.

A server that needs sign-in shows `needs_auth` and offers no tools until you sign in. A running session picks up the new sign-in at its next round.

### Sign in and sign out

In the web app, open **Settings → Extensions → MCP servers** and choose **Sign in** on the server's row under **Discovered servers**. A new tab opens. After you approve, the browser lands on a `127.0.0.1` address where nothing is listening. That is expected: copy the full URL and paste it into the dialog.

From a terminal:

```bash
evener mcp status
evener mcp login <server>
evener mcp logout <server>
evener mcp logout --all
```

`login` opens the authorization page (`--no-browser` only prints the URL), then asks for the redirect URL. `--scope` requests a scope (repeatable). `--client-id` supplies a client ID you registered yourself and prompts for its secret. If the server asks for client details during sign-in, you are prompted for them.

If your server comes from `--mcp`, `--mcp-config` or `--plugin-dir`, pass the same flag to these commands; Settings cannot see it. Use `--dir` to resolve servers for another project.

Other row actions: **Sign out**, **Reconnect** (your sign-in expired or was rejected), **Grant scopes** (the server asked for more permission) and **Clear credentials** (the stored sign-in is damaged). A row can offer **Sign in** while reading `available`, since some servers connect anonymously and refuse individual tools.

`logout` removes the stored tokens for that server and tries to revoke them; if revoking fails you get a warning and the local copy is still removed. `--all` does this for every server and removes cached client registrations too. Logout works offline.

### Optional OAuth settings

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
| `clientId` | A client ID you registered with the provider. |
| `clientSecret` | Its secret, for a confidential client. Requires `clientId`. |
| `clientMetadataUrl` | HTTPS URL of a Client ID Metadata Document, with a path. Use it instead of `clientId`. |
| `redirectUri` | Overrides the default `http://127.0.0.1:18901/mcp-oauth/callback`. HTTPS or loopback HTTP, and it must match what you registered. |
| `scopes` | Scopes to request. |

### Where tokens are kept

Tokens are stored on the session host in `mcp-oauth/` under `$XDG_STATE_HOME/evener` (default `~/.local/state/evener`), readable only by your user. Every session, the hub and the CLI on that host share them, one account per server. To use another account, sign out first. Removing a server from configuration does not delete its token.

Sandboxed tools cannot read the store in any sandbox mode. Tokens never appear in configuration, environment, logs, transcripts, model context or the browser.

For a [remote host](evener-hub-remote-operations.md), sign-in runs and tokens stay on that host. The redirect URL and any client secret you paste do pass from your browser through your hub to it.

### Protections and limits

- Tokens are sent only to the configured endpoint, over HTTPS or loopback HTTP. A redirect to another scheme, host or port drops them.
- Sign-in requires PKCE `S256` from the authorization server and checks the issuer. A pre-registered client or metadata document is refused if the server cannot identify its issuer.
- A sign-in attempt expires after 15 minutes.
- Project `.evener/mcp.json` servers that a sandboxed delegate brings in without authorization never receive your tokens.

### Server states

`evener mcp status` and Settings show:

- `needs_auth` or `unsigned`: sign in.
- `reauth_required`: sign in again.
- `refreshing`: a token refresh is in progress.
- `unreachable`, `failed` or `degraded`: a connection problem rather than a sign-in problem.
- Pending scopes: the server refused a call for lack of permission. Other calls keep working.
- Denied scopes: you signed in asking for them and were not given them.

## Tool names, failures, and teardown

Tools are named `<server>__<tool>`, cleaned up where a provider requires it: `example__echo`, not `mcp__example__echo`. [Hook matchers](hooks.md#matchers) see the same name.

Each server has 10 seconds to start, connect and list its tools. Servers connect independently, so one bad server does not block the others. Evener retries a server that failed at startup, backing off between attempts, and announces it when it connects. Stopping the turn cancels a retry.

A failed or interrupted call may still have taken effect on the service. Check the service before you repeat anything that changes data. Evener closes connections when the session ends. That does not shut down a remote service, and removing a server does not cancel a call in progress or undo its work.
