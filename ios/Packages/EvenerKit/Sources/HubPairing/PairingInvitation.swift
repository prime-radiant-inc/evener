import Foundation

/// The text or bytes are not a usable pairing invitation.
public struct PairingInvitationError: Error, Equatable, Sendable {}

/// A hub's pairing invitation, read from the QR text the hub shows
/// (`EVENER-INVITE1:` and the hex of the EVI1 bytes). It names the hub and a
/// short-lived secret, and carries no credential: the hub releases one only
/// after the operator approves this device's claim. See docs/device-pairing.md.
public struct PairingInvitation: Sendable, Equatable {
    static let textPrefix = "EVENER-INVITE1:"
    static let rpcPath = "/rpc"

    /// The 24 random invitation bytes.
    public let secret: Data
    public let origin: HubOrigin
    /// The hub is reached through Tailscale.
    public let tailnet: Bool

    init(secret: Data, origin: HubOrigin, tailnet: Bool) throws(PairingInvitationError) {
        // The wire carries the host in a length byte and a narrow alphabet.
        guard secret.count == 24, (1...255).contains(origin.host.utf8.count),
              origin.host.utf8.allSatisfy({ Self.wireHostBytes.contains($0) })
        else { throw PairingInvitationError() }
        self.secret = secret
        self.origin = origin
        self.tailnet = tailnet
    }

    private static let wireHostBytes = Set("abcdefghijklmnopqrstuvwxyz0123456789.:-".utf8)

    /// Encodes the authenticated hub's invitation for a nearby receiver.
    public init(identifier: String, address: String, tailnet: Bool) throws(PairingInvitationError) {
        guard let secret = Data(pairingHex: identifier, maximumBytes: 24), let origin = try? HubOrigin(address) else {
            throw PairingInvitationError()
        }
        try self.init(secret: secret, origin: origin, tailnet: tailnet)
    }

    public var bytes: Data {
        var data = Data("EVI1".utf8)
        data.append(contentsOf: [flags, UInt8(origin.port >> 8), UInt8(truncatingIfNeeded: origin.port),
                                 UInt8(origin.host.utf8.count), UInt8(Self.rpcPath.utf8.count)])
        data.append(secret)
        data.append(contentsOf: origin.host.utf8)
        data.append(contentsOf: Self.rpcPath.utf8)
        return data
    }

    public var qrText: String { Self.textPrefix + bytes.lowercaseHex }

    /// Reads QR or pasted text. Surrounding whitespace is ignored.
    public init(text: String) throws(PairingInvitationError) {
        let trimmed = text.trimmedLikeJavaScript
        guard trimmed.hasPrefix(Self.textPrefix),
              let bytes = Data(pairingHex: trimmed.dropFirst(Self.textPrefix.count), maximumBytes: 548)
        else { throw PairingInvitationError() }
        try self.init(bytes: bytes)
    }

    /// Reads EVI1 bytes, as decodeInvitation in
    /// appwire-client/typescript/pairing.ts does. The destination must already
    /// be canonical, so the bytes name exactly one hub.
    public init(bytes: Data) throws(PairingInvitationError) {
        let bytes = [UInt8](bytes)
        guard (38...548).contains(bytes.count), bytes.prefix(4).elementsEqual("EVI1".utf8) else {
            throw PairingInvitationError()
        }
        let flags = bytes[4]
        let port = UInt16(bytes[5]) << 8 | UInt16(bytes[6])
        let hostLength = Int(bytes[7])
        let pathLength = Int(bytes[8])
        guard flags <= 3, hostLength > 0, pathLength == Self.rpcPath.utf8.count,
              bytes.count == 33 + hostLength + pathLength, port != 0,
              bytes[(33 + hostLength)...].elementsEqual(Self.rpcPath.utf8)
        else { throw PairingInvitationError() }
        let host = String(decoding: bytes[33..<(33 + hostLength)], as: UTF8.self)
        let scheme = flags & 2 != 0 ? "https" : "http"
        let authorityHost = host.contains(":") ? "[\(host)]" : host
        let origin: HubOrigin
        do {
            origin = try HubOrigin("\(scheme)://\(authorityHost):\(port)")
        } catch {
            throw PairingInvitationError()
        }
        guard origin.host == host else { throw PairingInvitationError() }
        try self.init(secret: Data(bytes[9..<33]), origin: origin, tailnet: flags & 1 != 0)
    }

    /// The EVI1 flags byte: bit 0 tailnet, bit 1 TLS.
    var flags: UInt8 { (tailnet ? 1 : 0) | (origin.scheme == .https ? 2 : 0) }
}

/// What a scanned QR code or pasted text asks for.
public enum PairingCode: Sendable, Equatable {
    /// Pair through the hub's approval flow.
    case invitation(PairingInvitation)
    /// Exchange a single-use sign-in link for a hub credential.
    case signInLink(SignInLink)
    /// Connect at once with the credential the link carries.
    case credential(HubCredential)

    /// Text with the invitation prefix is an invitation or nothing; any other
    /// text is a single-use sign-in link, a direct pairing link, or nothing.
    public init?(scanned text: String) {
        let trimmed = String(text.trimmedLikeJavaScript)
        if trimmed.hasPrefix(PairingInvitation.textPrefix) {
            guard let invitation = try? PairingInvitation(text: trimmed) else { return nil }
            self = .invitation(invitation)
        } else if let link = try? SignInLink(pairingLink: trimmed) {
            self = .signInLink(link)
        } else if let credential = try? HubCredential(pairingLink: trimmed) {
            self = .credential(credential)
        } else {
            return nil
        }
    }
}
