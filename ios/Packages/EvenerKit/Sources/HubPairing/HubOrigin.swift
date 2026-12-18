import Foundation

/// Why a hub origin was refused. The raw values are the codes the Go hub
/// (internal/hubendpoint) and the TypeScript client (hubOrigin.ts) report.
/// An error never carries the input, which may hold a credential.
public enum HubOriginError: String, Error, Sendable {
    case empty, control, scheme, host, userinfo, path, query, fragment, wildcard, port
    case scopedHost = "scoped_host"
}

/// A validated, canonical HTTP(S) hub origin: scheme, host and port, with no
/// credentials, path, query or fragment.
///
/// Parsing follows appwire-client/typescript/hubOrigin.ts: the literal input
/// is checked first, because a browser URL parser would silently repair dot
/// paths, numeric hosts, empty delimiters and backslashes that must instead be
/// refused. The host is then canonicalized the way a WHATWG URL parser does.
public struct HubOrigin: Sendable, Hashable, CustomStringConvertible {
    public enum Scheme: String, Sendable {
        case http, https
    }

    public let scheme: Scheme
    /// The canonical host: lowercase ASCII, IDNA-encoded, an IPv4 address in
    /// dotted decimal, or an IPv6 address without brackets.
    public let host: String
    /// The effective port, including the scheme's default.
    public let port: UInt16
    /// The origin as a browser serializes it, for example
    /// `https://[fd7a:115c:a1e0::1]:9180` or `http://hub.example`.
    public let serialized: String
    /// The hub's AppWire WebSocket endpoint: ws or wss, path /rpc.
    public let webSocketURL: URL
    /// The hub's root page, `<serialized>/`.
    public let root: URL

    public var description: String { serialized }

    /// Whether the host is this device, a local network or a tailnet:
    /// loopback, RFC 1918, link-local, carrier-grade NAT (Tailscale), a
    /// single-label name, or a `.local`, `.localhost` or `.ts.net` name.
    public var isLocal: Bool {
        // Only explicit local checks may ignore one DNS root dot; "myhost." stays a DNS name.
        let explicit = host.hasSuffix(".") ? String(host.dropLast()) : host
        if let address = IPv4Address(dotted: Substring(explicit)) { return address.isLocal }
        if host.contains(":") { return IPv6Address.isLocalCanonical(host) }
        if explicit == "localhost" || explicit.hasSuffix(".localhost") { return true }
        if !host.contains(".") { return true }
        return explicit == "home.arpa" || explicit.hasSuffix(".home.arpa")
            || explicit.hasSuffix(".local") || explicit.hasSuffix(".ts.net")
    }

    /// Whether a credential may travel this origin's transport: HTTPS, or
    /// plain HTTP to a local network host.
    public var permitsCleartext: Bool { scheme == .https || isLocal }

    public init(_ raw: String) throws(HubOriginError) {
        // Delimiters are found by code point, as the references do. Swift's
        // Character operations would miss one followed by a combining mark.
        let scalars = raw.unicodeScalars
        if raw.isEmpty { throw .empty }
        if scalars.contains(where: \.isControlOrWhitespace) { throw .control }
        if scalars.contains("\\") { throw .path }
        guard let schemeEnd = scalars.firstRange(of: "://".unicodeScalars), schemeEnd.lowerBound > raw.startIndex else {
            throw .scheme
        }
        guard let scheme = Scheme(rawValue: raw[..<schemeEnd.lowerBound].lowercased()) else {
            throw .scheme
        }
        let rest = raw[schemeEnd.upperBound...]
        if rest.unicodeScalars.contains("?") { throw .query }
        if rest.unicodeScalars.contains("#") { throw .fragment }
        let authority: Substring
        if let slash = rest.unicodeScalars.firstIndex(of: "/") {
            if !rest.unicodeScalars[slash...].elementsEqual("/".unicodeScalars) { throw .path }
            authority = rest[..<slash]
        } else {
            authority = rest
        }
        if authority.isEmpty { throw .host }
        if authority.unicodeScalars.contains("@") { throw .userinfo }

        let authorityScalars = authority.unicodeScalars
        let bracketed = authorityScalars.first == "["
        let rawHost: Substring
        var rawPort: Substring?
        if bracketed {
            guard let closing = authorityScalars.firstIndex(of: "]") else { throw .host }
            rawHost = authority[authorityScalars.index(after: authority.startIndex)..<closing]
            let suffix = authorityScalars[authorityScalars.index(after: closing)...]
            if !suffix.isEmpty {
                guard suffix.first == ":" else { throw .host }
                rawPort = Substring(suffix.dropFirst())
            }
            if rawHost.unicodeScalars.contains("%") { throw .scopedHost }
        } else {
            let parts = authorityScalars.split(separator: ":", omittingEmptySubsequences: false)
            if parts.count > 2 { throw .host }
            rawHost = Substring(parts[0])
            rawPort = parts.count == 2 ? Substring(parts[1]) : nil
        }
        if rawHost.isEmpty { throw .host }

        let port: UInt16
        if let rawPort {
            // Leading zeros are allowed, as in Go's ParseUint and the browser.
            let significant = rawPort.drop { $0 == "0" }
            guard !rawPort.isEmpty, rawPort.allSatisfy(\.isASCIIDigit), significant.count <= 5,
                  let value = UInt16(exactly: Int(significant) ?? 0), value >= 1
            else { throw .port }
            port = value
        } else {
            port = scheme == .https ? 443 : 80
        }

        let host = bracketed ? try Self.canonicalIPv6(rawHost) : try Self.canonicalDomain(rawHost)
        try self.init(scheme: scheme, host: host, port: port)
    }

    private init(scheme: Scheme, host: String, port: UInt16) throws(HubOriginError) {
        let authorityHost = host.contains(":") ? "[\(host)]" : host
        let isDefaultPort = (scheme == .http && port == 80) || (scheme == .https && port == 443)
        let authority = isDefaultPort ? authorityHost : "\(authorityHost):\(port)"
        let webSocketScheme = scheme == .https ? "wss" : "ws"
        // A WHATWG parser accepts a few ASCII punctuation characters in a host
        // that Foundation's URL does not. Such a host cannot be dialed from
        // here, so it is refused rather than half-supported.
        let serialized = "\(scheme.rawValue)://\(authority)"
        guard let webSocketURL = URL(string: "\(webSocketScheme)://\(authority)/rpc"),
            let root = URL(string: serialized + "/")
        else { throw .host }
        self.scheme = scheme
        self.host = host
        self.port = port
        self.serialized = serialized
        self.webSocketURL = webSocketURL
        self.root = root
    }

    /// The URL of `path` on this hub, followed by `query` in order.
    ///
    /// `path` and every query name and value are plain text, escaped here:
    /// a path may hold any characters (it can name a file an agent chose), and
    /// a query value reads back unchanged through Go's url.QueryUnescape. A
    /// path that does not start with a slash gets one, so the URL always
    /// stays on this hub.
    public func url(path: String, query: [(name: String, value: String)] = []) -> URL {
        var text = serialized
        if !path.hasPrefix("/") { text += "/" }
        text += URLComponentEscaping.escape(path, keeping: { $0 == UInt8(ascii: "/") })
        if !query.isEmpty {
            text += "?"
            text += query.map { URLComponentEscaping.escape($0.name) + "=" + URLComponentEscaping.escape($0.value) }
                .joined(separator: "&")
        }
        // Everything after the origin is now unreserved characters, "%XX",
        // "/", "?", "=" and "&", and init proved the origin forms a URL, so
        // this parse cannot fail; the root is only there to avoid a trap.
        return URL(string: text) ?? root
    }

    // MARK: - Hosts

    private static func canonicalIPv6(_ literal: Substring) throws(HubOriginError) -> String {
        guard let address = IPv6Address(literal) else { throw .host }
        // :: and ::ffff:0.0.0.0 both mean "every interface".
        if address.isUnspecified || address.isMappedUnspecified { throw .wildcard }
        return address.canonical
    }

    /// WHATWG domain handling: percent-decode, map to ASCII with UTS 46, refuse
    /// forbidden code points, and refuse every spelling that ends in a number
    /// except a literal canonical dotted IPv4 address, which a browser would
    /// otherwise reinterpret (127.1, 2130706433, fullwidth digits).
    private static func canonicalDomain(_ literal: Substring) throws(HubOriginError) -> String {
        if let address = IPv4Address(dotted: literal) {
            if address.isUnspecified { throw .wildcard }
            return String(literal)
        }
        // Forbidden code points are refused before mapping too, so a decoded
        // delimiter cannot cut the host short when Foundation parses it.
        guard let decoded = String(literal).removingPercentEncoding, !decoded.isEmpty,
              !decoded.unicodeScalars.contains(where: \.isForbiddenInDomain)
        else { throw .host }
        let ascii: String
        if decoded.unicodeScalars.allSatisfy(\.isASCII) {
            ascii = decoded.lowercased()
        } else {
            // Foundation applies UTS 46 nontransitional mapping and Punycode
            // to a non-ASCII host, as a WHATWG URL parser does.
            guard let mapped = URL(string: "http://\(decoded)/")?.host(percentEncoded: false),
                  mapped.unicodeScalars.allSatisfy(\.isASCII)
            else { throw .host }
            ascii = mapped.lowercased()
        }
        if ascii.isEmpty || ascii.unicodeScalars.contains(where: \.isForbiddenInDomain) { throw .host }
        let numeric = ascii.hasSuffix(".") ? ascii.dropLast() : Substring(ascii)
        // A literal canonical dotted IPv4 keeps its one DNS root dot only
        // as spelling. Mapped or percent-spelled numeric hosts stay refused.
        if literal == ascii, let address = IPv4Address(dotted: numeric) {
            if address.isUnspecified { throw .wildcard }
            return String(numeric)
        }
        if IPv4Address(dotted: numeric)?.isUnspecified == true { throw .wildcard }
        if endsInNumber(numeric) { throw .host }
        return ascii
    }

    /// The WHATWG ends-in-a-number check, on a host with any root dot removed.
    private static func endsInNumber(_ host: Substring) -> Bool {
        let last = host.split(separator: ".", omittingEmptySubsequences: false).last ?? ""
        if last.isEmpty { return false }
        if last.allSatisfy(\.isASCIIDigit) { return true }
        let lower = last.lowercased()
        return lower.hasPrefix("0x") && lower.dropFirst(2).allSatisfy(\.isHexDigit)
    }
}

/// The hub's origin would carry its credential over a public network in clear.
public struct InsecureHubTransportError: Error, Equatable, Sendable {
    public let origin: HubOrigin

    public init(origin: HubOrigin) {
        self.origin = origin
    }
}

/// A strict dotted-decimal IPv4 address: four decimal parts, no leading zeros.
struct IPv4Address {
    let octets: [UInt8]

    init(octets: [UInt8]) {
        self.octets = octets
    }

    init?(dotted: Substring) {
        let parts = dotted.split(separator: ".", omittingEmptySubsequences: false)
        guard parts.count == 4 else { return nil }
        var octets: [UInt8] = []
        for part in parts {
            guard (1...3).contains(part.count), part.allSatisfy(\.isASCIIDigit),
                  part == "0" || part.first != "0",
                  let value = UInt8(part)
            else { return nil }
            octets.append(value)
        }
        self.octets = octets
    }

    var isUnspecified: Bool { octets.allSatisfy { $0 == 0 } }

    var isLocal: Bool {
        let a = octets[0], b = octets[1]
        return a == 127 || a == 10
            || (a == 172 && (16...31).contains(b))
            || (a == 192 && b == 168)
            || (a == 169 && b == 254)
            || (a == 100 && (64...127).contains(b))
    }
}

/// An IPv6 address parsed with inet_pton and serialized the WHATWG way:
/// lowercase hex without leading zeros, the first longest run of two or more
/// zero pieces compressed to `::`, and embedded IPv4 written as hex.
struct IPv6Address {
    let pieces: [UInt16]

    init?(_ literal: Substring) {
        // inet_pton is laxer than a WHATWG parser: it stops at a NUL or a
        // scope, and takes leading zeros in embedded IPv4. Allow only the
        // characters a WHATWG IPv6 address may hold, and embedded IPv4 only
        // in strict dotted decimal.
        guard literal.unicodeScalars.allSatisfy({ $0.isASCII && (Character($0).isHexDigit || $0 == ":" || $0 == ".") })
        else { return nil }
        if literal.contains("."), IPv4Address(dotted: literal.split(separator: ":").last ?? "") == nil { return nil }
        var storage = in6_addr()
        guard inet_pton(AF_INET6, String(literal), &storage) == 1 else { return nil }
        let bytes = withUnsafeBytes(of: storage) { Array($0) }
        pieces = stride(from: 0, to: 16, by: 2).map { UInt16(bytes[$0]) << 8 | UInt16(bytes[$0 + 1]) }
    }

    var isUnspecified: Bool { pieces.allSatisfy { $0 == 0 } }

    var isMappedUnspecified: Bool { pieces == [0, 0, 0, 0, 0, 0xffff, 0, 0] }

    /// Whether the canonical spelling `HubOrigin` holds is loopback,
    /// unique-local, link-local, or an IPv4-mapped local address.
    static func isLocalCanonical(_ host: String) -> Bool {
        if host == "::1" { return true }
        let first = host.split(separator: ":", maxSplits: 1).first.map(String.init) ?? ""
        if let value = UInt16(first, radix: 16),
           (value & 0xfe00) == 0xfc00 || (value & 0xffc0) == 0xfe80 { return true }
        // WHATWG serializes an IPv4-mapped address as two hex pieces.
        guard host.hasPrefix("::ffff:") else { return false }
        let pieces = host.dropFirst("::ffff:".count).split(separator: ":")
        guard pieces.count == 2,
              let high = UInt16(pieces[0], radix: 16),
              let low = UInt16(pieces[1], radix: 16)
        else { return false }
        return IPv4Address(octets: [UInt8(high >> 8), UInt8(high & 0xff), UInt8(low >> 8), UInt8(low & 0xff)]).isLocal
    }

    var canonical: String {
        var compressStart = -1
        var compressLength = 1
        var index = 0
        while index < 8 {
            var end = index
            while end < 8, pieces[end] == 0 { end += 1 }
            if end - index > compressLength {
                compressStart = index
                compressLength = end - index
            }
            index = max(end, index + 1)
        }
        var output = ""
        var position = 0
        while position < 8 {
            if position == compressStart {
                output += position == 0 ? "::" : ":"
                position += compressLength
                continue
            }
            output += String(pieces[position], radix: 16)
            if position < 7 { output += ":" }
            position += 1
        }
        return output
    }
}

extension Unicode.Scalar {
    var isControlOrWhitespace: Bool {
        properties.generalCategory == .control || properties.isWhitespace
    }

    /// WHATWG forbidden domain code points.
    var isForbiddenInDomain: Bool {
        value <= 0x20 || value == 0x7F || "#%/:<>?@[\\]^|".unicodeScalars.contains(self)
    }
}

extension Character {
    var isASCIIDigit: Bool { isASCII && isNumber }
}
