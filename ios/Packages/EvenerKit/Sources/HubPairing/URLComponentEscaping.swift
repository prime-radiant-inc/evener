/// Percent-encoding for text placed in a URL path segment or a query name or
/// value.
public enum URLComponentEscaping {
    /// `text` with every UTF-8 byte percent-encoded except the RFC 3986
    /// unreserved characters (letters, digits, `-`, `.`, `_`, `~`). Go's
    /// url.PathUnescape and url.QueryUnescape both read the result back as
    /// `text`; in particular "+" becomes "%2B", which a Go query never reads
    /// as a space.
    public static func escape(_ text: String) -> String {
        escape(text, keeping: { _ in false })
    }

    static func escape(_ text: String, keeping kept: (UInt8) -> Bool) -> String {
        var escaped = ""
        escaped.reserveCapacity(text.utf8.count)
        for byte in text.utf8 {
            if isUnreserved(byte) || kept(byte) {
                escaped.unicodeScalars.append(Unicode.Scalar(byte))
            } else {
                escaped += "%"
                escaped += hexDigits[Int(byte >> 4)]
                escaped += hexDigits[Int(byte & 0x0F)]
            }
        }
        return escaped
    }

    private static let hexDigits = "0123456789ABCDEF".map(String.init)

    private static func isUnreserved(_ byte: UInt8) -> Bool {
        switch byte {
        case UInt8(ascii: "A")...UInt8(ascii: "Z"), UInt8(ascii: "a")...UInt8(ascii: "z"),
            UInt8(ascii: "0")...UInt8(ascii: "9"), UInt8(ascii: "-"), UInt8(ascii: "."), UInt8(ascii: "_"),
            UInt8(ascii: "~"):
            true
        default:
            false
        }
    }
}
