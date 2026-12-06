import CryptoKit
import Foundation
import Testing
@testable import HubPairing

/// EVI1 bytes laid out as appwire-client/typescript/pairing.test.ts expects
/// encodeInvitation to produce them: "EVI1", flags, port (big endian), host
/// length, path length, the 24-byte secret, host, "/rpc".
private func evi1(flags: UInt8, port: [UInt8], host: String, secret: [UInt8] = Array(repeating: 1, count: 24)) -> Data {
    Data("EVI1".utf8) + [flags] + port + [UInt8(host.utf8.count), 4] + secret + Data("\(host)/rpc".utf8)
}

private func text(_ bytes: Data) -> String { "EVENER-INVITE1:" + bytes.hex }

@Suite struct PairingInvitationTests {
    /// The table in pairing.test.ts, "preserves pairing bytes for $origin".
    @Test(arguments: [
        ("http://hub.test.", "hub.test.", true, UInt8(1), [UInt8(0), 80], "http://hub.test."),
        ("https://[2001:db8::1]", "2001:db8::1", false, 2, [1, 187], "https://[2001:db8::1]"),
        ("https://hub.test:443", "hub.test", true, 3, [1, 187], "https://hub.test"),
        ("http://hub.test:1", "hub.test", true, 1, [0, 1], "http://hub.test:1"),
        ("https://\(String(repeating: "a", count: 255)):65535", String(repeating: "a", count: 255), true, 3, [255, 255],
         "https://\(String(repeating: "a", count: 255)):65535"),
    ])
    func decodesTheReferenceBytes(_ name: String, _ host: String, _ tailnet: Bool, _ flags: UInt8, _ port: [UInt8], _ origin: String) throws {
        let bytes = evi1(flags: flags, port: port, host: host)
        let invitation = try PairingInvitation(bytes: bytes)
        #expect(invitation.origin.serialized == origin)
        #expect(invitation.tailnet == tailnet)
        #expect(invitation.secret == Data(repeating: 1, count: 24))
        #expect(try PairingInvitation(text: text(bytes)) == invitation)
    }

    @Test(arguments: InvitationVectors.shared.cases)
    func readsTheReferenceEncodersText(_ vector: InvitationVectors.Case) throws {
        let invitation = try PairingInvitation(text: vector.text)
        #expect(invitation.secret.hex == vector.invitation)
        #expect(invitation.origin.serialized == vector.origin)
        #expect(invitation.tailnet == vector.tailnet)
        #expect(PairingCode(scanned: vector.text) == .invitation(invitation))
        let issued = try PairingInvitation(identifier: vector.invitation, address: vector.origin, tailnet: vector.tailnet)
        #expect(issued.qrText == vector.text)
    }

    /// The hub's invitations, scanned as the web UI encodes them, are the
    /// invitations whose envelopes and comparison codes the hub vectors hold.
    @Test func everyHubInvitationHasReferenceText() throws {
        let texts = Dictionary(uniqueKeysWithValues: InvitationVectors.shared.cases.map { ($0.name, $0.text) })
        for vector in PairingVectors.shared.cases {
            let text = try #require(texts[vector.name])
            #expect(try PairingInvitation(text: text) == vector.pairingInvitation)
        }
    }

    /// Demodulate the Swift PCM and compare the symbols (including silence) with
    /// the web transmitter's encodeAudio for the same multi-frame invitation.
    @Test func setupSoundMatchesTheWebTransmitter() throws {
        let vector = try #require(InvitationVectors.shared.cases.first { $0.origin == "http://magic-kingdom:9180" })
        let pcm = try PairingInvitation(text: vector.text).audioSamples
        #expect(pcm.count == (4410 * 2) + (2 * 406 * 441))
        #expect(pcm.prefix(4410).allSatisfy { $0 == 0 } && pcm.suffix(4410).allSatisfy { $0 == 0 })
        let waves = [1500, 2100, 2700, 3300].map { frequency in
            (0..<441).map { Float(sin(2 * .pi * Double(frequency * $0) / 44100)) }
        }
        var symbols = Data()
        for start in stride(from: 4410, to: pcm.count - 4410, by: 441) {
            let scores = waves.map { reference in zip(pcm[start..<(start + 441)], reference).reduce(Float.zero) { $0 + $1.0 * $1.1 } }
            let strongest = scores.indices.max { scores[$0] < scores[$1] }!
            symbols.append(scores[strongest] < 1 ? 255 : UInt8(strongest))
        }
        #expect(Data(SHA256.hash(data: symbols)).hex == "ae73533a5eb0a79bf568a4e2860a68fb07306de1e41178064511001cbb6678ef")
    }

    @Test func carriesMappedAndIPv6Destinations() throws {
        let mapped = try PairingInvitation(bytes: evi1(flags: 0, port: [0, 80], host: "::ffff:7f00:1"))
        #expect(mapped.origin.serialized == "http://[::ffff:7f00:1]")
        let ipv6 = try PairingInvitation(bytes: evi1(flags: 3, port: [0x23, 0xDC], host: "fd7a:115c:a1e0::1"))
        #expect(ipv6.origin.serialized == "https://[fd7a:115c:a1e0::1]:9180")
    }

    @Test func trimsTheScannedText() throws {
        let bytes = evi1(flags: 1, port: [0x23, 0xDC], host: "magic-kingdom")
        let invitation = try PairingInvitation(text: " \u{FEFF}\n\(text(bytes))\u{3000}\t")
        #expect(invitation.origin.serialized == "http://magic-kingdom:9180")
    }

    @Test(arguments: [
        ("truncated", Data(evi1(flags: 1, port: [0, 80], host: "hub.test").dropLast())),
        ("surplus byte", evi1(flags: 1, port: [0, 80], host: "hub.test") + [0]),
        ("unknown flag", evi1(flags: 4, port: [0, 80], host: "hub.test")),
        ("port zero", evi1(flags: 1, port: [0, 0], host: "hub.test")),
        ("empty host", evi1(flags: 1, port: [0, 80], host: "")),
        ("uppercase host", evi1(flags: 1, port: [0, 80], host: "HUB.test")),
        ("underscore host", evi1(flags: 1, port: [0, 80], host: "hub_name.test")),
        ("wildcard host", evi1(flags: 1, port: [0, 80], host: "0.0.0.0")),
        ("abbreviated numeric host", evi1(flags: 1, port: [0, 80], host: "127.1")),
        ("uncompressed IPv6 host", evi1(flags: 1, port: [0, 80], host: "2001:0db8::1")),
        ("wrong magic", Data("EVI2".utf8) + evi1(flags: 1, port: [0, 80], host: "hub.test").dropFirst(4)),
        ("too long", evi1(flags: 1, port: [0, 80], host: String(repeating: "a", count: 255)) + Data(repeating: 0x61, count: 300)),
    ])
    func refusesMalformedInvitations(_ name: String, _ bytes: Data) {
        #expect(throws: PairingInvitationError.self) { try PairingInvitation(bytes: bytes) }
    }

    @Test func refusesAPathOtherThanRPC() {
        var bytes = evi1(flags: 1, port: [0, 80], host: "hub.test")
        bytes[bytes.count - 1] = UInt8(ascii: "x")
        #expect(throws: PairingInvitationError.self) { try PairingInvitation(bytes: bytes) }
    }

    @Test func refusesMalformedText() {
        let valid = text(evi1(flags: 1, port: [0, 80], host: "hub.test"))
        for candidate in [valid.uppercased(), String(valid.dropLast()), "EVENER-INVITE1:", "evener-invite1:" + valid.dropFirst(15), "EVENER-INVITE1:zz"] {
            #expect(throws: PairingInvitationError.self) { try PairingInvitation(text: candidate) }
        }
    }

    /// pairing.test.ts: two keys whose six-digit reductions collide must show
    /// different 128-bit codes. The Go hub test asserts the same codes.
    @Test(arguments: [
        ("e771865d3c730bf94edcaa4c6fad4dda31f7fa1ad462af0990bdea23c283a80f",
         "9bd266e486eedd293ba03546df3a37b7666c2cc62e5d5063944d50eea04cb749",
         "2be9-271d-6222-d455-d2d1-c217-62b2-3b82"),
        ("a0d8cc836eb3fd38b0c862586293bc8b5f42570d115bbc0b94ff54a8e63d742c",
         "6721d39d41d5b7af37fb001fe6c206f5ba0014588d9453b354efc12b98708054",
         "1ca6-e724-b024-83d3-5bba-fbcb-6c57-d342"),
    ])
    func computesTheReferenceComparisonCode(_ secret: String, _ publicKey: String, _ code: String) throws {
        let invitation = try PairingInvitation(
            secret: Data(repeating: 1, count: 24), origin: HubOrigin("http://magic-kingdom:9180"), tailnet: true)
        let key = try Curve25519.KeyAgreement.PrivateKey(rawRepresentation: Data(hex: secret)!)
        let claim = PairingClaim(invitation: invitation, privateKey: key)
        #expect(claim.publicKey.hex == publicKey)
        #expect(claim.comparison.text == code)
        #expect(claim.comparison.groups.count == 8)
        #expect(claim.comparison.groups.joined(separator: "-") == code)
    }

    @Test(arguments: PairingVectors.shared.cases)
    func matchesTheHubsComparisonCodes(_ vector: PairingVectors.Case) {
        let client = vector.claim(vector.client)
        #expect(client.publicKey.hex == vector.client.publicKey)
        #expect(client.comparison.text == vector.comparison)
        #expect(vector.claim(vector.rival).comparison.text == vector.rivalComparison)
    }

    @Test func eachClaimHasItsOwnKey() throws {
        let invitation = try PairingInvitation(bytes: evi1(flags: 1, port: [0, 80], host: "hub.test"))
        let first = PairingClaim(invitation: invitation)
        let second = PairingClaim(invitation: invitation)
        #expect(first.publicKey.count == 32)
        #expect(first.publicKey != second.publicKey)
        #expect(first.comparison != second.comparison)
    }
}
