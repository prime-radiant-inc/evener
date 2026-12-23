# Device pairing: discovery and qualification

How the Hub picks a pairing destination and how pairing is tested across clients. The public wire contract is [Device pairing](../device-pairing.md).

## Destination discovery

The Hub supplies the pairing destination automatically. An optional
`public_url` advertised HTTP(S) origin supplies the default; otherwise the Hub uses the browser's
usable origin, a concrete network listener address, or an interface
address when listening on all interfaces. Interface selection prefers Tailscale
IPv4, then the OS's outbound IPv4/IPv6 addresses ahead of container bridges,
then other private and public addresses, respecting an IPv4-only listener.
The Hub queries outbound routes with UDP sockets without sending packets or
depending on a remote service. Loopback and link-local addresses are not advertised
by discovery. A loopback-only listener still works behind a reachable reverse
proxy when the browser supplies that proxy's origin.

## Cross-client qualification

The Playdate implementation lives in
[evener-client-playdate](https://github.com/prime-radiant-inc/evener-client-playdate).
For the optional acoustic C/browser check and the full isolated-Hub pairing
check, set `EVENER_PLAYDATE_CLIENT` to that checkout's absolute path and
`PLAYDATE_SDK_PATH` to the SDK directory, and install Playwright's Chromium
once for the frontend:

```sh
# Install frontend dependencies and pinned Playwright Chromium once from the repository root:
make web-preflight
(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright install chromium)

# From cmd/evener-hub/frontend:
node scripts/check-playdate-pairing.mjs

# From the Evener repository root:
EVENER_PAIRING_E2E=1 go test ./cmd/evener-hub -run TestDevicePairingBrowserRoundTrip -v
```

These checks use synthetic credentials and an isolated local Hub. Ordinary
Evener tests do not require the standalone client or Playdate SDK.
