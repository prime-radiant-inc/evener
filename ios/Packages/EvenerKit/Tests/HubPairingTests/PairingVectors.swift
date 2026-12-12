import CryptoKit
import Foundation
import Testing
@testable import HubPairing

/// Fixtures/pairing-vectors.json, produced by the Go hub's own claim handler
/// and sealer. See Fixtures/README.md.
struct PairingVectors: Decodable {
    struct Key: Decodable {
        let secretKey: String
        let publicKey: String
    }

    struct Case: Decodable, CustomTestStringConvertible, Sendable {
        let name: String
        let invitation: String
        let origin: String
        let tailnet: Bool
        let token: String
        let client: Key
        let rival: Key
        let pendingReply: String
        let approvedReply: String
        let rejectedReply: String
        let comparison: String
        let rivalComparison: String
        let envelopeForRival: String
        let envelopeForeignHost: String
        let envelopeForeignFlags: String
        let envelopeForeignPort: String
        let envelopeForeignScheme: String
        let envelopeSpacedCredential: String
        let envelopeOversizedCredential: String

        var testDescription: String { name }

        var pairingInvitation: PairingInvitation {
            try! PairingInvitation(secret: Data(hex: invitation)!, origin: HubOrigin(origin), tailnet: tailnet)
        }

        func claim(_ key: Key) -> PairingClaim {
            let privateKey = try! Curve25519.KeyAgreement.PrivateKey(rawRepresentation: Data(hex: key.secretKey)!)
            return PairingClaim(invitation: pairingInvitation, privateKey: privateKey)
        }

        var approvedEnvelope: String {
            let reply = try! JSONSerialization.jsonObject(with: Data(approvedReply.utf8)) as! [String: String]
            return reply["envelope"]!
        }
    }

    let expiredReply: String
    let healthReply: String
    let cases: [Case]

    static let shared: PairingVectors = {
        let url = Bundle.module.url(forResource: "Fixtures/pairing-vectors", withExtension: "json")!
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try! decoder.decode(PairingVectors.self, from: Data(contentsOf: url))
    }()
}

/// Fixtures/invitation-vectors.json: the QR text the TypeScript reference
/// encoder (invitationText) writes for each hub-created invitation in
/// pairing-vectors.json, and for the destinations pairing.test.ts covers.
struct InvitationVectors: Decodable {
    struct Case: Decodable, CustomTestStringConvertible, Sendable {
        let name: String
        let invitation: String
        let origin: String
        let tailnet: Bool
        let text: String

        var testDescription: String { name }
    }

    let cases: [Case]

    static let shared: InvitationVectors = {
        let url = Bundle.module.url(forResource: "Fixtures/invitation-vectors", withExtension: "json")!
        return try! JSONDecoder().decode(InvitationVectors.self, from: Data(contentsOf: url))
    }()
}

extension Data {
    init?(hex: String) {
        guard hex.count.isMultiple(of: 2) else { return nil }
        var bytes: [UInt8] = []
        var index = hex.startIndex
        while index < hex.endIndex {
            let next = hex.index(index, offsetBy: 2)
            guard let byte = UInt8(hex[index..<next], radix: 16) else { return nil }
            bytes.append(byte)
            index = next
        }
        self.init(bytes)
    }

    var hex: String { map { String(format: "%02x", $0) }.joined() }
}
