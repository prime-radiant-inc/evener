import Foundation

/// A hub's origin and the credential that opens it. A direct pairing
/// link, an approved invitation and a hand-typed address all produce one.
public struct HubCredential: Sendable, Equatable {
    public let origin: HubOrigin
    /// The bearer credential: this device's own secret, or the hub's token when
    /// an older hub paired it. Empty only for a hand-typed hub that runs
    /// without authentication.
    public let token: String

    init(origin: HubOrigin, token: String) {
        self.origin = origin
        self.token = token
    }
}

// The token opens the hub, so printing, logging or dumping a credential shows
// only where it points.
extension HubCredential: CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public var description: String { "HubCredential(\(origin.serialized))" }
    public var debugDescription: String { description }
    public var customMirror: Mirror { Mirror(self, children: ["origin": origin]) }
}

/// The text is not a hub pairing link. Carries nothing from the input, which
/// holds a credential.
public struct PairingLinkError: Error, Equatable, Sendable {}

extension HubCredential {
    /// Reads a hub's direct pairing link, `<origin>/auth/<token>`, as the hub
    /// shows it in a QR code or as text (hubedge.AuthURLFor). It carries the
    /// credential itself, so using it connects with no approval step.
    ///
    /// Follows parsePairingURL in mobile-native/src/connection.ts: the link
    /// must already be in the exact form a browser would keep, so nothing in
    /// it is silently repaired.
    public init(pairingLink text: String) throws(PairingLinkError) {
        let parsed = try Self.parseCanonicalAuthPath(text, prefix: "/auth/")
        self.init(origin: parsed.origin, token: parsed.token)
    }

    fileprivate static func parseCanonicalAuthPath(
        _ text: String, prefix: String
    ) throws(PairingLinkError) -> (origin: HubOrigin, token: String) {
        if text.isEmpty || text.unicodeScalars.contains(where: \.isPairingControl) || text.contains("\\") {
            throw PairingLinkError()
        }
        // ^(https?)://([^/?#]+)(/[^?#]*)$, with a lowercase scheme.
        let scheme: String
        if text.hasPrefix("https://") {
            scheme = "https"
        } else if text.hasPrefix("http://") {
            scheme = "http"
        } else {
            throw PairingLinkError()
        }
        let rest = text.dropFirst(scheme.count + 3)
        guard let slash = rest.firstIndex(of: "/") else { throw PairingLinkError() }
        let authority = rest[..<slash]
        let path = rest[slash...]
        if authority.isEmpty || authority.contains("@") || path.contains("?") || path.contains("#") {
            throw PairingLinkError()
        }
        guard Self.isKeptVerbatimByBrowsers(path), path.hasPrefix(prefix) else { throw PairingLinkError() }
        let escapedToken = path.dropFirst(prefix.count)
        guard !escapedToken.isEmpty, !escapedToken.contains("/"),
              let token = String(escapedToken).removingPercentEncoding,
              !token.isEmpty, !token.unicodeScalars.contains(where: \.isPairingControl)
        else { throw PairingLinkError() }
        do {
            return (origin: try HubOrigin("\(scheme)://\(authority)"), token: token)
        } catch {
            throw PairingLinkError()
        }
    }

    /// Whether a WHATWG URL parser leaves this path exactly as written. The
    /// reference compares URL.pathname with the literal path; a parser
    /// percent-encodes these characters and resolves dot segments, so either
    /// one means the link is not in its canonical form.
    private static func isKeptVerbatimByBrowsers(_ path: Substring) -> Bool {
        if path.unicodeScalars.contains(where: { !$0.isASCII || " \"<>`{}^".unicodeScalars.contains($0) }) {
            return false
        }
        let dotSegments: Set<String> = [".", "%2e", "..", ".%2e", "%2e.", "%2e%2e"]
        return !path.split(separator: "/", omittingEmptySubsequences: false)
            .contains { dotSegments.contains($0.lowercased()) }
    }
}

/// A hub's single-use sign-in link, `<origin>/auth/code/<code>`, as printed by
/// `evener hub` and `evener hub login-url` or created in Settings. Unlike a
/// direct pairing link, its code works once within ten minutes and is exchanged
/// for a revocable bearer credential before saving the hub.
public struct SignInLink: Sendable, Equatable {
    public let origin: HubOrigin
    public let code: String

    public init(pairingLink text: String) throws(PairingLinkError) {
        let parsed = try HubCredential.parseCanonicalAuthPath(text, prefix: "/auth/code/")
        self.origin = parsed.origin
        self.code = parsed.token
    }

    var exchangeURL: URL {
        let escaped = URLComponentEscaping.escape(code)
        return URL(string: "\(origin.serialized)/auth/code/\(escaped)") ?? origin.root
    }
}

extension SignInLink: CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public var description: String { "SignInLink(\(origin.serialized))" }
    public var debugDescription: String { description }
    public var customMirror: Mirror { Mirror(self, children: ["origin": origin]) }
}

/// Why a hand-typed hub was refused.
public enum ManualEntryError: Error, Equatable, Sendable {
    case address(HubOriginError)
    /// The token spans more than one line.
    case token
}

extension HubCredential {
    /// A hub address and token typed by hand. Both are trimmed; the address
    /// must be a hub origin and the token a single line, which may be empty.
    /// Mirrors mobile-native's AddHub and HubProfiles.save.
    public init(address: String, token: String) throws(ManualEntryError) {
        let origin: HubOrigin
        do {
            origin = try HubOrigin(String(address.trimmedLikeJavaScript))
        } catch {
            throw .address(error)
        }
        let token = token.trimmedLikeJavaScript
        if token.unicodeScalars.contains(where: { $0 == "\n" || $0 == "\r" }) { throw .token }
        self.init(origin: origin, token: String(token))
    }
}

extension Unicode.Scalar {
    /// The reference's control test for pairing links and tokens: C0 and DEL.
    var isPairingControl: Bool { value <= 0x1F || value == 0x7F }
}
