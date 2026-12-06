import Foundation
import Testing
@testable import HubPairing

/// Every envelope here was sealed by the Go hub (sealDeviceCredential).
@Suite struct PairingEnvelopeTests {
    @Test(arguments: PairingVectors.shared.cases)
    func opensTheHubsEnvelope(_ vector: PairingVectors.Case) throws {
        let credential = try vector.claim(vector.client).openEnvelope(vector.approvedEnvelope)
        #expect(credential.origin.serialized == vector.origin)
        #expect(credential.token == vector.token)
    }

    @Test(arguments: PairingVectors.shared.cases)
    func onlyTheApprovedKeyOpensIt(_ vector: PairingVectors.Case) {
        #expect(throws: PairingEnvelopeError.authenticationFailed) {
            try vector.claim(vector.rival).openEnvelope(vector.approvedEnvelope)
        }
        #expect(throws: PairingEnvelopeError.authenticationFailed) {
            try vector.claim(vector.client).openEnvelope(vector.envelopeForRival)
        }
    }

    @Test(arguments: PairingVectors.shared.cases)
    func refusesAnotherDestination(_ vector: PairingVectors.Case) {
        let claim = vector.claim(vector.client)
        for envelope in [vector.envelopeForeignHost, vector.envelopeForeignFlags, vector.envelopeForeignPort, vector.envelopeForeignScheme] {
            #expect(throws: PairingEnvelopeError.destinationChanged) { try claim.openEnvelope(envelope) }
        }
    }

    @Test(arguments: PairingVectors.shared.cases)
    func refusesACredentialItCannotSave(_ vector: PairingVectors.Case) {
        let claim = vector.claim(vector.client)
        for envelope in [vector.envelopeSpacedCredential, vector.envelopeOversizedCredential] {
            #expect(throws: PairingEnvelopeError.invalidCredential) { try claim.openEnvelope(envelope) }
        }
    }

    @Test func refusesAnotherInvitationsEnvelope() throws {
        let cases = PairingVectors.shared.cases
        let first = cases[0], second = cases[1]
        #expect(throws: PairingEnvelopeError.wrongInvitation) {
            try second.claim(first.client).openEnvelope(first.approvedEnvelope)
        }
        // The same secret announcing a different hub: pairing.test.ts's
        // "binds encrypted approval to this key, invitation and destination".
        let moved = try PairingInvitation(
            secret: first.pairingInvitation.secret, origin: HubOrigin("http://another-hub:9180"), tailnet: first.tailnet)
        let movedClaim = PairingClaim(invitation: moved, privateKey: first.claim(first.client).privateKey)
        #expect(throws: PairingEnvelopeError.destinationChanged) {
            try movedClaim.openEnvelope(first.approvedEnvelope)
        }
    }

    @Test func refusesTamperedEnvelopes() throws {
        let vector = PairingVectors.shared.cases[0]
        let claim = vector.claim(vector.client)
        let bytes = Data(hex: vector.approvedEnvelope)!
        // Flip one bit in the nonce, the authenticator, the ciphertext's first
        // and last bytes.
        for offset in [44, 67, 68, 84, bytes.count - 1] {
            var tampered = bytes
            tampered[offset] ^= 1
            #expect(throws: PairingEnvelopeError.authenticationFailed) { try claim.openEnvelope(tampered.hex) }
        }
        // The sender key: any change breaks authentication.
        var sender = bytes
        sender[12] ^= 1
        #expect(throws: PairingEnvelopeError.self) { try claim.openEnvelope(sender.hex) }
        // The invitation prefix.
        var prefix = bytes
        prefix[4] ^= 1
        #expect(throws: PairingEnvelopeError.wrongInvitation) { try claim.openEnvelope(prefix.hex) }
        var magic = bytes
        magic[3] = UInt8(ascii: "2")
        #expect(throws: PairingEnvelopeError.wrongInvitation) { try claim.openEnvelope(magic.hex) }
    }

    @Test func refusesALowOrderSenderKey() {
        let vector = PairingVectors.shared.cases[0]
        let claim = vector.claim(vector.client)
        var bytes = Data(hex: vector.approvedEnvelope)!
        // Zero and one are points of small order: the shared secret is zero.
        for point in [Data(count: 32), Data([1] + Array(repeating: 0, count: 31))] {
            bytes.replaceSubrange(12..<44, with: point)
            #expect(throws: PairingEnvelopeError.lowOrderSenderKey) { try claim.openEnvelope(bytes.hex) }
        }
    }

    @Test func refusesMalformedHex() {
        let vector = PairingVectors.shared.cases[0]
        let claim = vector.claim(vector.client)
        let valid = vector.approvedEnvelope
        let tooLong = Data(hex: valid)! + Data(count: 1153 - Data(hex: valid)!.count)
        for envelope in ["", valid.uppercased(), String(valid.dropLast()), "zz" + valid.dropFirst(2), String(valid.prefix(182)), tooLong.hex] {
            #expect(throws: PairingEnvelopeError.self) { try claim.openEnvelope(envelope) }
        }
    }
}
