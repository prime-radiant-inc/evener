# HubPairing fixtures

`pairing-vectors.json` comes from the Go hub itself, so the Swift pairing code
is checked against the reference implementation rather than against its own
reading of docs/device-pairing.md. Regenerate it from the repository root:

```sh
EVENER_PAIRING_VECTORS_OUT=$PWD/ios/Packages/EvenerKit/Tests/HubPairingTests/Fixtures/pairing-vectors.json \
  go test ./cmd/evener-hub -run 'TestWriteDevicePairingVectors$' -count=1
```

The generator is `cmd/evener-hub/device_pairing_vectors_test.go`. For each
case it creates an invitation through the hub's `evener/devicePairing/create`
handler, claims it over `POST /api/device-pairing` with two fixed device keys,
approves the first key through `evener/devicePairing/approve`, and records the
raw reply bodies. The envelopes for another recipient, another destination and
unsavable credentials come from the hub's own sealer, `sealDeviceCredential`.
`healthReply` is the hub's `GET /api/health` body. Invitation secrets, sender
keys and nonces are random, so a regenerated file differs byte for byte while
describing the same behavior.

The hub has no EVI1 encoder; the web UI writes the invitation QR text with
`invitationText` from appwire-client/typescript/pairing.ts.
`invitation-vectors.json` holds that encoder's text for every invitation in
`pairing-vectors.json`, plus the destinations pairing.test.ts covers, so the
invitations whose envelopes the tests open are read from the reference's own
QR text. Regenerate it after `pairing-vectors.json`:

```sh
ios/Packages/EvenerKit/Tests/HubPairingTests/Fixtures/make-invitation-vectors.sh
```

It needs appwire-client/typescript's node_modules (tsc and tweetnacl); see
its `--help`. The origin corpus is read in place from
testdata/hubendpoint/origins.json, which the Go and TypeScript tests share.
