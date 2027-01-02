# Build an integration

Use AppWire, Evener's WebSocket protocol, when your application needs to list sessions, follow output or control running work. For a one-shot script, the [CLI](automation.md) is enough.

Your client connects to `evener hub`, which routes requests to sessions. The protocol version must match exactly, so build client and server from the same checkout. The [protocol reference](appwire-protocol.md) lists every method and field. To generate types for a client in another language, read [appwire-protocol.json](appwire-protocol.json): the same methods, notifications and wire types as JSON, in the format under [Protocol description](#protocol-description).

## Connect from a source checkout

You need an Evener checkout, Node.js, npm and an installed `evener` that matches the checkout. Don't rely on a published npm package. From the checkout root:

```sh
npm --prefix appwire-client/typescript ci
npm --prefix appwire-client/typescript run build
```

Run `evener hub` in another terminal. Keep its default local binding unless you've set up secure remote access. The hub logs an authentication URL at startup; that URL and its token are credentials, so don't paste or commit them.

The [inspection example](examples/integrations/inspect.mjs) only calls `thread/list`; it starts no model task. This reads the hub token without putting it in shell history:

```sh
export EVENER_RPC_URL='ws://127.0.0.1:9180/rpc' # replace with your hub address
printf 'Hub token: ' >&2
old_stty=$(stty -g) || exit 1
stty -echo
IFS= read -r EVENER_HUB_TOKEN
stty "$old_stty"
printf '\n' >&2
export EVENER_HUB_TOKEN
node docs/examples/integrations/inspect.mjs
unset EVENER_HUB_TOKEN
```

Use the hub's address, not a daemon's. You should see the protocol version, the number of sessions on the first page and whether there's another. An empty list is a success. A 401 means authentication failed; a protocol rejection means the versions differ. If you interrupt token entry, run `stty echo`. In CI, inject the token with your runner's secrets.

## Authenticate

The hub accepts its auth cookie or `Authorization: Bearer …`, checked before `initialize`. Browser WebSocket APIs can't set the header, so sign the browser in with a link from `evener hub login-url` and use the cookie. Don't put the token in a WebSocket query parameter.

Use `wss:` or an encrypted private network for remote connections. The token grants full hub access. After [rotating it](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device), replace your secret and reconnect. A paired device sends its own secret as the bearer instead, and can be signed out alone; see [device pairing](device-pairing.md) and the [SDK README](../appwire-client/typescript/README.md).

## Connection lifecycle

1. Open an authenticated WebSocket to `/rpc`.
2. Send `initialize`, wait for the result, then send the `initialized` notification.
3. Call `thread/read` with `subscribe: true`. You get a snapshot, then turn and item notifications.
4. After a disconnect, authenticate, initialize and read again. The new snapshot replaces what you had.

`AppwireClient.connect()` does the handshake. Register notification handlers before you submit work. Raw clients send one JSON object per WebSocket message; [handshake.jsonl](examples/integrations/handshake.jsonl) shows the frames, one per line. AppWire uses JSON-RPC-style errors but rejects a `jsonrpc: "2.0"` envelope. Don't assume batches, JSON-RPC cancellation or methods missing from the catalog.

A response and the completion of the work it starts are separate events. `turn/start` returns a turn and a mutation receipt; follow notifications and reads for the outcome. Turn statuses include `inProgress`, `completed`, `failed` and `interrupted`. Text deltas are partial output, not a final answer or a durable log.

## Keep identities separate

| Value | What it identifies |
| --- | --- |
| Request `id` | One request and response. A new one doesn't make a mutation safe to repeat. |
| Session `ref` | An opaque routing reference. Keep it exactly; don't parse it. |
| Session instance ID | One incarnation of a session. A clear keeps the ref and changes this. |
| Turn ID | One turn within a session. |
| `clientMutationId` | One retry-safe mutation. Keep it and the exact intent across retries. |
| `expectedInstanceId` | The incarnation a mutation was meant for. Don't swap in a replacement. |
| `dlg_…` | A delegate conversation, which can run several times. |
| `job_…` | A shell job. |

`turn/start` requires `clientMutationId` and `expectedInstanceId`, so read the target first. The SDK has outbox and reconciliation building blocks; your application owns persistence and recovery.

## Follow output

`thread/read` with `subscribe: true` reads and subscribes. `replaceSubscription: true` removes other subscriptions on the connection, so use it only if you own them all. With several views, take `acquireThreadSubscription(client, ref)` leases, read through each lease and release it when the view closes. Releasing the last one unsubscribes when it can; failures are ignored, so the server can keep the membership until the connection closes.

The SDK reconnects a dropped connection with backoff, but it doesn't replay your mutations or rebuild your view. Notifications can be lost: restore subscriptions, read again and discard results from the old connection. An attempt that gets no answer is given up after the request timeout, for opening the socket and again for the handshake. A failed first connection closes the client, so handle it yourself, or pass `retryFirstConnection: true` to give it the same backoff; `connect()` then waits for the first successful handshake.

History reads are paged. Pass cursors back unchanged with the same selection, and start from a fresh latest read when the selection changes. `thread/list` returns `data` and `nextCursor`; no cursor means the end. Other collections have their own completeness fields, so an empty page alone proves nothing.

### Page through a shell log

Call `evener/jobs/output` with the job row's `ownerRef` unchanged
as `ref` and its raw `jobId`. A forwarded row can name the original
session in `ownerSessionId` while `ownerRef` routes the request
to an ancestor with a forwarded job record. Evener still reads
the log from the session that ran the job.

Omit `beforeBytes` to read the latest output. Evener
returns up to `maxBytes` of source data, 4 KiB by default and
64 KiB at most.

1. Pass `response.data` to `parseJobOutputPage`. Treat `null` as a
   failed read. Keep the returned `bytes`. A character can straddle
   two pages, so join adjacent bytes before calling `decodeJobOutputText`.
2. For the preceding page, set `beforeBytes` to `offsetBytes`.
   Stop when that offset reaches `retainedStartBytes`. An explicit
   zero asks to end at byte zero.
3. Add `bytesReturned` to `offsetBytes` for the page's exclusive
   end. The log ends at `totalBytes` in this snapshot. A running job
   can append more even if the two ends match. Check
   `response.data.job` when present or call `evener/jobs/get` with
   the same `ref` and `jobId`.
4. After the job finishes, read the latest page again. If its
   `offsetBytes` exceeds your last cached end, page backward until
   the ranges meet or you reach `retainedStartBytes`. Merge pages
   by byte offset, counting overlaps once. Mark any gap that remains
   below the retention floor.

If `jobOutputPrunedBounds(error)` returns bounds, the requested
end has fallen below the retention floor. Keep useful cached output,
mark missing bytes, and resume within the new bounds. A failed
connection alone tells you nothing about retention.

## Cancel and recover

A request timeout only stops waiting. The server may still do the work. The TypeScript client times out ordinary requests after 30 seconds and gives `thread/resume` longer. Closing the client doesn't stop the session; use `turn/interrupt` or the job and delegate methods, then check the resulting state.

| Outcome | What to do |
| --- | --- |
| `connectionBackpressure` with `mutationOutcome: "notAccepted"` and `retryDisposition: "automatic"` | Nothing started. Retry the same intent, paced. |
| `sessionUnavailable` with `mutationOutcome: "notAccepted"` and `retryDisposition: "automatic"` | The hub has no channel to the session's host, or the stopped session could not be started. No session took the request. Retry the same intent, paced. |
| `transcriptIndexRebuilding` or `transcriptIndexLocked` marked retryable | Retry with backoff. |
| Connection lost after sending a mutation | Acceptance is unknown. Check the receipt and state before acting; don't repeat with a new mutation ID. |
| Changed instance, deleted target, bad parameters, unsupported method or protocol mismatch | Fix the input or ask your user. Retrying won't help. |
| `thread/start` error with `createdRef` and `createdInstanceId` | A session was spawned. Inspect it; don't start another. |
| `thread/start` failure without `createdRef` | A session may still exist. Don't retry automatically, unless it says `mutationOutcome: "notAccepted"`. |

Servers limit request intake and can disconnect slow readers. Keep socket handling responsive, bound your render queues and resynchronize after a gap. Evener doesn't promise exactly-once delivery or unlimited retention.

## Protocol description

[appwire-protocol.json](appwire-protocol.json) has `schemaVersion`, `protocolVersion`, `methods`, `notifications`, `errorData` and `types`. `schemaVersion` changes only when an existing reader would break, so ignore keys you don't know.

A method has `params` and either `result` or `resultArms`. A notification has a `payload`. Each of these, and each field's `type`, is one of:

- `string`, `bool`, or a number named as in Go (`int`, `uint64`, `float64` and so on)
- `bytes` (a base64 string), `time` (an RFC 3339 string) or `json` (any JSON)
- `*T` (a `T` or null), `[]T` (an array) or `map[string]T` (an object)
- a name in `types`

A type's `kind` is `struct` or `string`. A `string` type lists known `values`. The list is open: accept values that aren't in it.

A `struct` lists its `fields` in wire order. A field's `omit` says when the sender leaves it out:

| `omit` | Left out when the value is |
| --- | --- |
| absent | Never left out. |
| `"empty"` | `false`, `0`, `""`, null, or an empty array or object. A `*T` is left out only when null. A `time` or a named struct is always written. A `json` field is left out only when there is no value at all, so `{}`, `[]`, `false` and `null` are written. |
| `"zero"` | The type's zero value. For an array or map that is null only, so an empty one is written and differs from a missing one. |

A struct can also have these keys:

- `constants` names the fields that always hold one value. When a method has `resultArms`, the result is one of those types: pick the one whose `constants` all match, and allow for an arm you don't know.
- `customEncoding` means the fields alone don't say how to encode it, so write its encoder by hand. The one such type, `NavigationInvalidationTarget`, is sent with only `kind` when `kind` is `all_loaded_projects`. Every other kind sends `kind`, its non-empty selectors and `revision`, even when `revision` is 0.
- `extraKeys` means the object can carry keys that `fields` doesn't list. Keep the raw JSON if you need them.

Tolerate fields, methods and notifications you don't know. An array or map may arrive as null, which means empty. The exception is a field marked `nullable`: null means the data is unavailable, and `[]` means there is none.

### What `json` payloads hold

A failed call answers with `WireError`. Its `data` can be absent; otherwise `data.evenerErrorInfo`, one of the `ErrorInfo` values, says which refusal it is. `errorData` names the types `data` can hold. Read it as `ErrorData` first, then as the type that has the extra fields you need. A refusal can carry keys of its own.

An `evener/navigation/read` response has `data` only when `status` is `ok`, and `representation` says what it is: a `NavigationSnapshot` for `snapshot`, or a `NavigationDelta` against the `base` you sent for `delta`. The `resource` you asked for decides what `metadata` inside it holds. A delta leaves `metadata` out when it hasn't changed.

| `resource` | `metadata` type |
| --- | --- |
| `manifest` | `NavigationManifest` |
| `section`, `pin_section` | `NavigationSectionMetadata` |
| `pin_catalog` | `NavigationPinSectionCatalogMetadata` |
| `catalog` | `NavigationProjectCatalogMetadata` |
| `project` | `NavigationProjectMetadata` |
| `project_page` | `NavigationProjectPageMetadata` |
| `location` | `NavigationSessionLocationMetadata` |
