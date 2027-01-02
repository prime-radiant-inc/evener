# MCP internals

See [the runtime contract](#tool-names-failures-and-teardown) for discovery, registration, recovery, and transcript rendering. [MCP servers](../mcp.md) describes the behaviour for users.

## Sign-in surfaces and commands
Settings covers servers resolved from the selected host's directory and launch
configuration: user-global and project MCP configuration, launch-config files
and inline servers, trusted launch-config layers, and the effective plugin
selection.
Per-session CLI flags are launch inputs rather than directory state, so a server
configured only through `--mcp`, `--mcp-config`, `--plugin-dir`, `--plugin-root`,
or `--enabled-plugins` is managed with `evener mcp`. The CLI accepts those same
flags, plus `--dir` (default the current directory) and `--state-dir`.
Overview, status, login, and logout use the launch overlay to expand
variables in plugin MCP files. A root session uses the process
environment. The CLI puts explicit plugin directories before the directories
in launch settings. When overview, status, login, or logout needs plugins, it uses the
[plugin preview path](evener-hub-operations.md#session-plugin-selection).
Preview can create a bundled store, take a lock, and stage a temporary
copy. It does not publish the bundle. Named logout can skip plugin
discovery when a higher layer supplies the server and no plugin
names need validating. `logout --all` can proceed if discovery fails.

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

## Session behavior and states

For an OAuth-eligible server, the initial handshake omits the
`Authorization` header. Static headers follow the configured values. If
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

Before sending a tool call, `prepareCallSession` can wait for a dial
already in progress. Calls that need an OAuth session replacement can
share that attempt through `replaceSession`. Each caller can stop
waiting without canceling another caller's wait. This happens before
dispatch. See [lazy reconnect](#reading-status-and-recovering) for a
call that already hit a transport error.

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

## Token store and sharing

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

## Redirects and issuer binding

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

## Remote hosts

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

### Discovery and porting

Trace [session startup](../../agent/session_init.go) through
[`initMCP`](../../agent/session_plugins.go). The [loader](../../agent/mcpconfig/config.go) returns
the resolved servers, evidence for delegates, and warnings from one
read. A second read could authorize different content. The
[operator reference](../../internal/bundled/skills/operating-evener/references/mcp.md)
lists the file and flag order.

- `Merge` replaces a whole entry by name, retaining its first position.
  The [plugin loader](../../agent/plugin/plugin.go) reads `.mcp.json`
  and then the manifest map. It prefixes the winning names before
  session config overrides them. A shadowed entry need never connect.
- Distinguish an unreadable file from an invalid entry. An invalid
  global server in a readable map leaves its siblings intact.
  Ordinary project discovery skips a bad layer with a warning.
  Each plugin source can fail independently. A malformed explicit
  user file or inline spec stops startup before manager construction.
- `serverJSONToConfig` trims `type` and defaults it to `stdio`.
  `transportForConfigWithEnvAuth` accepts `http` for streamable HTTP
  and `sse` for the older transport. An otherwise valid entry with
  `type: "streamable-http"` can parse but fails transport setup.
- `expandPluginRootExpr` substitutes `${CLAUDE_PLUGIN_ROOT}` and
  `${PLUGIN_ROOT}` in plugin MCP text before JSON decoding, escaping
  dollars in the path for the expression parser. Ordinary variable
  expansion then works on values, leaving map keys alone. Replacement
  values don't undergo a second expression pass. `${user_config.KEY}`
  fails variable-name validation, even with a default.
- A server's `env` overlays the inherited environment for the
  child. MCP doesn't derive `CLAUDE_PROJECT_DIR` from a workspace
  or assign `CLAUDE_PLUGIN_DATA`. Pass required paths explicitly.
  The client supplies no workspace roots and installs no tool-list
  change handler. Keep the desired tools in the first `ListTools`
  response. The manager doesn't follow pagination or refresh
  definitions on a lazy reconnect.
- [Launch resolution](../../internal/launchconfig/resolver.go)
  tracks files named only by the project. [Content approval](../../internal/launchconfig/mcp_trust.go)
  covers all listed paths with the selected hash. [Restore](../../agent/session_config.go)
  distinguishes a missing record from an empty list. For files inside
  the project, it preserves recorded ownership and treats unrecorded
  paths as the project's. For saved paths outside the project, it can
  apply project ownership from the current launch settings. It doesn't
  add new paths. Current user selections take precedence.
- [Delegation](../../agent/delegate_create.go) clears explicit MCP
  paths and inline specs. For the automatic project layer, a
  sandboxed delegate checks the checkout and each entry's digest
  against the original launch evidence. Unmatched entries lose
  access to process variables during expansion. A default can
  still work. Nested delegates carry the original evidence forward.
  [Sandbox roots](../../agent/sandbox_delegate.go) exclude automatic
  project declarations. They can't widen file access. Launch-authorized
  local servers keep network access. An unmatched project entry in
  a sandboxed delegate loses this exception. With networking off,
  Evener also skips unmatched HTTP and SSE entries. With networking
  on, it disables host OAuth for them.

### Connecting and registering

The [manager](../../agent/internal/mcp/manager.go) connects servers
in parallel. Each gets 10 seconds for transport setup, initialization,
and listing tools under the session's 30-second startup context.
A successful connection keeps its own lifetime. For `http` the setup
deadline also bounds the wait for standalone SSE `GET` headers. Once
headers arrive, the stream can outlive setup. A terminal typed OAuth
refusal ends that attempt without transient stream retries.

`RegisterTools` processes results in config order. It joins
`<server>__<tool>`, [replaces hyphens with underscores](../../agent/internal/toolname/toolname.go),
and keeps the original tool name for the server call. Hook matchers
see the registered name. If `foo-bar` and `foo_bar` both supply
`read`, the first successful registration owns `foo_bar__read`.
`failRegister` removes only the names the losing server already
added, closes its connection, and excludes its definitions. Retrying a
connection won't resolve a registration conflict.

A session can start with zero working servers.
`initMCP` buffers config warnings and server outcomes as `SourceMCP`
diagnostics. [Session events](../../agent/session_events.go) flush
them after `SESSION_START` without firing the Notification hook.
Restoring a session can produce fresh startup warnings.

### Reading status and recovering

The [probe](../../agent/mcpprobe/mcpprobe.go) checks servers in
parallel with a default three-second budget per server. It looks up
local commands and attempts remote initialization. It never proves
that a tool works. [Settings and CLI resolution](../../internal/mcpresolve/resolve.go)
use the launch overlay alone for project and plugin expressions.
A root session can see process variables missing from that overlay.

`Manager.Servers` reads live connection state under lock. Check the
error as well as the status. An OAuth configuration error during a
call can also mark the server `degraded`.

| Event | Effect |
| --- | --- |
| First connection failed | No tool can trigger a retry. `retryFailedMCP` checks at round boundaries. |
| Tool result sets `IsError` | Preserve output and structured content. Report a failed tool call to the model and record the body as the last error. The connection can stay `connected`. |
| Ordinary JSON-RPC error or canceled call | Report the error without initiating transport recovery. Cancellation or deadline expiry takes precedence even when joined with EOF. |
| Transport dropped on the current session | Mark it `degraded` and try a lazy reconnect if eligible. |
| Typed auth refusal | Follow [the sign-in path](#session-behavior-and-states). A latched refusal takes precedence over a drop. |

`RetryFailed` attempts eligible servers concurrently under the turn
context. Stop or expiry can interrupt this work. A first connection
that now succeeds installs the client, lists and registers the tools,
and reapplies the session's allowed names, denials, and delegate
ceiling. The session refreshes its definitions and prompt. It announces
a recovered server and emits a tool inventory update only when tools
survive the filter.

A registered tool reads the current session for each call.
`isDroppedConn` recognizes SDK connection closure, a closed pipe,
file or network connection, EOF, and unexpected EOF. A lazy redial
has its own ten-second budget independent of the triggering call.
A successful lazy reconnect closes the displaced session and retries
only the triggering call, once. A second call that hit the same drop
can fail while the first redials. Its `reconnect` returns without
joining the attempt. Ordinary reconnects observe a 30-second backoff
after success or failure. A lost reply can mean duplicate effects.
Check the service before any manual retry.

`Close` and the swap serialize under the connection lock. They don't
hold it across a dial. A late connection loses to teardown and closes.
Removing a configuration entry doesn't stop work already in progress.

### Inspecting arguments in the browser

[Tool renderers](../../cmd/evener-hub/frontend/src/panes/session/transcript/toolRenderers.ts)
prefer an exact name, then a matching predicate. The fallback body
shows arguments before raw output, so a new MCP tool needs no entry
in the renderer table. A prefix can select a specialized body even
for an MCP call. For example, [the `job_` matcher](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/jobTools.tsx)
shows output alone for `job__echo`. [ToolCallItem](../../cmd/evener-hub/frontend/src/panes/session/transcript/ToolCallItem.tsx)
owns disclosure, errors, and output images. Whether the body starts
open depends on display settings and disclosure state.

[MCPToolArguments](../../cmd/evener-hub/frontend/src/panes/session/transcript/MCPToolArguments.tsx)
omits blank input. It gives the **Tool call arguments** region the
[formatted text](../../appwire-client/typescript/toolEvidence.ts)
(two spaces for JSON objects and arrays, raw text for scalars and
malformed input). **Copy arguments** uses the original `argumentsJSON`
string. Formatting can lose whitespace and round large integers.
Find uses string values from arguments, so a visible key alone
needn't produce a match.

### Regression checks

Use [manager tests](../../agent/internal/mcp) with a transport
factory per server. Exercise a good server beside a failed handshake
and an application error. Verify the surviving registrations and
last error separately. Drop the good connection, verify one replay,
then race a delayed replacement with teardown. Include the
`foo-bar` collision and check both the registry and advertised
definitions. In the browser, pair a nested argument containing a
large integer with an error response and compare the clipboard to
the original string.
