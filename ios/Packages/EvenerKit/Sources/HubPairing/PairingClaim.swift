import CTweetNaCl
import CryptoKit
import Foundation

/// The code the person compares with the one the hub shows before approving:
/// the first 16 bytes of SHA-512 over "evener-pairing-v1", the invitation
/// secret and this device's public key, as eight groups of four lowercase hex
/// digits. The device computes it itself and never takes one from the network.
public struct ComparisonCode: Sendable, Hashable, CustomStringConvertible {
    /// Eight groups of four hex digits, in order.
    public let groups: [String]

    /// The groups joined with hyphens, the form the hub's claim reply uses.
    public var text: String { groups.joined(separator: "-") }

    public var description: String { text }

    public init?(invitation: PairingInvitation, publicKeyHex: String) {
        guard let key = Data(pairingHex: publicKeyHex, maximumBytes: 32), key.count == 32 else { return nil }
        self.init(invitationSecret: invitation.secret, publicKey: key)
    }

    init(invitationSecret: Data, publicKey: Data) {
        let digest = Array(SHA512.hash(data: Data("evener-pairing-v1".utf8) + invitationSecret + publicKey))
        groups = (0..<8).map { Data(digest[($0 * 2)..<($0 * 2 + 2)]).lowercaseHex }
    }
}

/// Why an approved envelope could not be used. Nothing from it is saved.
public enum PairingEnvelopeError: Error, Equatable, Sendable {
    /// Not lowercase hex of an envelope's size.
    case malformed
    /// Not an EVP1 envelope for this invitation.
    case wrongInvitation
    /// The sender's key is a low-order point.
    case lowOrderSenderKey
    /// The box did not open with this device's key.
    case authenticationFailed
    /// The settings inside name a different hub, port, scheme or tailnet flag
    /// than the invitation.
    case destinationChanged
    /// The credential inside is not 1–511 printable, non-space ASCII bytes.
    case invalidCredential
}

/// This device's claim on an invitation: a fresh X25519 key used only for this
/// invitation, and the comparison code it implies. Polling keeps the same
/// claim, so a lost reply never strands an approval. Releasing the claim
/// discards the key.
public struct PairingClaim: Sendable {
    public let invitation: PairingInvitation
    /// This device's 32-byte X25519 public key.
    public let publicKey: Data
    public let comparison: ComparisonCode
    let privateKey: Curve25519.KeyAgreement.PrivateKey

    public init(invitation: PairingInvitation) {
        self.init(invitation: invitation, privateKey: Curve25519.KeyAgreement.PrivateKey())
    }

    init(invitation: PairingInvitation, privateKey: Curve25519.KeyAgreement.PrivateKey) {
        self.invitation = invitation
        self.privateKey = privateKey
        publicKey = privateKey.publicKey.rawRepresentation
        comparison = ComparisonCode(invitationSecret: invitation.secret, publicKey: publicKey)
    }

    /// Opens the hub's approved envelope (EVP1): checks it belongs to this
    /// invitation, opens the NaCl box with this claim's key, and checks the
    /// settings inside name exactly the invitation's hub. Follows
    /// openPairingEnvelope in appwire-client/typescript/pairing.ts.
    public func openEnvelope(_ envelopeHex: String) throws(PairingEnvelopeError) -> HubCredential {
        guard let envelope = Data(pairingHex: envelopeHex, maximumBytes: 1152).map(Array.init), envelope.count >= 92 else {
            throw .malformed
        }
        guard envelope.prefix(4).elementsEqual("EVP1".utf8), envelope[4..<12].elementsEqual(invitation.secret.prefix(8)) else {
            throw .wrongInvitation
        }
        let sender = Array(envelope[12..<44])
        let nonce = Array(envelope[44..<68])
        let boxed = Array(envelope[68...])
        var secretKey = Array(privateKey.rawRepresentation)
        var plain = [UInt8](repeating: 0, count: boxed.count - 16)
        defer {
            secretKey.withUnsafeMutableBytes { _ = memset_s($0.baseAddress, $0.count, 0, $0.count) }
            plain.withUnsafeMutableBytes { _ = memset_s($0.baseAddress, $0.count, 0, $0.count) }
        }
        let result = evener_box_open(&plain, boxed, boxed.count, nonce, sender, secretKey)
        switch result {
        case EVENER_BOX_OPEN_OK: break
        case EVENER_BOX_OPEN_LOW_ORDER_KEY: throw .lowOrderSenderKey
        default: throw .authenticationFailed
        }
        return try settings(in: plain)
    }

    /// The plaintext settings: version 1, flags, port, host length, path
    /// length, credential length, then host, path and credential.
    private func settings(in plain: [UInt8]) throws(PairingEnvelopeError) -> HubCredential {
        guard plain.count >= 8 else { throw .destinationChanged }
        let hostLength = Int(plain[4])
        let pathLength = Int(plain[5])
        let tokenLength = Int(plain[6]) << 8 | Int(plain[7])
        let origin = invitation.origin
        guard plain[0] == 1, plain[1] == invitation.flags,
              UInt16(plain[2]) << 8 | UInt16(plain[3]) == origin.port,
              plain.count == 8 + hostLength + pathLength + tokenLength,
              plain[8..<(8 + hostLength)].elementsEqual(origin.host.utf8),
              plain[(8 + hostLength)..<(8 + hostLength + pathLength)].elementsEqual(PairingInvitation.rpcPath.utf8)
        else { throw .destinationChanged }
        let token = plain[(8 + hostLength + pathLength)...]
        guard (1...511).contains(token.count), token.allSatisfy({ (0x21...0x7E).contains($0) }) else {
            throw .invalidCredential
        }
        return HubCredential(origin: origin, token: String(decoding: token, as: UTF8.self))
    }
}
