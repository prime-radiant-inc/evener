import CryptoKit
import Foundation
@testable import HubPairing

/// The Go hub's own pairing vectors and the reference encoder's invitation
/// text for them, read in place from HubPairingTests/Fixtures so there is one
/// copy. That directory's README says how they are made.
struct PairingFixtures {
    struct Key: Decodable {
        let secretKey: String
    }

    struct Invitation: Decodable, Sendable {
        let name: String
        /// The invitation as the hub's web UI writes it into its QR code.
        var text = ""
        /// The invitation's secret, as the hub's claim route takes it.
        let invitation: String
        let origin: String
        let token: String
        /// The device key the recorded replies were made for.
        let client: Key
        let pendingReply: String
        let approvedReply: String
        let rejectedReply: String
        let comparison: String
        let rivalComparison: String
        /// A credential sealed for another device's key.
        let envelopeForRival: String

        private enum CodingKeys: String, CodingKey {
            case name, invitation, origin, token, client, pendingReply, approvedReply, rejectedReply
            case comparison, rivalComparison, envelopeForRival
        }

        /// The claim a device holding the recorded key makes.
        func claim(_ invitation: PairingInvitation) -> PairingClaim {
            let key = Data(pairingHex: client.secretKey, maximumBytes: 32)!
            return PairingClaim(invitation: invitation, privateKey: try! Curve25519.KeyAgreement.PrivateKey(rawRepresentation: key))
        }
    }

    let expiredReply: String
    let healthReply: String
    /// A plain HTTP hub on a tailnet.
    let invitation: Invitation

    static let shared = PairingFixtures()

    private init() {
        struct Vectors: Decodable {
            let expiredReply: String
            let healthReply: String
            let cases: [Invitation]
        }
        struct Texts: Decodable {
            struct Case: Decodable {
                let name: String
                let text: String
            }
            let cases: [Case]
        }
        // .../Tests/EvenerCoreTests/Hubs/Support/PairingFixtures.swift
        let tests = URL(filePath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let fixtures = tests.appending(path: "HubPairingTests/Fixtures")
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let vectors = try! decoder.decode(
            Vectors.self, from: Data(contentsOf: fixtures.appending(path: "pairing-vectors.json")))
        let texts = try! JSONDecoder().decode(
            Texts.self, from: Data(contentsOf: fixtures.appending(path: "invitation-vectors.json")))
        expiredReply = vectors.expiredReply
        healthReply = vectors.healthReply
        var invitation = vectors.cases[0]
        invitation.text = texts.cases.first { $0.name == invitation.name }!.text
        self.invitation = invitation
    }
}
