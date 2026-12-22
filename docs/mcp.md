# Connect MCP tools

MCP (Model Context Protocol) connects external tools to a session. Evener supports
local stdio processes, HTTP streamable endpoints (`http`), and SSE endpoints
(`sse`). The server supplies tool descriptions and schemas; Evener registers the
tools after connecting. Connecting does not invoke a tool.

## Connect a local server

This example uses the complete [echo server](examples/extensions/mcp-server/main.go).
It returns its input without changing files or contacting a service. You need Go,
an Evener source checkout, and an Evener installation with a working provider
for the final agent invocation. Get the checkout with the `git clone` command in
[Optional disposable exercise](getting-started.md#optional-disposable-exercise). You will build only
the example server, not Evener. The final `evener` command makes a real provider
call and may incur charges. Replace `provider/model` with an available model
from your configured provider. Run on the session host, from the checkout root:

```bash
example_dir=$(mktemp -d)
go build -o "$example_dir/echo-server" ./docs/examples/extensions/mcp-server
export EVENER_EXAMPLE_MCP_SERVER="$example_dir/echo-server"
evener --model provider/model --mcp-config ./docs/examples/extensions/mcp.json \
  'Call example__echo with message "extension check", then report the result.'
```

The complete configuration is:

```json
{
  "mcpServers": {
    "example": {"command": "${EVENER_EXAMPLE_MCP_SERVER}"}
  }
}
```

Verify a connected `example` server, a tool call to `example__echo`, and the tool
result `extension check`. The model repeating those words without a tool call is
not verification. The deterministic [fixture checks](examples/extensions/README.md)
exercise discovery and a real MCP client/server call without a model.

If connection fails, check the expanded executable path and execute permission,
then inspect MCP diagnostics. Keep protocol messages on stdout and diagnostics
on stderr. Use an executable allowed by the session sandbox; do not disable the
sandbox to work around an unexplained failure.

To remove the integration, end the session and omit `--mcp-config` next time.
Delete only the example binary you created and unset `EVENER_EXAMPLE_MCP_SERVER`
when no sessions need it:

```bash
rm "$EVENER_EXAMPLE_MCP_SERVER"
rmdir "$example_dir"
unset EVENER_EXAMPLE_MCP_SERVER example_dir
```

The session manager closes its MCP connections at
teardown. Closing a remote connection does not shut down the remote service.
There is no configuration-file watcher promised here: start a new session after
changing server definitions.

## Configuration locations and precedence

Later layers replace an entire server entry with the same name; they do not
merge individual fields:

1. `$XDG_CONFIG_HOME/evener/mcp.json` (`~/.config/evener/mcp.json` fallback).
2. `<git root>/.evener/mcp.json`, only when a Git root exists.
3. Files passed through repeatable `--mcp-config` options, in order.
4. Repeatable `--mcp` inline specifications.

Outside any Git repository, a session has no project `.evener/mcp.json` layer and
loads the global (`$XDG_CONFIG_HOME/evener/mcp.json`), CLI (`--mcp-config` and
`--mcp`), and plugin MCP configurations.

Inline syntax is `--mcp 'name:command args...'`. It splits arguments on whitespace,
not shell quoting; use a JSON file for paths or arguments containing spaces.
A missing global or project file is normal. Malformed global or project layers
are skipped with warnings; an invalid explicit CLI file or inline specification
is fatal. `EVENER_NO_USER_SKILLS=1` also suppresses the global MCP layer.

A plugin separately contributes `.mcp.json` and an inline manifest `mcpServers`
map. Inline plugin entries override its file entries. Plugin server names become
`plugin_<plugin-name>_<server>`, avoiding ordinary bare-name collisions. Bad
plugin MCP layers warn and are skipped without discarding the plugin's other
components. See [plugin loading](plugins.md).

## Server fields

Each `mcpServers` key is a nonblank server name. Its value supports:

| Field | Meaning |
| --- | --- |
| `type` | `stdio` by default, `sse`, or `http`. Other types fail transport construction. |
| `command` | Required executable for stdio. It is not a shell command string. |
| `args` | Array of arguments passed directly to the executable. |
| `env` | String map added to the stdio process environment. |
| `url` | Required endpoint for `http` or `sse`. |
| `headers` | String map of HTTP headers for `http` or `sse`. |
| `oauth` | Optional object for automatic OAuth on an `http` or `sse` server without a static `Authorization` header. See [OAuth sign-in](#oauth-sign-in). |

For a remote endpoint, replace the stdio entry with this schematic entry and set
the variables on the session host before launch:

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

This is not a public test service. Supply an endpoint and credentials you control.
Do not commit tokens. Header values and tool arguments leave the session host for
that service; its permissions are not constrained by the local filesystem sandbox.

## Expansion and trust

String fields expand `$NAME`, `${NAME}`, `${NAME:-default}`, and `$$` for a literal
dollar. Defaults apply to unset or empty variables. Unresolved expressions fail
the affected layer. Global and explicit `--mcp-config` files also allow
`$(command)`, using trimmed stdout. **That command runs on the host when the
configuration loads.** Do not put command expressions in files you have not
reviewed. Project and plugin configurations reject command expressions instead
of executing them. Plugins expand their root placeholders before this parsing.

Stdio servers run as child processes on the session host, under the session
sandbox when configured. The sandbox scrubs secret environment variables and
applies its environment floor; configured `env` values are explicit additions.
Project and plugin MCP configurations do not grant new sandbox filesystem roots.
A server's connection does not grant its tools permission to bypass session
policy. See [sandboxing](sandboxing.md).

## OAuth sign-in

Evener is an OAuth client for remote MCP servers. An `http` or `sse` server
whose `headers` do not include `Authorization` (any capitalization) and whose
`url` carries no userinfo credentials is eligible for automatic OAuth without an
`oauth` block. An explicit `Authorization` header or URL userinfo credentials
remain static authentication and disable automatic OAuth. Combining an
`Authorization` header or URL userinfo credentials with an `oauth` object, or
placing an `oauth` object on a `stdio` server, is invalid configuration. Stdio
servers are never OAuth servers.

Optional fields inside `oauth`:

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
| `clientId` | Pre-registered OAuth client ID. |
| `clientSecret` | Secret for a confidential pre-registered client; requires `clientId`. |
| `clientMetadataUrl` | HTTPS URL of a Client ID Metadata Document; mutually exclusive with `clientId` and `clientSecret`. It must contain a path and no dot path segments, fragment, or userinfo. |
| `redirectUri` | Redirect URI registered instead of the default. It must use HTTPS or an HTTP loopback host and contain no fragment or userinfo, and must match what the authorization server registered. |
| `scopes` | Scopes to request when signing in. |

These string fields expand `$NAME`, `${NAME}`, `${NAME:-default}`, and `$$` like
other server fields. Untrusted project and plugin layers keep their existing
restrictions and never execute `$(command)`. URL rules are checked after
expansion. Configured `clientId` and `clientMetadataUrl` take precedence over
cached manual client registrations, and a configured `clientMetadataUrl` failure
never falls back to a cached manual client.

### Sign in and sign out

Sign in from **Settings → Extensions → MCP servers** for the selected host, or
from a terminal:

```bash
evener mcp status
evener mcp login <server>
evener mcp logout <server>
evener mcp logout --all
```

Settings covers servers resolved from the selected host's directory and launch
configuration: user-global and project MCP configuration, launch-config files
and inline servers, trusted launch-config layers, and the effective plugin
selection.
Per-session CLI flags are launch inputs rather than directory state, so a server
configured only through `--mcp`, `--mcp-config`, `--plugin-dir`, `--plugin-root`,
or `--enabled-plugins` is managed with `evener mcp`. The CLI accepts those same
flags, plus `--dir` (default the current directory) and `--state-dir`. Plugin MCP
configuration expands under the same launch-environment and trust rules as a
session; overview, status, login, and logout preview the plugin selection
without materializing or mutating the plugin store.

When sign-in starts with no live challenge record for the endpoint, Evener sends
one anonymous transport-appropriate probe without `Authorization` (`GET` with
`Accept: text/event-stream` for legacy `sse`, minimal MCP `initialize` `POST`
for `http`, carrying configured non-`Authorization` static headers and bounded
by a short timeout and the HTTPS-or-loopback policy) to capture a
`WWW-Authenticate` Bearer challenge (`resource_metadata` URL and scopes) before
falling back to well-known protected-resource metadata discovery without
credentials. A probed challenge is persisted once protected-resource metadata
discovery succeeds.

`evener mcp login` prints `authorize_url=`, `flow_id=`, and `redirect_uri=`,
flushes them, opens the authorize URL in a browser unless `--no-browser` is
given, then prompts `Redirect URL:` and reads the redirect URL from stdin as one
line. Interactive `Redirect URL:` prompts re-prompt on blank input or
correctable errors rather than aborting immediately; end of input without a URL
fails cleanly. There is no `--redirect-url` flag: each invocation creates its
own random state and PKCE verifier, and flows are not persisted across
invocations. A supervising process can read the printed URL, complete
authorization, and write the redirect URL to stdin. `--client-id` supplies a
manual client ID, prompts for `Client secret:` without echo (press Enter for a
public client), and is rejected if the server configuration already defines
`oauth.clientId` (it is permitted when only `clientMetadataUrl` is configured).
Repeatable `--scope` requests scopes. When registration needs user
input, login prints `client_required=true` with the continuation, issuer,
resource, redirect URI, and scopes, prompts for a client ID and optional client
secret (the secret is read without echo), and binds those manual credentials to
that `(issuer, resource)` in process for the retry. If completion returns a
restart, Evener restarts discovery without pre-attaching the saved manual
credentials and reuses them only if the restarted flow requests client details
for the exact same issuer and resource; otherwise they are cleared so one
issuer's secret is never sent to another issuer.

`evener mcp status` filters stored credentials against each server's resolved
OAuth client configuration (`clientId` or `clientMetadataUrl`) and selects
deterministically among compatible records by newest sign-in generation, then
state rank (`ok`, then `refresh_pending`, then `reauth_required`), then lexical
issuer order; an expired non-refreshable `ok` token reports `reauth_required`.
Non-OAuth servers (stdio or static-auth HTTP/SSE) print `oauth=none`; servers
whose OAuth state cannot be read print `oauth=error` alongside an `error=`
reason. Server names in status output are URL query-escaped when needed.
Resolver warnings for malformed server rows, per-probe errors, and unreadable
token or challenge records degrade only the affected entries (emitting `error=`
on stdout where applicable and `warning=` on stderr) and flush output rather
than aborting output for healthy servers.

`evener mcp logout <server>` removes every token record for that server's
canonical endpoint, its challenge record, and any leftover atomic-write temp
files for them, leaving cached client registrations in place. It works offline.
`evener mcp logout --all` also removes every cached client registration, token
record, challenge record, and leftover atomic-write temp file under the state
root. Both commands print `deleted=true` when local state was removed and
`deleted=false` when nothing was stored.
Both commands process records individually: valid token records undergo
best-effort revocation and locked deletion, while corrupt, invalid, or
loose-permission token, challenge, and client files are removed directly where
possible so they do not block cleanup of healthy records. Any local lock, read,
or deletion failure still prints a sanitized error and exits non-zero; a failed
best-effort revocation prints a sanitized warning after local credentials are
removed.

**Settings → Extensions → MCP servers** shows **Discovered servers** from the
selected host, local or remote, using the same config-filtered deterministic
status selection. An OAuth-eligible unsigned row offers **Sign in** even when
its probe reads `available`, because a server may allow anonymous initialize and
challenge `tools/list` or a tool call. A signed-in or refreshing row offers
**Sign out**; a `reauth_required` row offers both **Reconnect** and
**Sign out**. When the host reports corrupt or inconsistent stored OAuth state
(`oauthNeedsReset`), the row offers **Clear credentials** (when a logout
endpoint fingerprint is available) and hides **Grant scopes** until cleared.
Signed-in rows display their **Granted scopes** inline when present; rows with
grantable pending required scopes offer **Grant scopes**; persistent denied
scope sets render in a separate danger notice without offering **Grant scopes**.
Sign-in opens the authorize URL in a new tab and shows a redirect URL paste-back
dialog. When the server requires client details, the dialog asks for a client ID
and optional secret and retries with the continuation; secrets are never
rendered back. A `restart` completion starts a fresh login, reusing the client
dialog when the fresh attempt also reports `clientRequired`. Sign-out passes the
row's endpoint fingerprint; a stale row whose name now resolves to a different
endpoint is refused and refreshed. Login completion broadcasts
`mcpServer/oauthLogin/completed`, which refreshes that host's overview.

Below **Discovered servers**, **Settings → Extensions → MCP servers** provides
two editable sections backed by the selected host's global launch layer:

- **MCP config files** — add or remove absolute paths to JSON MCP configuration
  files (`mcp_configs`).
- **Inline MCP servers** — add or remove inline stdio server entries using
  space-separated syntax (`name command args...`), unlike the CLI's
  colon-separated `--mcp 'name:command args...'` flag.

Saving a change in either section immediately re-probes the host's discovered
servers.

### Session behavior and states

A session tries its initial MCP handshake without an `Authorization` header. If
the server answers anonymously, no token or metadata lookup is needed; existing
anonymous `http` and `sse` servers on non-loopback HTTP endpoints complete their
anonymous handshake normally. The HTTPS-or-loopback requirement applies when
entering OAuth challenge or metadata handling or attaching a bearer token,
refusing insecure endpoints without sending credentials or requesting metadata.

Only HTTP 401 responses and HTTP 403 responses carrying a Bearer step-up
challenge (`error="insufficient_scope"` or absent `error`, with a non-empty
`scope` parameter) enter the auth state machine. Any other HTTP 403 (plain 403,
non-Bearer challenge, Bearer non-step-up error, or `insufficient_scope` without
a `scope` parameter) passes through to the caller unchanged without
protected-resource metadata discovery, challenge persistence, or `needs_auth`
lockout; probes report it as `unreachable`.

On a cold 401 challenge, Evener validates protected-resource and
authorization-server metadata and selects a stored token for the exact issuer
and resource. An unexpired `ok` token is attached and retried once; an expired
`ok` token is refreshed automatically before retrying rather than sent directly.
When cold token attachment parses fresh `resource_metadata` or `scope` challenge
metadata, Evener persists or refreshes the challenge record even when the
authenticated retry succeeds (skipping writes when an identical fresh challenge
is already stored so credential fingerprints stay stable). A cold 403
insufficient-scope challenge never retries and never modifies an unpresented
stored token: it records only the challenge required scopes and leaves the
server `needs_auth`. With no usable token, the server is marked `needs_auth`; a
connect or probe never starts interactive sign-in or dynamic client
registration. Recording a challenge runs under a per-endpoint challenge lock,
preserves an existing live challenge's `resource_metadata` URL when omitted, and
merges existing `Scopes`
and `RequiredScopes`, so a probe without scopes does not wipe daemon-recorded
scopes and multiple 403 step-up challenges union their required scopes.

If a presented token gets a 401, Evener checks for a newer unexpired `ok` record
on disk before refreshing, and under the per-record lock reuses a newer record
only when it is unexpired (refreshing an expired newer record instead). A reused
record that still gets a 401 falls through to one bounded refresh attempt rather
than immediately marking `reauth_required`. A presented-token 403 step-up
challenge is never retried.

A server needing sign-in at connect registers no tools and is redialed at the
session's round boundaries like another failed server; a connection that already
discovered tools before encountering a background auth refusal still registers
those tools consistently and replaces its session on recovery without tool-name
collisions. Its backoff is bypassed
when that endpoint's credential store entries change, so signing in from
Settings or the CLI is picked up at the next round without restarting the
session. The manager replaces a live connection's transport when the endpoint's
credential fingerprint changes before the next call; replacing or failing to
replace closes the old session, cancels its lifetime context, and detaches its
observer so no old stream or logged-out token survives, and a failed replacement
honors reconnect backoff until the window elapses or the fingerprint changes
again. A standalone `GET` auth refusal during replacement fails replacement
rather than swapping in a dead session. After a 401, replayable requests may
refresh credentials and retry a bounded number of times; a terminal auth
refusal ends the call with an auth-required error, marks the connection
`needs_auth`, and preserves existing tool registrations. A successful call
clears `needs_auth`. Call outcomes, pending or
denied scope updates, `reauth_required` transitions, and session-cleanup `DELETE`
requests — as well as non-`DELETE` cached-token requests such as background SSE
`GET` reconnects — are fenced to the active sign-in identity and generation, so
a late response after sign-out or an account or issuer switch never resurrects
an old token or challenge, transmits a logged-out token, or contaminates the
replacement credential's scopes, while same-sign-in cross-process token
rotations still preserve rotated tokens alongside pending/denied scope updates.
Unauthorized project `.evener/mcp.json` network servers admitted under a
sandboxed delegate with network enabled keep static or anonymous behavior and
never receive host OAuth tokens.

States distinguish sign-in needs from transport failures:

- Session diagnostics use `connected`, `degraded`, `failed`, and `needs_auth`.
- Probes and Settings use `available`, `unreachable`, `needs_auth`, and
  `missing`.
- OAuth rows use `unsigned`, `signed_in`, `needs_auth`, `reauth_required`, and
  `refreshing`, plus grantable pending required scopes and persistent denied
  scope sets. `evener mcp status` prints `oauth=` (including `none` for
  non-OAuth servers and `error` when OAuth state is unreadable),
  `pending_scopes=` (grantable scopes only, excluding granted and denied
  scopes), and `denied_scopes=` (comma-separated sets with `+`-joined scopes
  within each set), plus `error=` when a single row degrades.

A 403 insufficient-scope challenge (a Bearer challenge whose `error` is
`insufficient_scope` or absent, with a `scope` parameter) is never retried
automatically. It records the required scopes as pending without invalidating
the currently granted token; other calls within the grant keep working. Once
the refused scopes are already part of the current sign-in generation's
requested scopes, the store keeps that denied scope set tied to the generation
and surfaces it distinctly from grantable pending scopes in Settings and
`evener mcp status` while the server stays `signed_in` for allowed calls; a new
sign-in clears it. A stored record becomes `reauth_required` only after an
attempted refresh is rejected or ambiguous, when an interrupted
`refresh_pending` rotation is found on disk, or when refresh cannot produce a
required client secret (such as a removed configured secret or a replaced cached
client); an active refresh reports `refreshing`, and an expired non-refreshable
`ok` token reports `reauth_required`. A probe timeout while a refresh rotation
is already dispatched returns `unreachable` without canceling the rotation or
prematurely marking `reauth_required`. When the authorization server omits
`expires_in`, the token is used until a 401 triggers the bounded refresh path.
Typed auth errors include sanitized required scope names when present.

### Token store and sharing

Tokens, refresh tokens, cached client registrations, challenge records, and
locks live on the session host under `<Evener state root>/mcp-oauth/`: the
state root is `$XDG_STATE_HOME/evener` or `~/.local/state/evener`, not the hub
state root and not `EVENER_STATE_DIR`. The hub resolves the store root before
launch-layer environment overlays and carries it to spawned and resumed session
daemons as `EVENER_MCP_OAUTH_STORE_ROOT`, pinned outside the launch overlay;
the hub's own overview probes use the same resolved root. A launch layer that
overrides `XDG_STATE_HOME` does not change which store a daemon reads.
`evener mcp` resolves `<state-dir>/mcp-oauth` for `--state-dir`, which wins
over a carried root. One credential is kept per `(issuer, canonical
configured endpoint)` per OS user and is shared by every session on that host
and by hub and CLI commands. Server rename and configuration-layer changes that
resolve to the same endpoint and issuer reuse the record; removing a server from
configuration does not delete its credential.

Concurrent token refreshes use a per-record lock, dynamic client registration
and client cache updates use a per-issuer `(issuer, redirect URI)` lock, and
challenge read-modify-write and clearing use a per-endpoint challenge lock.
Store directories are owner-only and files are written atomically with owner-only
permissions; reads reject records that grant group or world access. Paths are
derived from hashes, never server names or URL path text. Sandboxes mask the
credential store in every sandbox mode, including the hub-carried root when a
launch layer overrides `XDG_STATE_HOME`, so file tools and shell commands cannot
read it. Tokens never enter `mcp.json`, launch configuration, injected
environment, browser responses, notifications, logs, transcripts, tool results,
or model context, and stored tokens are never returned to the browser. The
browser sends the full pasted redirect URL and any manually entered client
secret; PKCE binds the authorization code to the flow, and the token exchange
and storage stay on the session host.

There is one account per `(issuer, endpoint)` per host user. Signing in again
replaces the stored credential; another account requires signing out first.

### Redirects and issuer binding

The default redirect URI is
`http://127.0.0.1:18901/mcp-oauth/callback`. Nothing listens there: the browser
lands on it after authorization and the user pastes that URL back to Settings
or the CLI. Flows, registration continuations, and endpoint challenge records
expire after 15 minutes, and flows are one-time after a code-exchange attempt.
`redirectUri` overrides the default for a pre-registered client or metadata
document.

Bearer tokens are sent only in the `Authorization` header to the exact
configured MCP endpoint origin, over HTTPS or loopback HTTP. Redirects that
change scheme, host, or port strip `Authorization`, and HTTPS-to-HTTP downgrades
are refused. Anonymous handshakes against non-loopback HTTP endpoints remain
permitted without bearer tokens or OAuth metadata requests. Protected-resource
metadata's `resource` value must match the expected identifier exactly before
any token is used. Authorization-server
metadata must advertise PKCE `S256`, and the selected issuer is pinned and
revalidated at completion. When the authorization server advertises RFC 9207
issuer identification, completion requires an exact matching `iss` parameter.
A returned `iss` must match the pinned issuer. Without issuer identification,
dynamic client registration uses an issuer-specific callback path under the
redirect base; pre-registered and Client ID Metadata Document flows cannot
derive an issuer-specific redirect URI and are refused when the server cannot
identify the issuer.

### Remote hosts

For a remote host attached through the controller hub, `evener/mcp/overview`,
`mcpServer/oauth/login`, `mcpServer/oauth/complete`, and
`mcpServer/oauth/logout` are forwarded to that host's hub. Discovery,
registration, code exchange, refresh, and storage run on the target host, and
stored tokens are never returned. The browser sends the full pasted redirect URL
and any manually entered client secret, and the controller relays those inputs
to the target host for sign-in; endpoint fingerprints and continuation IDs also
cross the forwarding boundary. Token exchange and storage stay on the target
host, and the completion notification is relayed through the host notification
path. The controller and browser never read the remote host's credential store
or see a token. A detached host refuses these calls like other forwarded host
requests, and in-flight flows or continuations on it expire on their normal TTL.

## Tool names, failures, and teardown

Tools are registered as `<server>__<tool>`, sanitized for provider-compatible
names. For this example the name is `example__echo`, not
`mcp__example__echo`. Hook matchers see the registered name unchanged.

Each server's startup transport setup, connection, and tool listing share one
10-second deadline. On streamable HTTP (`http`) servers, that setup deadline
also bounds waiting for the optional standalone SSE `GET` response headers so a
headerless stream cannot hang startup, then disarms once headers arrive so
healthy open streams keep their full lifetime without a total timeout. A
non-transient typed OAuth refusal on a standalone SSE `GET` terminates after one
attempt instead of triggering reconnect backoff retries, while transient
transport errors keep normal stream reconnection. Servers start independently,
so a bad server does not prevent other servers from connecting. Diagnostics
distinguish
`connected`, `degraded`, `failed`, and `needs_auth` (see
[OAuth sign-in](#oauth-sign-in)). A server can be connected yet report an
application error. Transport reconnects and failure handling are not a guarantee
that a failed call had no external effect; check the service before repeating a
side-effecting operation.

A server that fails to connect while the session starts registers no tools, so
it cannot recover through the lazy reconnect that an already-registered tool
performs. The session redials it at the start of each round instead: a server
that now answers is registered and its tools are available from that round on,
and a server still down is retried once per backoff window rather than on every
round. Recovery applies the same tool-name policy as startup and emits an
informational notice naming the server. Pressing Stop, or the turn's own
deadline, cancels a retry in progress and abandons the rest of that batch.

Evener owns the stdio transport lifetime and closes connections at session
teardown. Removing a configuration entry does not cancel a call already in
progress or undo work the remote service performed.
