# MCP OAuth for Evener

Status: proposed design, awaiting approval.

## Intent

Evener connects to remote MCP servers over HTTP and SSE, but today it can only
authenticate them with static headers. A user of an OAuth-protected server has
to obtain a bearer token by hand from somewhere else, put it in `mcp.json`
(usually through an environment variable), and replace it when it expires.

This design makes Evener an OAuth client for HTTP and SSE MCP servers:
it discovers what authorisation a server requires, signs in through the standard
MCP authorization protocol, stores and refreshes tokens on the session host,
and uses them when connecting sessions, probing servers from Settings, and
talking to remote hosts. The user starts and finishes sign-in from hub Settings
or from the `evener` CLI; both use the same host-local credential store.

The work is a project rather than a small change: it spans a new shared Go
package, the MCP connection manager and probe, session startup, hub RPCs and
host routing, the web Settings pane, a CLI command group, generated wire types,
and product documentation.

## Goals

- Support the MCP authorization specification (2025-11-25) for `http` and `sse`
  MCP servers: protected-resource discovery, authorization-server discovery,
  PKCE, resource indicators, client registration, token refresh, and recovery
  from 401 and insufficient-scope 403 responses.
- Let a user sign in from Settings → MCP servers for the selected host, including
  a remote host attached through the controller hub, and from a terminal through
  `evener mcp login`.
- Keep access and refresh tokens on the session host. Neither the controller hub
  nor the browser nor the model receives a token.
- Keep static `headers` authentication unchanged. An explicit `Authorization`
  header remains the whole authentication mechanism for that server.
- Work for existing configurations without requiring an `oauth` block. Add
  optional `oauth` fields only for deployments that need pre-registered client
  details, a specific redirect URI, requested scopes, or a client metadata
  document.
- Recovers automatically when possible: a valid stored token is used on connect;
  an expired token is refreshed; after a user signs in, a session that was
  waiting for auth retries at the next round boundary without restarting.

## Non-goals and anti-goals

- **No OAuth for stdio servers.** The MCP specification says stdio
  implementations should not use this flow and should get credentials from the
  environment. Stdio keeps `env` and stays outside this work.
- **No Evener-as-authorization-server or Evener-as-MCP-server work.** Evener is
  only the OAuth client consuming an MCP server.
- **No browser callback listener in this work.** Sign-in uses the same
  authorize-URL then pasted-redirect-URL shape as the hub's provider OAuth:
  the flow returns a URL for the browser, and the redirect URL is submitted
  back. This is one completion path for local, remote, and CLI flows. A
  future local callback or device flow can use the same flow engine without
  changing token custody.
- **No automatic hosting of Client ID Metadata Documents.** An installation can
  point at a metadata document through configuration when it has a stable
  public HTTPS location; Evener does not publish one for arbitrary self-hosted
  hubs.
- **No tokens in `mcp.json`, launch config, environment injection, browser
  responses, notifications, logs, transcripts, or tool results.** The only
  credential material crossing the browser boundary is the authorization code
  in the redirect URL, which the browser already holds and which PKCE binds to
  the flow. The exchange happens on the session host.
- **No keyring or encryption at rest.** The store uses owner-only files under
  the Evener state root, matching the existing credential-store threat model.
- **No multi-account selection per MCP server.** One credential is stored per
  `(issuer, configured MCP endpoint)` per OS user and shared by every session
  on that host. Signing in again replaces it; another account requires signing
  out first.
- **No automatic browser launch or interactive consent during a model tool
  call.** A session that needs a stronger scope records that need and returns
  an auth-required tool failure; the user signs in through Settings or the CLI.
- Native mobile and iOS sign-in controls are not part of this design. Their
  existing read-only MCP overview remains intact and will show the new
  `needs_auth` status; the wire RPCs are exposed for a later native client.

## Current state and constraints

- MCP transports are `stdio`, `http` (streamable HTTP), and `sse`; server
  configuration comes from user-global, project, CLI, and plugin layers.
  `agent/mcpconfig.ServerConfig` currently carries only transport, command,
  args, env, URL, and static headers. `mcphttp.BuildTransport` builds the SDK
  transports and `HeaderRoundTripper` scopes static headers to the endpoint
  origin.
- `agent/internal/mcp.Manager` connects each server independently under a
  shared per-server startup deadline, registers `<server>__<tool>` names, and
  retries failed servers at round boundaries with backoff. `agent/mcpprobe`
  shares the transport builder with the manager and reports `available`,
  `unreachable`, or `missing`.
- Hub provider OAuth in `cmd/evener-hub/app_auth.go` already uses a two-step
  flow: start returns an authorize URL and flow ID; complete accepts the
  redirect URL, verifies state and flow endpoint, exchanges PKCE code, and
  stores a record. Flows expire after 15 minutes. Hub Settings already has
  host-scoped panes that forward provider auth RPCs through
  `evener/host/request`, with host-owned notifications relayed through
  `evener/host/notification`.
- The launch-config design reserved Codex-shaped `mcpServer/oauth/login` and
  `mcpServer/oauthLogin/completed` names for future MCP OAuth, but nothing
  implements or calls them.
- The MCP Go SDK v1.6.1 provides `oauthex` discovery/registration/token
  helpers, `auth.OAuthHandler` (supported by the streamable HTTP transport,
  not the SSE transport), and an in-process `AuthorizationCodeHandler`. None
  of these fits as-is: the handler blocks inside one call waiting for a
  redirect, keeps tokens in memory with no rotation-safe persistent store,
  and does not expose the multi-step web/CLI flow Evener needs. The
  streamable transport calls `OAuthHandler.Authorize` at most once per RPC,
  discards the headers of a second 401/403 response, turns a second status
  into an untyped error that fails the connection, and does not feed
  standalone GET or DELETE requests through the hook. This design owns
  discovery, challenge parsing, registration, and token requests, uses the
  SDK transports without `OAuthHandler`, and wraps both transports with the
  same Evener request authenticator.
- Evener's per-user state root is `$XDG_STATE_HOME/evener` with fallback
  `~/.local/state/evener` (`userdirs.DefaultStateRoot`). Hub provider OAuth
  records already live under this default root; a hub's configured
  `HubStateRoot` is separate machine/hub state, and `EVENER_STATE_DIR` is a
  per-session directory. MCP OAuth also uses the default user state root. The
  hub resolves the MCP OAuth store path from its own environment before launch
  layers apply and carries that resolved path to spawned and resumed session
  daemons and probes as a hub-owned child input pinned outside the launch env
  overlay (just as provider credentials and the hub state root are carried).
  A launch layer that overrides `XDG_STATE_HOME` must not change which store a
  daemon reads. The CLI resolves the same default with its `--state-dir`
  override; tests inject or carry the path and exercise real child
  environments for both spawn and resume. The resolved store root is also
  supplied to the sandbox host facts and masked in every sandbox mode
  (alongside `mcp-oauth` under the daemon's own state root), so a launch
  layer that overrides `XDG_STATE_HOME` cannot make the credential store
  readable to a sandboxed session.

## Approaches considered

### A. Hub owns tokens centrally and injects them at session launch

The hub completes OAuth, stores tokens in hub state, and passes a bearer header
or short-lived token into each session launch.

Rejected: tokens would cross the host boundary, appear in launch config or
child environments, and require the hub to be online for refresh. CLI sessions
and sessions on remote hosts would either depend on the controller or need a
second implementation.

### B. Session daemon owns the full interactive flow

The daemon starts sign-in when it first sees a 401 and prints or emits a URL
into the session, then handles the redirect itself.

Rejected: Settings could neither pre-authorise a server nor explain its state,
probe results could not distinguish "sign in required" from a broken server,
and a model-visible tool path would be driving a human consent flow.

### C. Shared host-local credential service with hub and CLI front ends

Chosen. A shared `agent/mcpauth` package implements protocol discovery, PKCE
flows, registration, token storage, refresh, and challenge handling. The hub
and the `evener` CLI are two front ends over it. Session daemons and the probe
use the same store and refreshing token source on the host where the MCP server
is reached. For a remote host, the target host's hub handles the RPC and its
daemons share its store; the controller only carries the browser's start and
complete requests and status.

Trade-offs: this introduces a cross-process file store and refresh locking, and
credentials are per host user rather than per session. That matches where the
network connection is made, keeps CLI and hub sessions interchangeable, and
keeps tokens out of the controller, browser, and model.

## Architecture

```mermaid
sequenceDiagram
    participant B as Browser Settings or CLI
    participant CH as Controller hub
    participant TH as Target host hub
    participant D as Session daemon
    participant AS as Authorization server
    participant S as MCP server
    B->>CH: mcpServer/oauth/login
    CH->>TH: forwarded host request
    TH->>S: probe endpoint
    S-->>TH: 401 + WWW-Authenticate
    TH->>S: protected-resource metadata
    TH->>AS: authorization-server metadata and registration
    TH-->>B: authorize URL, flow ID, redirect URI
    B->>AS: user authorizes in browser
    AS-->>B: redirect URL with code and state
    B->>CH: mcpServer/oauth/complete with redirect URL
    CH->>TH: forwarded host request
    TH->>AS: code + PKCE verifier + resource
    TH->>TH: store token record and notify
    D->>D: resolve metadata, then read token record on dial
    D->>S: connect with Bearer token
```

For the local host, the controller and target host are the same hub, so the
forwarding steps are local dispatch. A CLI session or command runs the same
`agent/mcpauth` flow directly against the same store.

### Shared OAuth client (`agent/mcpauth`)

A new public package used by the agent, MCP probe, hub, and CLI owns:

- Discovery and validation of protected-resource and authorization-server
  metadata, including challenge parsing. Implement URL construction,
  validation, and a lenient RFC 9110 `WWW-Authenticate` parser here; do not
  reuse SDK helpers whose semantics do not match the protocol:
  `oauthex.ParseWWWAuthenticate` aborts on a co-resident token68 or non-Bearer
  challenge and rejects empty quoted values;
  `oauthex.GetProtectedResourceMetadata` enforces raw equality and permits
  loopback HTTP; `oauthex.GetAuthServerMeta` / `auth.GetAuthServerMetadata`
  mishandle
  trailing-slash root issuers, permit loopback HTTP authorization-server
  endpoints, omit revocation endpoints, and only test whether the PKCE list is
  non-empty; `oauthex.ExchangeToken` is RFC 8693 enterprise token exchange for
  SEP-990, not authorization-code or refresh grant; `oauthex.RegisterClient`
  drops RFC 7592 registration fields, reads responses without a bound, embeds
  raw response bodies in errors, and validates URLs only by scheme. Metadata
  struct types may be used as plain data where their semantics match.
- Client registration selection and storage, PKCE flow creation, redirect URL
  parsing, code exchange, refresh, and revocation. Implement standard OAuth
  `authorization_code` and `refresh_token` requests directly, because
  `golang.org/x/oauth2`'s exchange omits `resource` unless explicitly added
  and the SDK's `ExchangeToken` is a different protocol. Implement RFC
  7591/7592 registration directly with capped response reads, explicit
  registration access token/URI decoding, and sanitized errors.
- The filesystem credential store, challenge records, and locks.
- A shared origin-scoped HTTP request authenticator used with both SDK `http`
  and `sse` transports (never `StreamableClientTransport.OAuthHandler`). It
  handles cold stored-token attachment, bounded refresh on 401, terminal typed
  errors, 403 insufficient-scope recording without retry, all requests
  including standalone GET/DELETE, and redirect stripping that refuses HTTPS
  downgrades and removes `Authorization` on any origin change. Retries use
  `GetBody` or a bounded buffered body for replayable requests (both SDK
  transports construct POST bodies from bytes readers), close failed response
  bodies before retrying, and never retry a non-replayable request.

The interactive flow is asynchronous from the caller's perspective:
`Begin` performs discovery/registration and returns a flow with an authorize
URL; `Complete` accepts the pasted redirect URL and exchanges the code. No
MCP tool call or RPC handler blocks waiting for a browser.

### Credential store

Root: `<Evener state root>/mcp-oauth/`, where the state root is the host's
`userdirs.DefaultStateRoot()` resolved by the hub before launch-env overlays
and carried explicitly to spawned/resumed daemons and probes, or by the CLI
with its `--state-dir` override. It is deliberately not `HubStateRoot` and not
`EVENER_STATE_DIR`; a project launch layer's `XDG_STATE_HOME` cannot redirect
the daemon's store. The hub carries the resolved store root (or resolved
default state root) as a hub-owned child input pinned outside the launch env
overlay. Sandbox host facts receive that root independently of the child's
post-overlay `XDG_STATE_HOME`, and sandbox masking covers `mcp-oauth` under
both roots, so sandboxed sessions and file tools cannot read tokens, client
secrets, or registration tokens.

Layout:

- `tokens/<endpoint-key>/<credential-key>.json`: one credential record per
  `(issuer, canonical MCP endpoint URI)`. `<endpoint-key>` is the SHA-256 hex
  digest of the canonical endpoint URI; `<credential-key>` is the SHA-256 hex
  digest of the length-delimited issuer and endpoint strings. Filenames are
  never derived from server names or URL path text. An endpoint lookup lists
  `tokens/<endpoint-key>/`, which works offline and before the issuer is known
  (for status, logout, and credential fingerprints); exact token selection
  still validates the issuer and protected-resource metadata before using a
  record. The protected-resource metadata's `resource` value is stored in the
  record and can differ from the endpoint (for example the origin-root URL
  accepted from the root well-known candidate); it is the value sent as the
  OAuth `resource` parameter, separate from the endpoint index. Records
  survive server rename and configuration-layer changes that resolve to the
  same endpoint and issuer.
- `clients/<key>.json`: client registration with an explicit `source`
  (`manual` or `dcr`). Dynamic registrations are keyed by `(issuer, redirect
  URI)` and reused across endpoints at that issuer; manual registrations are
  keyed by `(issuer, canonical MCP endpoint, redirect URI)`, so one issuer can
  hold different manual clients per endpoint. Pre-registered clients supplied
  by config are read from config and not copied here.
- `challenges/<endpoint-key>.json`: an expiring, non-secret observation made
  by a daemon or probe that saw a 401/403 challenge outside a login flow,
  bound to the canonical endpoint and resolved config fingerprint. It holds
  the challenge's `resource_metadata` URL when present, the authoritative
  challenge scopes, any required scopes from a 403, and a timestamp. It holds
  no token or client secret. Login reads and revalidates a live record against
  the current endpoint and configuration; it never replays a tool invocation
  to reproduce a challenge.
- `locks/`: advisory lock files for per-credential refresh and for dynamic and
  manual client registration.

All directories are `0700` and files are written `0600` through
`execsupport/fsatomic.Write`. Reads reject records whose permissions allow
group or world access rather than using them, with an actionable diagnostic.
Short local writes take an OS advisory lock (the Linux/Darwin `flock` pattern
used by `auth/openai`); locks held across network I/O use the context-aware
acquisition described below. A non-Unix build-tag stub matches that package's
Windows cross-vet behaviour.

Token record contents (versioned JSON): issuer, canonical endpoint, validated
protected-resource `resource` value, token endpoint, revocation endpoint when
advertised, client ID and client registration reference (including redirect
URI and whether a cached/manual client is used), requested scopes, granted
scopes, pending required scopes, a sign-in generation counter and any
persistent denied-scope set tied to that generation, access token, refresh
token when issued, token type, expiry time when the server provides
`expires_in` (absent means unknown expiry, not invalid), and a state field
(`ok`, `refresh_pending`, or `reauth_required`). A non-empty
pending-required-scopes list marks a step-up need without invalidating the
currently granted token; only `reauth_required` (or an unresolved
`refresh_pending` as described below) makes the record unusable.
Client registration records hold issuer, `source` (`manual` or `dcr`), client
ID, optional client secret, redirect URI, negotiated token and revocation
authentication methods, granted grant/response types, optional registration
access token/URI and expiry, and client-secret expiry when supplied. Secrets
are never logged or returned by status RPCs.

**Keying and identity.** Records are indexed by the issuer and canonical
endpoint, never the configured server name. Before sending a bearer token the
client resolves the protected-resource metadata to learn the authoritative
issuer and `resource`; it selects the exact `(issuer, endpoint)` record and
verifies the record's stored `resource` matches the validated PRM value. A
token recorded for a different resource value is not used. It does not guess a
token from an arbitrary endpoint record. A configured pre-registered client ID
that differs from a stored record's client ID makes the stored record unusable
until the user signs in again under that client. Token lookup is scoped to the
exact origin of the MCP endpoint, the matching issuer, and the validated
resource; a token is never offered to another origin, issuer, or resource.

**Locking and refresh rotation.** Store-wide operations take a brief lock.
A refresh takes a per-record lock across the token-endpoint call and the
write, so two daemons on one host cannot both spend a rotating refresh token.
Any lock held across network I/O must be acquired with a context-aware loop
(`LOCK_EX|LOCK_NB` with bounded backoff observing `ctx.Done()`, plus a finite
lock deadline); the blocking `syscall.Flock(LOCK_EX)` pattern in
`auth/openai/storage_lock.go` is only suitable for short local writes, not a
refresh held across the network. The refresh HTTP request also uses its own
finite timeout independent of the caller's or SDK connection's context. A
caller or probe timeout does not cancel a refresh rotation already dispatched
on the wire or mark the record `reauth_required`; the caller may return
`unreachable` while the refresh settles on its own timeout.

`locks/` also holds client registration locks. Dynamic registrations use a
per-issuer lock keyed by `(issuer, redirect URI)`, preserving issuer-and-
callback reuse; manual registrations use a lock keyed by `(issuer, canonical
MCP endpoint, redirect URI)`. Client cache lookups, expired registration
deletion, client registration, and `SaveClient` run under the matching lock so
concurrent logins cannot double-register or clobber a confidential client
secret. Challenge-record read-modify-write and login/logout challenge clearing
also take a per-endpoint challenge lock, so concurrent 401/403 updates cannot
lose merged scopes or metadata.

After acquiring the lock, the refresher re-reads the record; only a same-sign-in
newer record that is still unexpired is reused without refreshing; otherwise it
refreshes the newer record's refresh token. A change in sign-in identity or
generation is a different account, not a rotation, and returns a typed
re-authentication result without reusing, refreshing, or replaying under the
new account's token. Before dispatching the refresh request, write and fsync the old
record with state `refresh_pending`. On success atomically replace it with the
new tokens and restore `ok`; if the response omits `refresh_token`, retain the
previously stored refresh token; if the request is definitely unsent (failure
before any bytes reach the server), restore `ok`. If the outcome is ambiguous,
an endpoint rejection such as `invalid_grant`/`invalid_client` occurs, or a
holder leaves `refresh_pending` behind after a crash or a write failure before
publication, the next lock holder marks it `reauth_required` and requires
sign-in. A write that returns `fsatomic.ErrPublished` is not a failed
publication: the new record is already visible and is treated as live (surface
only a durability warning), never overwritten with `reauth_required`.

Reader semantics for `refresh_pending` are explicit. A status/overview reader
that does not send the token probes the per-record lock non-blockingly: if the
lock is free and the record is still `refresh_pending`, it reports
`reauth_required` for an interrupted rotation and may atomically mark it; if
the lock is held, it reports refresh in progress. A session or probe that
needs a token acquires the per-record lock under its finite context deadline;
after acquisition it re-reads the record and either uses the newer `ok` token
or, if it still sees `refresh_pending`, transitions it to `reauth_required`
and fails auth. Never reuse an old refresh token from an interrupted rotation.
Refresh requests include `resource`, the negotiated client authentication, and
any permitted scope; grant failures never register a new client. Login
completion, logout, and every `pending_required_scopes` update take the same
per-record lock, re-read the latest record, merge fields, and write atomically
so a 403 scope update cannot overwrite rotated tokens and a refresh cannot
drop pending scopes. An unpresented stored token is never modified by a cold
anonymous 403 challenge.

**Logout and stale records.** Per-server logout deletes every token record
under that canonical endpoint's directory under the record lock and removes
that endpoint's challenge record. Absence is idempotent success; a local lock
or deletion failure is reported as an error and never reported as signed out.
If a record knows a revocation endpoint, logout attempts a bounded best-effort
revocation of the refresh token first using the endpoint's negotiated
revocation authentication method; a revocation failure returns a separate
sanitized warning after local credentials are removed and does not keep local
credentials. Per-server logout leaves cached client registrations for
reuse. Removing a server from configuration does not delete its stored
credential. Logout also removes leftover atomic-write temp files for deleted
records, challenges, and clients, so a crash cannot leave credential or
client-secret material behind after sign-out. `evener mcp logout --all`
deletes all token records, all challenge records, and all cached client
registrations (including stored client secrets and registration tokens), with
the same local-failure and best-effort revocation contract.

### Configuration

Existing server entries need no OAuth configuration. For an `http` or `sse`
server whose `headers` do not contain `Authorization` (case-insensitive) and
whose URL carries no userinfo credentials, Evener is OAuth-eligible. A cold
connection first makes the actual MCP handshake without an `Authorization`
header, including on existing non-loopback HTTP servers; the HTTPS-or-loopback
restriction applies when attaching a bearer token or making OAuth/metadata
requests, not to the anonymous handshake. If the server answers, no token is
needed and no metadata request is required. A 401, or a 403 carrying a Bearer
step-up challenge (`error` absent or `insufficient_scope`, with `scope`),
enters the auth state machine: parse the `WWW-Authenticate` challenge and use
its `resource_metadata` URL when present; only when that parameter is absent
fall back to the well-known protected-resource metadata URLs, path-rooted
before root. Any other 403 (plain 403, non-Bearer challenge, or Bearer
non-step-up error) passes through to the caller unchanged without PRM
discovery or `needs_auth`. Do not preflight a well-known metadata request
ahead of the endpoint: challenge metadata and challenge scope are
authoritative, and an unavailable optional metadata route must not break an
anonymous handshake.

Once the issuer and resource are validated, Evener reads the matching
`(issuer, endpoint)` token record (if any), verifies its stored resource value
matches, and retries with the token. With no usable record it records what
sign-in is needed: the canonical endpoint, config fingerprint, challenge
`resource_metadata` URL, and required scopes go into the endpoint's expiring
challenge record. A connect or probe never starts interactive sign-in or
client registration; a network failure while resolving metadata is a transient
`unreachable` failure, not an auth refusal. Login start reads and validates a live challenge record for the
endpoint before probing or falling back. When no live challenge exists,
login start makes one anonymous probe appropriate to the transport (`GET`
with SSE accept for legacy SSE; minimal MCP `initialize` POST for HTTP),
including configured non-Authorization static headers, to capture a
`WWW-Authenticate` challenge; an unreachable or non-challenge response falls
back to the well-known metadata URLs without sending credentials. A login
never replays a tool invocation or sends bearer credentials during discovery.

An explicit `Authorization` header keeps today's static-header behaviour and
disables automatic OAuth. Combining an `Authorization` header with an `oauth`
object is invalid configuration rather than a silent precedence choice.

Optional per-server fields:

```json
"oauth": {
  "clientId": "...",
  "clientSecret": "...",
  "clientMetadataUrl": "https://example.test/client.json",
  "redirectUri": "http://127.0.0.1:18901/mcp-oauth/callback",
  "scopes": ["files:read"]
}
```

- `clientId` and optional `clientSecret` are pre-registered client
  credentials. `clientSecret` may be omitted for a public client and is
  invalid without `clientId`.
- `clientMetadataUrl` is an HTTPS URL for a Client ID Metadata Document; it
  is mutually exclusive with both `clientId` and `clientSecret`. The URL must
  contain a path component and must not contain single-dot or double-dot path
  segments, a fragment, or userinfo.
- `redirectUri` overrides the default redirect URI for a pre-registered client
  or metadata document. It must be HTTPS or an HTTP loopback URI, contain no
  fragment or userinfo, and match what the authorization server registered.
- `scopes` requests those scopes at login according to the scope assembly
  rules below.

All new string fields go through the existing expression expansion and
per-layer authorization mechanism used for `headers`: `$VAR`, `${VAR}`, and
defaults work; untrusted project/plugin layers keep their existing restriction
on introducing secret expansions and never execute `$(command)`.
`ValidateServerJSON` checks only static JSON shape and mutual exclusions
before expression expansion: `oauth` is rejected on stdio or with an
`Authorization` header, `clientSecret` requires `clientId`, and
`clientMetadataUrl` excludes both client fields. URL scheme, path, dot-segment,
and loopback checks run after `${VAR}` expansion in configuration conversion so
valid expressions are not rejected before expansion.
`hostprovision.MCPServerWireDigest` must scrub `oauth.clientSecret` and secret
URL parts in `oauth.clientMetadataUrl` and `oauth.redirectUri`, so provisioning
wire digests cannot become offline dictionary oracles and
`MCPServerDigestRedacted` detects those credentials.

The default redirect URI is a constant loopback HTTP URI
(`http://127.0.0.1:18901/mcp-oauth/callback`). Nothing listens there: it is
registered for the flow, the browser lands on it after authorization, and the
user copies and pastes that URL back to Settings or the CLI. Use of a loopback
redirect without a listener follows the hub's existing provider OAuth
fallback; PKCE ensures a code captured by some other local process cannot be
exchanged, and the flow's `state` binds the redirect to the originating flow.
For authorization-server mix-up defense, a DCR flow against an authorization
server that does not support RFC 9207 issuer identification registers an
issuer-specific callback path under that loopback base (for example
`.../callback/<issuer-key>`), still with no listener. Pre-registered or CIMD
flows cannot derive an issuer-specific redirect URI, so they require issuer
identification and are refused when the server cannot provide it.

### Discovery and authorization protocol

When a server responds 401 or 403 Bearer:

1. Parse every `WWW-Authenticate` challenge with Evener's lenient RFC 9110
   parser. Skip malformed or non-Bearer challenges (for example a co-resident
   `Negotiate <token68>`) instead of dropping a valid Bearer challenge; allow
   empty quoted values and count backslash escapes correctly. For 401, read
   `resource_metadata`, `scope`, `error`, and `error_description` from the
   Bearer challenge. A 403 with a Bearer challenge carrying `scope` is an
   insufficient-scope challenge when `error` is `insufficient_scope` or
   absent; a different `error` is not treated as step-up.
2. Canonicalize the configured MCP endpoint once: lowercase scheme and host,
   remove a default port, remove fragment and userinfo, normalize an empty
   path, and omit a trailing slash unless it is semantically part of the
   endpoint. If a `resource_metadata` URL is present, use it. Otherwise request
   the protected-resource metadata well-known URIs in this order: the URI
   rooted at the MCP endpoint path, then the root
   `/.well-known/oauth-protected-resource`. Track the exact expected resource
   identifier for each candidate:
   - challenge-supplied metadata from a non-root URL must return `resource`
     identical to the canonical configured MCP endpoint URI;
   - challenge-supplied metadata when the `resource_metadata` URL is exactly
     the origin-root well-known URI may return `resource` identical to either
     the canonical configured endpoint URI or the origin-root URI;
   - path-rooted well-known metadata must return `resource` identical to the
     canonical endpoint URI used to construct it;
   - root well-known metadata must return `resource` identical to the
     origin-root URI used to construct it (per RFC 9728 section 3.3).
   Compare the returned `resource` string after JSON unescaping code point for
   code point, with no Unicode normalization, path generalization, ancestor
   prefix, or rewriting of scheme, port, or host. Reject metadata whose
   `resource` is not identical to the applicable expected identifier. Legacy
   SSE message POSTs to a session-scoped URL (`...?sessionid=...` or a
   transport message endpoint) validate challenge metadata against the
   canonical configured SSE endpoint URI, never the ephemeral session URL.
   Take `authorization_servers` from the metadata. For login, try an explicit
   `issuer` or continuation issuer first, then the issuer of a compatible stored
   record for this endpoint (preferring one with pending required scopes), then
   the first advertised issuer whose metadata validates and advertises PKCE;
   if its client registration needs user input, return `clientRequired` for
   that issuer with an expiring continuation; if its metadata or registration
   fails terminally, try the next and report the aggregate failure if none
   succeeds. Pin the selected issuer to the flow, and verify it is still
   advertised at completion.
3. Implement authorization-server metadata URL construction and validation
   directly (do not rely on the SDK helpers, which mishandle trailing-slash
   root issuers, permit loopback HTTP, omit revocation endpoints, and only
   test for a non-empty PKCE list). Support both RFC 8414 and OIDC Discovery,
   path and root forms, in the order required by the MCP specification.
   Normalize an issuer path of `/` as the root path. Verify the returned
   issuer exactly matches the expected issuer. Require all authorization
   server endpoints, including authorization, token, registration, metadata,
   introspection when present, and revocation endpoints, to use HTTPS. Require
   `code_challenge_methods_supported` to contain `S256`; refuse to proceed if
   the field is absent, contains only `plain`, or lacks `S256`. Parse
   `authorization_response_iss_parameter_supported` and revocation endpoint
   authentication methods from the metadata.
4. Require HTTPS for MCP endpoints that receive bearer tokens (the exception is
   an HTTP loopback MCP endpoint on the same machine), for all authorization
   server endpoints, metadata URLs, registration endpoints, and non-loopback
   redirect URIs. An HTTP loopback Protected Resource Metadata URL is permitted
   only when the configured MCP endpoint itself is HTTP loopback and the
   metadata URL shares that loopback origin. A loopback HTTP MCP endpoint is an
   explicit extension of RFC 9728's HTTPS resource-identifier profile and uses
   exact comparison against its HTTP identifier. Reject credentials or
   mismatched issuers returned by unexpected redirects and any HTTPS-to-HTTP
   redirect downgrade.
5. Use the validated protected-resource metadata's `resource` value as the
   OAuth `resource` parameter on the authorization and token requests, as RFC
   8707 requires; for root-well-known fallback this may be the origin-root URL
   while path-rooted and non-root challenge metadata use the endpoint URL. Do
   not send a normalized version that differs from the string that passed
   validation.

On a non-interactive connect or probe, after validating the advertised
`authorization_servers`, prefer the first in advertised order that has a
compatible usable stored record for this endpoint (matching issuer and
validated resource). When none is usable, prefer the issuer of a compatible
stored record for this endpoint (for example an expired or `reauth_required`
record) when reporting the sign-in requirement and issuer display; otherwise
choose the first metadata-valid issuer. Write the endpoint challenge record
when the 401/403 supplied one, and refresh it even when a cold attach with a
stored token succeeds so header-only PRM metadata and authoritative scopes
remain available for later step-up. Status and overview selection excludes
records that fail configured-client matching and chooses deterministically by
newest sign-in generation, then state, then issuer lexical order. This keeps a
login completed under a second issuer from being masked by an unusable first
issuer on later connects, and bridges a challenge observed only by a session
daemon to a separate hub or CLI login.

Client registration follows the MCP priority order:

1. Pre-registered client information from `oauth.clientId` /
   `oauth.clientSecret` or a cached manual registration (`source == manual`)
   stored by an earlier login. Config-supplied credentials are authoritative:
   if the authorization server rejects them (`invalid_client`), login fails
   with a configuration error instead of silently falling back to dynamic
   registration. A rejected cached manual client deletes that cached record
   under the lock and returns `clientRequired` again so a fresh flow prompts
   the user. Cached DCR registrations are not considered at this step.
2. A configured HTTPS `oauth.clientMetadataUrl` when the authorization server
   advertises `client_id_metadata_document_supported`. The URL must use HTTPS,
   contain a path component, and have no single-dot or double-dot path
   segments, fragment, or userinfo. The authorization server fetches the
   metadata document; Evener does not require the session host to fetch its
   own public URL, and any local fetch is best-effort validation that cannot
   block login. When a document is inspected, require `client_id` to match the
   document URL exactly, require `client_name` and `redirect_uris` containing
   this flow's redirect URI, apply RFC 7591 defaults when `grant_types` or
   `response_types` are omitted, and require `token_endpoint_auth_method` to be
   `none` or absent; reject symmetric secret methods and unsupported
   `private_key_jwt`. If the resolved grant types omit `refresh_token`, operate
   without refresh and require sign-in on expiry. The URL is used as
   `client_id`. If CIMD was configured but the server does not advertise it or
   rejects it, login fails rather than falling through to dynamic registration.
3. Dynamic Client Registration through `registration_endpoint` using Evener's
   bounded RFC 7591/7592 implementation after validating the endpoint uses
   HTTPS. Register Evener's exact redirect URI (issuer-specific for DCR when
   the server lacks issuer identification), explicitly request
   `grant_types: ["authorization_code", "refresh_token"]`,
   `response_types: ["code"]`, and a public client
   (`token_endpoint_auth_method: "none"`) unless the server's metadata requires
   a confidential method. Parse and validate the response with capped reads
   and sanitized errors: require `client_id`, require the exact requested
   redirect URI in returned `redirect_uris`, require returned URLs to be HTTPS
   or loopback, and retain `registration_access_token`,
   `registration_client_uri`, `client_secret`, `client_secret_expires_at`,
   returned grant/response types (with RFC 7591 defaults), and the returned
   `token_endpoint_auth_method`. The returned client-specific authentication
   method is authoritative over global metadata preference; never choose
   `client_secret_basic` when registration returned `client_secret_post`. Cache
   the registration with `source == "dcr"` per `(issuer, redirect URI)` and
   reuse it. If a cached DCR client's `client_secret_expires_at` is non-zero
   and in the past, evict and re-register during login; during refresh an
   expired secret transitions to `reauth_required` rather than being sent. If
   a cached DCR registration is rejected at code exchange with `invalid_client`,
   the authorization code is already bound to the old client: clear the cached
   registration, consume the flow, and return a restart outcome so a fresh
   login can register once. Refresh never registers a new client. If returned
   `grant_types` omit `refresh_token`, continue with `authorization_code` and
   require sign-in when the token expires rather than registering again; if
   returned grant/response types do not support `authorization_code`/`code` or
   the returned authentication method is unsupported, return a typed
   `clientRequired` or configuration failure and do not loop through fresh
   registrations. Revocation authentication is negotiated separately from
   `revocation_endpoint_auth_methods_supported`: public clients use `none` with
   `client_id`, confidential clients default to `client_secret_basic` when the
   list is absent, and an unsupported revocation method yields a sanitized
   logout warning without blocking local sign-out.
4. If none applies, `login` returns a typed `clientRequired` result with the
   issuer and scopes. Settings and the CLI ask the user for client ID and
   optional client secret, and the retry presents the clientRequired
   continuation. The successful token exchange stores that manual registration
   with `source == "manual"` under the lock. Secrets entered this way are
   write-only in the UI and read from a prompt/stdin in the CLI, not from a
   command-line argument.

Authorization requests use the authorization-code flow with PKCE `S256`, a
random `state`, exact redirect URI, `client_id`, requested scopes, and
`resource`. Each flow binds its issuer, redirect URI, and state before
returning the authorize URL. OAuth 2.1 section 7.14 authorization-server
mix-up defense is mandatory: when the authorization server advertises
`authorization_response_iss_parameter_supported` or returns `iss`, completion
requires the RFC 9207 `iss` parameter and an exact match to the selected
issuer; when issuer identification is unavailable, DCR registers and uses a
distinct issuer-specific redirect URI, and a pre-registered or CIMD flow, which
cannot derive an issuer-specific redirect URI, is refused rather than sharing
one redirect URI across issuers without issuer identification.

Code exchange sends `grant_type=authorization_code`, the code, exact redirect
URI, PKCE verifier, `resource`, and client authentication; a public client
also sends `client_id` with `none`. Refresh sends
`grant_type=refresh_token`, the refresh token, any permitted scope, `resource`,
and client authentication; it has no authorization redirect, state, or PKCE
verifier. Confidential client authentication uses the method returned for that
client registration or advertised for that endpoint (preferring
`client_secret_basic`, using `client_secret_post` only when that is the
negotiated method); public clients use `none` with PKCE and `client_id`.
Revocation uses its own negotiated authentication method. Tokens are stored
only after the response is validated as a bearer token. `expires_in` is
optional: when absent, record expiry as unknown and use the token until a 401
triggers the bounded refresh path rather than rejecting the response. If a
refresh response omits `refresh_token`, retain the previously stored refresh
token. `id_token` is not needed and is not persisted.

Scope handling:

- A `scope` in a runtime 401 challenge is authoritative for that request.
  Without a challenge scope, use configured `oauth.scopes`; without that, use
  all scopes from protected-resource metadata's `scopes_supported`; otherwise
  omit scope.
- Login scope assembly is separate from a runtime request's 401 authority. A
  fresh login uses explicit login scopes (`params.scopes` / `--scope`) when
  supplied, unioned with a live 401 challenge scope so the challenge stays
  satisfiable. With no explicit scopes it starts from the live 401 challenge
  scope, else configured `oauth.scopes`, else all PRM `scopes_supported`, else
  omits scope. A step-up or re-login requests the deduplicated union of
  explicit login scopes, scopes from the live challenge record or stored
  pending scopes, and previously requested, granted, and required scopes.
  Explicit scopes never drop required, pending, or previously granted step-up
  scopes. The record's requested scopes hold that union.
- A 403 with a Bearer challenge whose `error` is `insufficient_scope` or absent
  and which carries a `scope` parameter records the required scopes in the
  record's pending-required-scopes field under the record lock without
  invalidating the currently granted token. The tool call that hit the refusal
  fails with a typed auth-required error; other calls within the granted
  scopes continue normally. A 403 during the initial connection/handshake
  prevents initialisation and makes that connection `needs_auth` with required
  scopes. The user re-authorises through Settings or the CLI with the union
  above. A successful sign-in replaces the requested/granted scopes, increments
  the sign-in generation, clears the persistent denied-scope state, and clears
  the pending list when the new grant covers it (or when the token response
  omits `scope`, meaning the requested scopes were granted). If the server
  still returns 403 for a scope set that was already included in the current
  sign-in's requested scopes, record a persistent denied-scope set tied to the
  current sign-in generation; daemons surface that as a persistent auth
  failure for the scope set without retrying until a new sign-in changes the
  generation. Never retry or loop on 403 automatically.

### Flow lifecycle and completion

A login flow records the resolved server name and discovery `cwd`, canonical
endpoint, validated `resource`, selected issuer, client registration source and
redirect URI, whether issuer identification is required, requested scopes,
config fingerprint, and the PKCE verifier and OAuth state. Only the flow ID,
authorize URL, redirect URI, and non-secret registration-required details leave
the host. When registration needs user input before a flow exists, the host
retains an expiring continuation record bound to the resolved endpoint, config
fingerprint, selected issuer, redirect URI, and scopes; the opaque continuation
ID is returned to the caller and required to retry login after the user enters
client information.

Flows and continuations live in memory on the serving host, expire after 15
minutes (`hubAuthFlowTTL`), are swept when a new flow starts, and flows are
one-time after a code exchange attempt. A malformed redirect URL or mismatched
state can be corrected while the flow is still live; an expired flow returns
the same conflict-style refusal as provider login. Completion verifies the
state, exact redirect URI, server config re-resolved at the flow's recorded
`cwd` still pointing to the flow's endpoint/resource, the selected issuer is
still advertised, the authorization response's RFC 9207 `iss` when issuer
identification was required or returned, and the flow's expiration before
exchanging. PKCE verifiers are never persisted. CLI flows use the same engine
and TTL in process; exiting the command discards the flow.

Completion outcomes are explicit:

- Success stores the token and returns `{name}`.
- State/redirect parse errors are refusals while the flow remains live; expiry
  returns an AppWire Conflict refusal with the flow discarded.
- A wrong or missing issuer identifier on a response that required issuer
  identification consumes the flow and is refused without exchange.
- A changed endpoint/resource/issuer/config fingerprint consumes the flow and
  returns a success response with `restart: true` so the UI/CLI starts a fresh
  login.
- If a user-entered client is rejected with `invalid_client` at code exchange,
  the code is bound to the original client; delete that cached manual client
  record under the lock, consume the flow, and return
  `{name, restart: true, clientRequired: true, continuation}` so the user
  re-enters client information for a fresh flow at the same issuer. A cached
  DCR client rejected with `invalid_client` clears the cached registration and
  returns `restart: true` for a fresh flow that may register once. Never try to
  reuse an old authorization code with a replacement client.

An authorization-server redirect containing `error` (such as `access_denied`)
is completed as a user-facing failure without attempting a token exchange.

### Session runtime and probe

- `agent/mcpconfig.ServerConfig` gains the optional OAuth configuration and
  a derived eligibility check. `agent/internal/mcphttp` accepts the shared
  authenticator from both the manager and probe. Static headers remain scoped
  to the endpoint origin by the existing round tripper; bearer injection uses
  the same origin scope and is never added on a cross-origin redirect. The
  HTTP client redirect policy explicitly removes any `Authorization` header on
  every origin change (scheme, host, or port) and refuses HTTPS-to-HTTP
  downgrades; Go's default redirect header copying can otherwise carry a
  bearer token to a subdomain, another port, or a downgraded scheme.
- The shared origin-scoped request authenticator wraps both `http` and `sse`
  SDK transports; `StreamableClientTransport.OAuthHandler` is not used. It
  runs an explicit bounded auth state machine: (a) cold connect sends the MCP
  request without Authorization; on 401, parse the challenge; with no usable
  token, discover and validate metadata, and if a usable stored token exists
  attach it and retry once, otherwise record the challenge and return typed
  `needs_auth`; a 403 with a Bearer step-up challenge follows (c) and never
  retries; any other 403 passes through unchanged without PRM discovery;
  (b) when a presented token gets 401, perform one bounded refresh and retry
  once with the refreshed
  token; (c) a 403 insufficient-scope challenge records required scopes on the
  presented token's record or the challenge record under the appropriate lock
  and returns a typed auth error without retrying; a cold anonymous 403
  insufficient-scope never retries and never modifies an unpresented stored
  token's pending/denied scopes; (d) no request loops or retries more than
  once after a refresh. A cold connect with an unknown-expiry or revoked
  stored token therefore reaches refresh after the second 401 instead of
  stopping at the SDK hook's one-call limit. Standalone streamable GET and
  DELETE requests, and SSE GET/POST requests, pass through the same wrapper; a
  401 there follows the same bounded refresh/typed-error path and is never
  silently ignored. Auth refusals surface as Evener typed errors
  (`needs_auth`, `reauth_required`, insufficient-scope with scope set) in the
  returned error chain. Callers never depend on the SDK's internal
  `ErrRejected`, and the wrapper does not leave a second 401/403 as a plain
  status-text error.
- Connection lifetimes honor the transport. Each connection owns a cancellable
  lifetime context used by its SDK transport. Connect/initialize is bounded by
  the per-server setup deadline (canceling the lifetime context on timeout),
  but a successful setup returns with that lifetime context live; returning
  from `connectOne` must not cancel the SSE hanging GET stream or the
  streamable connection. Probe setup disables the optional standalone GET, and
  the shared transport wrapper applies finite per-request deadlines to setup
  and DELETE cleanup without imposing a total timeout on healthy streaming
  GET, so setup and cleanup stay within the probe's per-server timeout and do
  not hold an overview past it. Healthy session streams retain their full
  lifetime.
- SDK streamable HTTP fails the connection after a second 401/403 following
  the one retry, and legacy SSE returns an ordinary write error that latches
  the jsonrpc2 connection. Do not rely on the same SDK connection recovering
  after an auth refusal. A live 401 or failed refresh returns the typed
  auth-required error for the refused call without replaying it, marks the
  connection `needs_auth`, and preserves existing tool registrations. When the
  endpoint credential fingerprint changes, replace the SDK session/transport
  with a fresh dial/initialize before the next call; replacing or failing to
  replace closes the old session, cancels its lifetime context, and detaches
  its auth observer so a logged-out token or stream is never sent or observed
  again. A 403 insufficient_scope fails only the refused call and records
  pending scopes; if the SDK connection was latched (legacy SSE or a terminal
  SDK failure), replace it before the next call even with the same still-valid
  token so calls within the granted scopes continue. Auth-driven replacement
  bypasses ordinary reconnect backoff only for its first attempt; a failed
  replacement dial consumes the fingerprint change or otherwise honors
  `backoffUntil`, so a server still down is not redialed on every call/round.
  Calls on a latched `needs_auth` connection whose credential fingerprint is
  unchanged return the cached auth error without touching the closed session
  or demoting status to `degraded`. Manager tool definitions include tools already registered for
  connections whose later call marked `needs_auth` or latched, so another
  server's recovery cannot drop them from the session's MCP tool surface or
  Hybrid run_code partition; connect-stage failures and register-time failures
  still contribute no tools. A successful call clears `needs_auth` and the last
  error and restores `connected`. A session does not unregister tools that
  already exist.
- `mcpprobe.Result` and session MCP diagnostics gain the status `needs_auth`
  (alongside `available`/`unreachable`/`missing` in the probe and
  `connected`/`degraded`/`failed` in a session). An unrecoverable connect-time
  auth failure maps to `needs_auth`, with a non-secret error identifying the
  server/issuer and, when known, required scopes. Existing per-server timeouts
  still bound discovery, refresh, setup, and cleanup during startup and
  probing; interactive sign-in happens outside those paths. The probe keeps
  its existing bounded per-server timeout (3 seconds today), never starts an
  interactive flow, maps a timeout before a decisive auth outcome to
  `unreachable` (transient), and maps an explicit auth refusal or missing
  usable token to `needs_auth`. A probe timeout during an in-flight refresh
  returns `unreachable` without canceling a dispatched rotation or marking the
  credential `reauth_required`. The probe only initializes the MCP session: a
  server that permits anonymous initialize but challenges `tools/list` or a
  tool call is detected by the session manager, writes the endpoint challenge
  record, and maps to `needs_auth`/pending scopes there; Settings still offers
  proactive sign-in on an eligible unsigned row even while its probe reads
  `available`. Probe and session diagnostics retain required scope names when
  the auth refusal carries them. Overview, status, and Settings surface
  persisted denied scope sets distinctly from grantable pending scopes.
- A server that needs auth at initial connect registers no tools and is
  retried at round boundaries like other failed servers. Its backoff is
  bypassed when the endpoint credential directory's fingerprint (token records,
  challenge record, and metadata under the endpoint's store entries) changed
  since the failed attempt, so signing in is picked up at the next round rather
  than waiting out the backoff window. When a retry connects, existing recovery
  notices and tool-registration rules apply.

### Hub RPCs and notifications

Wire method names extend the previously reserved Codex-compatible shape:

- `evener/mcp/overview`: host-scoped read used by Settings. Params
  `{cwd?}`; response `SettingsMCPOverview` with each server entry carrying
  optional OAuth status (eligible, state, granted/required scopes, issuer
  display name), an opaque `endpointFingerprint` bound to the resolved
  canonical endpoint and configuration, and any pending/challenge-derived
  scope state. The handler runs the shared server resolver (below) and probe
  on the selected host. The existing
  `evener/settings/overview.mcpDiscovered` field stays for mobile/iOS read-only
  consumers and shares the overview/probe implementation.
- `mcpServer/oauth/login`: params `{name, cwd?, clientId?, clientSecret?,
  scopes?, expectedEndpointFingerprint?, issuer?, continuation?}`; response
  `{name, authUrl?, flowId?, redirectUri?, clientRequired?, continuation?,
  issuer?, resource?, scopes?}`. When client registration is required,
  `clientRequired` is true, no flow exists yet, and `continuation` is an
  opaque expiring handle that retries the same endpoint, configuration,
  issuer, and scopes. Login reads and validates the endpoint challenge record
  before probing or falling back, and an explicit `issuer`/`continuation`
  must still be advertised; a changed endpoint configuration or continuation
  returns a fresh discovery/restart outcome. A mutation started from an
  overview row presents its `expectedEndpointFingerprint` and is refused if
  the name now resolves to a different endpoint.
- `mcpServer/oauth/complete`: params `{name, flowId, redirectUrl}`; response
  `{name, restart?, clientRequired?, continuation?}`. Validation/exchange
  failures use normal AppWire refusals; the error text is sanitized.
  Completion re-resolves the server at the `cwd` recorded with the flow. A
  changed config/resource/issuer, wrong or missing required issuer identifier,
  or rejected cached registration is handled as detailed in the flow lifecycle.
- `mcpServer/oauth/logout`: params `{name, cwd?, expectedEndpointFingerprint?}`;
  response `{removed, warning?}`. A stale expected fingerprint is refused
  before revocation or deletion; local deletion errors are AppWire refusals,
  and a revocation failure returns success with a sanitized warning.
- Notification `mcpServer/oauthLogin/completed`: reserved payload `{name,
  success, error?}`. Emitted after a login completion attempt and broadcast to
  clients; the Settings pane refreshes the host overview on it. Logout RPC
  completion refreshes the requesting pane.

Overview, login, logout, and CLI resolution share one server-adapter core
covering user-global, project/launch-config files, and plugin MCP configs from
the effective plugin selection with the same `plugin_<name>_<server>`
namespacing and merge precedence as `Session.initMCP`. The core has two
resolution scopes:

- Host/directory resolution (hub overview/login/logout and default CLI use)
  covers trusted host and directory layers visible to the hub and the
  effective plugin selection in launch configuration. It cannot see
  per-session CLI flags (`--mcp`, `--mcp-config`, `--plugin-dir`,
  `--plugin-root`, `--enabled-plugins`) because those are launch inputs, not
  directory state. Settings therefore covers host/directory and launch-config
  configured servers; launch-only servers are managed with `evener mcp` using
  the same flags as `evener run`/`serve`.
- CLI resolution accepts `--dir`, `--mcp-config`, `--mcp`, `--plugin-dir`,
  `--plugin-root`, and `--enabled-plugins` alongside the shared resolver, so
  it can resolve launch-only servers.

Plugin MCP configs are parsed env-aware with the same launch-environment and
trust policy as sessions; untrusted plugin configs must not expand against
hub ambient `os.Environ()`. Resolver operations (overview, status, login, and
logout) use a read-only plugin preview that does not materialize bundled
plugins or mutate the plugin store. The resolver includes plugin configs for
overview, RPC lookup, and CLI, makes a plugin-only server addressable for
sign-in, and gives an explicit config layer that overrides it the same
precedence as in a session. RPCs resolve `name` at `cwd` (default: the host
hub's configured discovery directory).
Mutations from an overview row require its `endpointFingerprint` and refuse a
stale row whose name now resolves to a different endpoint. A
missing/stdio/static-header server is refused. The new methods, notification,
and types are registered in the AppWire protocol catalog and generated
clients/docs are refreshed through `make generate`.

### Remote hosts

All four host-scoped methods above are added to the exact
`appwire/host_request.go` forwarding allowlist. `evener/mcp/overview` is a
read-only forwarded method; `mcpServer/oauth/login`,
`mcpServer/oauth/complete`, and `mcpServer/oauth/logout` are non-idempotent
mutations and must be added to `remoteHostAdminMutationMethods` in
`cmd/evener-hub/app_host_admin.go` alongside the provider auth login/logout
methods, so a lost transport reply reports an unknown mutation outcome rather
than inviting a retry of a code exchange or logout.
`mcpServer/oauthLogin/completed` is added to the host-owned config
notifications relayed through `evener/host/notification`. The controller's
Settings pane uses the existing `hostRequest` helper and selected host
context; it never reads a remote host's credential store and never sees a
token.

The target host hub performs metadata discovery, DCR, code exchange, refresh,
and storage using HTTP clients running on that host. Challenge records,
flows, and registration continuations stay on the target host; only opaque
fingerprints and continuation IDs cross the forwarding boundary. This is
required both for network reachability of host-local MCP servers and for
keeping tokens on the host where the session daemon will use them. If the host
is detached, login calls fail like other forwarded host requests; an in-flight
flow or continuation on the target host expires on its normal TTL.

### CLI

Add an `evener mcp` command group following the existing
`evener github-copilot` command style. Its resolver accepts the directory,
MCP-config, and plugin-selection flags described above:

- `evener mcp status` uses the shared CLI resolver (including plugin MCP
  configs with the same launch-environment trust policy as sessions) for the
  current directory and supplied `--mcp-config`/`--mcp`/plugin flags, and
  reports each server's probe/auth state from the shared store, including
  `reauth_required`, refresh in progress, and pending required scopes. Rows
  are space-separated `key=value` fields; the `name` value is URL
  query-escaped so names containing whitespace or control characters remain
  one token and decode with query unescaping, while ordinary names stay
  unchanged.
- `evener mcp login <server>` uses the same resolver, reads any live challenge
  record, prefers the issuer of a pending/usable stored record for step-up,
  runs discovery and registration, prints and flushes the authorize URL,
  optionally opens a browser unless `--no-browser`, then reads the redirect URL
  from stdin as one line even when stdin is a pipe. When stdin is a terminal,
  a malformed or mismatched redirect URL leaves the flow live and reprompts
  for the redirect URL; piped stdin fails on the first invalid line. There is
  no `--redirect-url` flag: a callback URL cannot be known before this
  invocation creates its random state and PKCE verifier, and flows are not
  persisted across invocations. A subprocess can read the printed URL,
  complete browser authorization, and write the redirect URL to stdin; EOF
  without a URL fails cleanly rather than hanging. It accepts `--client-id`,
  prompts/reads a client secret without echoing it, keeps the registration
  continuation in process across that prompt, supports `--scope` using the
  login scope assembly rules, and uses the same `--dir` and `--state-dir`
  conventions as the existing auth commands.
- `evener mcp logout <server>` removes every token record and the challenge
  record for that server's canonical endpoint and leaves cached client
  registrations in place. A local deletion error exits non-zero; a revocation
  failure prints a sanitized warning. It works offline because the configured
  endpoint gives the canonical endpoint key; no issuer lookup or server contact
  is required. `evener mcp logout --all` removes all token records, challenge
  records, and cached client registrations (including client secrets) for the
  state root, with the same local-failure and warning contract.

A CLI session never opens a browser during startup or a tool call. When a
server is awaiting sign-in, its diagnostics say so and the user runs
`evener mcp login`. Tokens written by the CLI are immediately available to hub
sessions on the same host, and vice versa.

### Settings UI

The existing MCP section is already host-scoped for its launch-layer editors,
but its discovered block currently skips remote hosts because it uses the
local `evener/settings/overview` read. Remove that local-only gate: the section
reads `evener/mcp/overview` through `hostRequest` for both local and remote
hosts, subscribes its refresh to the selected host (and host-owned
notifications) rather than `LOCAL_HOST`, and shows auth controls only for
OAuth-eligible servers from the host/directory and launch-config resolver
scope. Launch-only servers are documented as CLI-managed. The section passes
an overview row's `endpointFingerprint` with login and logout mutations and
refreshes the row when the hub refuses a stale fingerprint.

- A `needs_auth` server shows a Sign in action; an OAuth-eligible unsigned
  server shows Sign in even when its probe currently reads `available` (a
  server may allow anonymous initialize but challenge tools/list or tool
  calls); a signed-in server shows Sign out; a server with an
  expired/rejected token shows Reconnect; a row with pending required scopes
  shows an action to grant the listed scopes while leaving its already-granted
  tools usable.
- Starting sign-in calls `mcpServer/oauth/login` with the row fingerprint and
  any explicit issuer/scope step-up selection, opens the returned authorize
  URL in a new tab (existing `openInNewTab`), and shows the same redirect-URL
  paste-back editor used by provider sign-in. The paste action calls
  `mcpServer/oauth/complete` and refreshes the overview on the completion
  notification. A `restart: true` result starts a fresh login; when
  `clientRequired` is also true it re-opens the client-info prompt using the
  returned continuation before calling login again.
- A `clientRequired` response shows client ID and optional client secret
  inputs in the existing form widgets, then retries login with those values
  and the continuation; secrets are never rendered back after submission.
- Sign out passes the row fingerprint; a local deletion failure is shown as an
  error, and a successful removal with a revocation warning shows the sanitized
  warning.
- Errors are shown as diagnostics without authorization codes, tokens, or
  client secrets. The UI uses existing widgets and design tokens; no new
  widget or widget prop is introduced.

## Security invariants

- Bearer tokens are sent only in the `Authorization` header to the exact
  configured MCP endpoint origin, over HTTPS (or loopback HTTP), and never in
  query strings, logs, transcripts, diagnostics, browser responses, or
  notifications. Redirects that change scheme, host, or port strip
  `Authorization` and HTTPS-to-HTTP downgrades are refused.
- A token issued by one authorization server is never sent to another
  resource or issuer. Protected-resource metadata `resource` values are
  validated by exact code-point comparison against the expected identifier
  before any token is used, and issuer mix-up protection (RFC 9207 `iss` or
  issuer-specific redirect URIs) binds authorization responses to the pinned
  issuer before any code is exchanged.
- Authorization-server metadata must advertise PKCE `S256`; there is no
  downgrade path. State is verified exactly, flows and continuations expire,
  and an authorization response's required issuer identifier is verified.
- Token, client-registration, challenge, and lock paths are derived from
  hashes, not server names or URL path text. Files are owner-only and writes
  are atomic and durable through the shared atomic-write helper. The credential
  store, including any hub-carried pre-overlay root, is masked from sandboxed
  sessions in every sandbox mode and cannot be read by file tools or shell
  commands. Provisioning digests scrub OAuth client secrets and secret URL
  parts.
- Refresh rotation is serialized across processes with context-aware locks,
  and a durable `refresh_pending` state precedes every refresh dispatch. A
  published-but-not-durable write is treated as live, lock-free readers probe
  the record lock to distinguish active refresh from crashed rotation, and
  403 scope updates take the record lock. Ambiguous, interrupted, or
  failed-publication refresh outcomes never silently discard or duplicate a
  token; the user is asked to reauthorize when the outcome cannot be reconciled
  safely.
- Static headers and OAuth are mutually exclusive per server. Client secrets,
  registration access tokens, and authorization codes never appear in status
  responses, logs, notifications, or browser-persisted state.

## Observability and documentation

- Errors distinguish `needs_auth`, `reauth_required`, pending required
  scopes, and transient network failures so users can tell "sign in again" from
  "server down". Never include raw AS error bodies that may echo codes or
  tokens; include sanitized error codes and descriptions only.
- Update `docs/mcp.md` with the OAuth-eligible configuration, optional `oauth`
  fields, Settings and CLI sign-in/logout, resolver scope and launch-only
  servers, token location and per-endpoint sharing, sandbox masking, statuses,
  static-header precedence, remote-host behaviour, and the
  single-account-per-host limitation. Update `docs/product/subsystems.md` to
  name the host-local credential store, challenge records, and hub/daemon
  ownership, and `docs/product/lifecycles.md` for token refresh/rejection,
  scope step-up, and session recovery. Remove the reserved-unimplemented note
  from the launch-config design where this design supersedes it, and keep docs
  evergreen without dated rollout notes.

## Testing direction

Default tests stay deterministic and use no external network: real MCP SDK
servers and local TLS authorization/metadata test servers (with the test CA
injected into the HTTP client), plus real Evener connection, probe, store, hub,
and CLI code. No test mocks OAuth logic or asserts on user-facing copy.

Cover at least:

- Challenge-first discovery and parsing: an anonymous handshake succeeds even
  when the well-known metadata route is unavailable; a 401/403 challenge uses
  `WWW-Authenticate resource_metadata` when present and treats challenge scope
  as authoritative; well-known path then root fallback order works; challenge
  and well-known disagreement follows the challenge; co-resident token68 or
  non-Bearer challenges and empty quoted values do not hide a valid Bearer
  challenge; a 403 scope challenge is recognized with `error` absent as well
  as `insufficient_scope`, and rejected for a different `error`.
- RFC 9728 exact resource validation: returned `resource` is compared code
  point for code point after JSON unescaping, with no Unicode normalization,
  scheme/port/host rewriting, path generalization, or ancestor-prefix
  acceptance; challenge metadata returns the canonical endpoint URI (SSE
  session-scoped POST URLs validate the configured SSE endpoint); path-rooted
  well-known returns the endpoint URI; root well-known returns the origin-root
  URI; an origin-root `resource_metadata` header accepts either endpoint or
  origin-root resource; mismatches are rejected. An HTTP loopback MCP endpoint
  can fetch same-origin HTTP loopback PRM; other metadata and authorization
  endpoints still require HTTPS.
- Daemon-to-login challenge handoff: a session daemon that observes a
  header-only `resource_metadata` challenge or challenge scope absent from
  `scopes_supported` on gated `tools/list` or a tool call writes the endpoint
  challenge record; a separate hub or CLI login uses it with no well-known
  route and never replays the tool invocation; expired, changed-config, or
  foreign-endpoint records are ignored; the record contains no token or
  client secret.
- Authorization-server metadata and issuer selection: RFC 8414/OIDC path and
  root order, trailing-slash root issuer, all endpoints including revocation
  required HTTPS, exact issuer verification, PKCE requires `S256` and rejects
  absent or `["plain"]` lists. Multiple `authorization_servers` select and pin
  an issuer, validate it remains advertised at completion, and probes/connects
  prefer an issuer with a usable stored token. Step-up, explicit issuer, and
  registration continuations preserve the chosen issuer across client input
  and reject a changed configuration or unadvertised issuer with a fresh
  discovery/restart. RFC 9207 `iss` is required and checked when advertised or
  returned; mismatch or missing issuer identifier consumes and refuses the
  flow. DCR uses an issuer-specific redirect URI without issuer identification;
  a pre-registered/CIMD flow, which cannot derive an issuer-specific redirect
  URI, is refused rather than sharing it across issuers.
- Token requests: authorization requests carry response type, client ID,
  exact redirect URI, scope, state, PKCE S256 challenge, and `resource`; code
  exchange carries the code, redirect URI, PKCE verifier, `resource`, and
  negotiated client authentication (public client includes `client_id`);
  refresh carries the refresh token, optional scope, `resource`, and client
  authentication with no state, redirect URI, or PKCE verifier.
  `ExchangeToken`/enterprise token exchange is not used. A token response
  without `expires_in` is accepted with unknown expiry and refreshed on 401; a
  refresh response without a new refresh token retains the old one; state and
  verifier are never persisted; state/redirect/config-change/expiry failures,
  one-time flow consumption, and error redirect handling are covered.
- Registration: config pre-registered; configured CIMD rejects URL dot
  segments, fragment, userinfo, and missing path; the authorization server
  fetches the document and login does not depend on the session host fetching
  it; a document needs exact `client_id`, `client_name`, and `redirect_uris`,
  applies RFC 7591 grant/response defaults, accepts `none`/absent auth method,
  and rejects symmetric methods and unsupported `private_key_jwt`; config
  pre-registered and configured CIMD do not fall back to DCR on
  rejection/unsupported. DCR reads responses bounded, sanitizes errors,
  retains registration access token/URI, requests refresh grant when needed,
  validates returned redirect URIs and returned grant/response/auth methods,
  honors a returned `client_secret_post` over global basic preference,
  negotiates revocation auth separately, and does not loop registrations for an
  incompatible method. Client cache records `source` and priority (`manual`
  never treated as DCR and vice versa); a rejected cached manual client is
  deleted and returns restart plus `clientRequired` with a continuation; a
  cached DCR `invalid_client` clears cache and restarts; expired DCR client
  secret evicts/re-registers on login and transitions to `reauth_required` on
  refresh; a manual client is stored only after successful exchange.
- Store, refresh, concurrency, and logout: permissions, endpoint-keyed layout
  and lookup across renames, root-well-known resource differing from endpoint,
  corrupt and loose-mode records refused; sandbox file tools and shell cannot
  read `mcp-oauth` under the default root, a relocated state root, or a
  hub-carried pre-overlay root when `XDG_STATE_HOME` is overridden; provisioning
  wire digests redact `oauth.clientSecret` and OAuth URLs and detect
  redacted conflicts; cross-process refresh lock contention where one process
  rotates and a second reuses the new token; durable `refresh_pending` before
  dispatch, definitely-unsent rollback, interrupted rotation becoming
  `reauth_required`, and `fsatomic.ErrPublished` treated as live with a
  durability warning rather than overwritten; lock-free status probes active
  refresh vs crashed pending; a session/probe waits for a lock under a finite
  deadline; a 403 pending-scope update takes the record lock and preserves
  tokens; refresh preserves pending scopes; repeated 403 after step-up is
  persistent across processes until a new sign-in generation; logout reports
  local deletion failure, treats absence idempotently, and returns a sanitized
  warning on revocation failure; `logout --all` removes tokens, challenges, and
  cached registrations.
- Transport, runtime, and probe: no SDK `OAuthHandler` dependency; real MCP
  servers over both `http` and `sse` cover cold anonymous 401 → stored-token
  401 → refresh, single retry after refresh, 403 scope failure with no
  automatic loop, second-response 403 scope recording, standalone GET/DELETE
  401 handling, typed auth errors without relying on internal `ErrRejected`,
  pending scopes not disabling granted-scope calls, initial handshake 403
  making `needs_auth`, legacy SSE 403 latching then replacement on the next
  call even with the same token, public initialize followed by gated
  `tools/list` and tool invocation, real Go SDK `RequireBearerToken` 403
  without `error` parameter, bounded refresh independent of the SDK
  connection context, cross-origin redirect non-leakage including
  HTTPS→HTTP downgrade, port change, and subdomain, and static `Authorization`
  disabling OAuth. A legacy SSE GET stream remains usable after `connectOne`
  returns and after replacement redial returns. Streamable probe with delayed
  standalone GET or DELETE returns within the 3-second probe bound and disables
  optional standalone GET. Manager auth replacement bypasses reconnect
  backoff; a latched `needs_auth` connection with unchanged credential
  fingerprint returns its cached error without demoting to `degraded` and its
  registered tools stay in manager definitions/Hybrid partition; a successful
  call clears `needs_auth`; probe timeout maps to `unreachable`; an eligible
  unsigned row reading `available` still offers sign-in; round-boundary
  recovery follows credential/challenge fingerprint changes; hub-resolved
  credential root is carried through real spawn and resume environments that
  override `XDG_STATE_HOME`; sessions share a CLI-written token. Stdio remains
  non-OAuth.
- Shared resolver and RPCs: plugin-only MCP server and explicit config
  override resolve with the same namespacing and precedence as a session;
  plugin `${VAR}` expansion uses session launch env, not hub ambient env;
  read-only overview/status does not materialize or mutate plugin store; CLI
  plugin-selection flags resolve launch-only servers while hub Settings covers
  host/directory and launch-config servers; host-scoped overview,
  login/complete/logout RPCs, stale endpoint fingerprint refusal, restart plus
  client-required continuations, logout warnings, completion notification,
  host forwarding/notification relay, mutation classification of forwarded
  OAuth writes, and verification that response/notification bodies contain no
  tokens or secrets.
- CLI: a subprocess login reads the flushed authorize URL from stdout, supplies
  the redirect URL on stdin after authorization, and completes; EOF without a
  redirect fails; `status` reports needs_auth/reauth_required/refresh/pending
  scope states; `logout` exits non-zero on local failure and warns on
  revocation failure; `--all`, plugin-server resolution with launch flags, and
  sharing the state root with a session work against a real local OAuth test
  server.
- Frontend behavior tests for eligible vs static/stdio rows, proactive sign-in
  on an available unsigned row, sign-in start and paste-back completion,
  restart/client-required continuations, stale endpoint fingerprint refusal and
  refresh, logout warning, and host switching, driven through the existing fake
  AppWire and widgets.

## Decisions left to the builder

- Exact Go method signatures and record field ordering inside `agent/mcpauth`,
  including exact field/identifier spelling for client source, sign-in
  generation, denied-scope state, continuations, challenge records, endpoint
  fingerprints, and the hub-owned carried store-root environment variable,
  provided the invariants and wire shapes above hold.
- Timeout constants for metadata/registration/token HTTP calls, lock waits,
  and cleanup, as long as the existing per-server startup/probe deadlines remain
  the outer bounds and interactive flows are not run under them.
- Exact UI presentation using existing widgets and tokens, and whether the
  client-registration prompt is inline or an existing dialog pattern, without
  adding a new widget or prop.
- Whether the two overview handlers share one helper now or keep a small
  adapter; the same discovery/probe/status logic must back both.
- File naming/lock-file spelling inside the documented store layout.
