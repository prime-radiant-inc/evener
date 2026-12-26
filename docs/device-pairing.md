# Device pairing

The wire contract for a client that pairs with an Evener Hub. Pairing starts in an authenticated Hub Web UI; there is no directory or shared pairing server. The Hub owns invitations and approvals. Clients own their saved Hub profiles, network identities and unsent work. For iPhone setup, see the [native app guide](native-app.md). The [Playdate guide](product/playdate-client.md) links that client.

## Trust and transports

An invitation carries a Hub locator and a random short-lived secret, never the Hub's credential or Tailscale credentials. A device receives it as sound, or as the same bytes in a QR code. The Hub's **Clients** settings offer **This hub** (a sign-in link), **Install Evener** (the PWA), **Pair a phone** (a QR code that signs in the phone that scans it, no invitation) and **Pair using sound**. **Use another Hub address** opens manual QR invitation setup with an editable address; if discovery fails, **Enter Hub address** does the same. No browser camera or microphone is needed. In the iPhone app, **Settings → Current hub → Pair another client** issues the same invitation as a QR code, **Share invitation** text or **Play setup sound**.

The client generates an ephemeral X25519 key, computes and displays the comparison code below, then claims the invitation at the advertised Hub. The operator picks the claim whose code matches the device (**Codes match · Approve device** on iPhone). **No credential is released before approval.** Approval selects one public key for the invitation; another device needs a new invitation. Someone who hears the sound can submit a competing claim but can't decrypt the chosen device's result.

Closing setup cancels an untouched pending invitation. After approval is submitted, closing leaves the invitation retrievable until expiry, so a lost acknowledgement doesn't revoke an approval. The cancel method still withdraws the invitation, but the approved device stays in the Hub's list of sign-ins until someone signs it out.

Each paired device gets a credential of its own, never the Hub's token. Approval creates it, and a device has 30 days to connect with it for the first time, across Hub restarts. After that it works until someone [signs the device out](evener-hub.md#cut-off-a-lost-browser), which also closes its connections, until the Hub's token is replaced, or until the device goes unused for a year. Expiry, cancellation and Hub restart stop retrieval; they **do not revoke** a credential a device already has. Devices paired by an older Hub hold the shared token. They keep working, and [replacing the token](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device) is the only way to cut one off.

The envelope protects credential delivery, not later AppWire traffic. HTTP over Tailscale relies on the tailnet for transport encryption; direct HTTPS uses platform certificate validation. Don't infer trust from the sound: the operator compares the Hub shown on the device, and the code, before approving.

## Hub methods

Authenticated AppWire methods, acting on the connected Hub only (not forwarded through the host administration proxy):

| Method | Parameters | Result |
| --- | --- | --- |
| `evener/devicePairing/create` | `origin`, `tailnet` | `invitation`, canonical `origin`, `tailnet`, `expiresAt` |
| `evener/devicePairing/read` | `invitation` | `state`, `claims`, optional `approvedKey` |
| `evener/devicePairing/approve` | `invitation`, exact `publicKey` | same status |
| `evener/devicePairing/cancel` | `invitation` | expired status |

`invitation` is 24 cryptographically random bytes as 48 lowercase hex characters. `expiresAt` is Unix milliseconds. Invitations expire ten minutes after creation, approved ones included. A Hub holds at most 16 live invitations and eight distinct keys per invitation. A restart discards pending invitations; saved client credentials stay valid.

An explicit `origin` wins. An empty one uses the configured `public_url` or a discovered address. The advertised default is also the Hub's browser login origin; it doesn't change the listener or enable TLS. `evener hub login-url [--config PATH]` prints a single-use `/auth/code/<code>` link that signs in one browser, or exchanges over `PUT` (`Accept: application/json`) for a revocable bearer credential when pasted into the iPhone app. Older hubs that do not support `PUT` return `405` without consuming the browser link.

`tailnet` marks a destination reached through Tailscale, and may use MagicDNS. HTTP and HTTPS accept a DNS or IP origin, including IPv6; the Hub doesn't resolve DNS during creation. Loopback, unspecified and interface-scoped IPv6 addresses are refused. An origin has no credentials, path, query or fragment. IPv4 is canonical dotted decimal; malformed or legacy numeric hosts are refused. Port is 1–65535. Clients report unsupported transports themselves: Playdate supports DNS/IPv4 and HTTP inside its tailnet stream; the phone app also supports IPv6 and HTTPS over Tailscale.

A status has `state` `pending`, `approved` or `expired`. `claims` is an array of `{publicKey, client, comparison}` in arrival order. `client` is a 1–48 printable ASCII label and proves nothing. An approved status names `approvedKey`. Unknown or cancelled invitations read as expired. Approving the chosen key again is idempotent and creates no second credential; approving a different key is an AppWire conflict. If the Hub can't store the credential, approval fails and can be tried again.

## Device bootstrap HTTP

A device has no token yet, so this one route is outside Hub authentication:

```http
POST /api/device-pairing
Content-Type: application/json

{"invitation":"<48 lowercase hex>","publicKey":"<64 lowercase hex>","client":"My device"}
```

It accepts at most 1024 request bytes within five seconds (else HTTP 408 and the connection closes). It rejects unknown fields, trailing JSON, non-JSON content types and browser `Origin` headers, allows only POST and doesn't enable CORS. It is excluded from inbound request recording.

A valid request gets JSON with `state` and optionally `comparison` and `envelope`:

| State | Meaning and client action |
| --- | --- |
| `pending` | Show your own comparison code; poll with the same key. |
| `approved` | Decrypt `envelope`; check the destination against the invitation before saving. |
| `rejected` | Another key was approved. Leave saved settings untouched and start again. |
| `expired` | Unknown, cancelled, restarted or expired. Listen or scan again. |

Malformed or low-order X25519 keys get 400. Claim capacity gets 429; an already registered key can still retry. Repeated claims with one key return the same comparison and, after approval, the same ciphertext until expiry. Reading doesn't consume it. Responses use `Cache-Control: no-store`.

A device must:

- accept at most 4096 response bytes, cancelling larger replies while reading;
- poll no faster than once per second and bound request time;
- keep the pending key across network failures;
- on cancel, stop polling and clear the ephemeral key, never a saved Hub or draft.

## Direct pairing link

`evener/mobile/pairing` returns `authUrl`, `<origin>/auth/<secret>`, without an invitation or a comparison. The secret is a new device credential, sent as `Authorization: Bearer <secret>` on `/rpc` and every other Hub route. A device can save it and first connect later: unused, it works for 30 days, across Hub restarts, unless the client that asked for it is signed out first. Its first use makes it permanent. Every use of one link shares one sign-in, so ask for a new link for each device.

## Comparison code

SHA-512 over the concatenation of:

1. ASCII `evener-pairing-v1` (no terminator).
2. The 24 raw invitation bytes.
3. The client's 32 raw X25519 public key bytes.

Encode the first 16 digest bytes as 32 lowercase hex digits in eight hyphen-separated groups of four, for example `2be9-271d-6222-d455-d2d1-c217-62b2-3b82`. Display and compare every group. The Hub shows four lines of two groups. The Hub refuses approval when two distinct claims share a code. A client must compute its own code, never use one from a network response.

## Invitation bytes (EVI1)

Integers are unsigned. Strings are ASCII without NUL terminators. An `EVI1` payload is at most 548 bytes; valid encodings are 38–292 bytes for a 1–255 byte host and `/rpc`.

| Offset | Length | Meaning |
| --- | --- | --- |
| 0 | 4 | ASCII `EVI1` |
| 4 | 1 | flags: bit 0 tailnet, bit 1 TLS; other bits zero |
| 5 | 2 | port, big endian |
| 7 | 1 | host length |
| 8 | 1 | RPC path length |
| 9 | 24 | invitation secret |
| 33 | host length | lowercase DNS name, IPv4 address or unbracketed IPv6 address |
| following | path length | `/rpc` |

Host length is 1–255. The path is exactly `/rpc`. Both flags may be set. Reject surplus bytes, unsupported flags, invalid host characters and invalid ports. QR text is `EVENER-INVITE1:` followed by lowercase hex of the whole EVI1 bytes.

## Approved credential envelope (EVP1)

`envelope` is lowercase hex of:

| Offset | Length | Meaning |
| --- | --- | --- |
| 0 | 4 | ASCII `EVP1` |
| 4 | 8 | first eight invitation bytes |
| 12 | 32 | fresh sender X25519 public key |
| 44 | 24 | random NaCl box nonce |
| 68 | remaining | NaCl box ciphertext, including 16-byte authenticator |

Encryption is X25519/XSalsa20-Poly1305 (`nacl.box` / Go `nacl/box`), not a sealed box with a derived nonce. Reject low-order sender keys and authentication failures. Plaintext:

| Offset | Length | Meaning |
| --- | --- | --- |
| 0 | 1 | version 1 |
| 1 | 1 | same flags as EVI1 |
| 2 | 2 | port, big endian |
| 4 | 1 | host length |
| 5 | 1 | path length |
| 6 | 2 | credential length, big endian |
| 8 | variable | host, path, credential in that order |

The credential is 1–511 printable non-space ASCII bytes. Host, path, flags and port must match the invitation. The envelope is at most 1152 bytes. Keep the credential in memory until your settings or secure store commit it; neither invitation nor approval changes ownership of saved work.

## Acoustic framing

Mono PCM at 44,100 samples per second. A symbol is 441 samples (100 per second) and selects 1500, 2100, 2700 or 3300 Hz for values 0–3. Each byte is a Hamming(12,8) codeword: parity bits at one-based positions 1, 2, 4 and 8; data elsewhere, least significant bit first. Six symbols carry pairs of codeword bits, least significant pair first.

Each frame starts with sixteen value-0 symbols, sixteen value-3 symbols, then sync values `0,1,3,2,1,0,2,3`. A frame is 59 bytes: fragment index (1), total message length (2, little endian), message CRC32 (4, little endian), payload (48, last fragment zero-padded), frame CRC32 (4, little endian). The CRC is reflected IEEE CRC32, polynomial 0xedb88320, initial and final XOR 0xffffffff; the frame CRC covers its first 55 bytes. Twelve silent symbols separate frames. A complete message needs every fragment and a matching message CRC. Replays of the same invitation fill missing fragments; a different length or message CRC resets assembly. The maximum message is 1152 bytes. Checksums detect corruption, not a malicious sender.
