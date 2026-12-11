import Foundation

extension Data {
    /// Decodes pairing hex as the reference's fromHex does: non-empty, even
    /// length, lowercase digits only, at most `maximumBytes` bytes.
    init?(pairingHex text: some StringProtocol, maximumBytes: Int) {
        let digits = Array(text.utf8)
        guard !digits.isEmpty, digits.count.isMultiple(of: 2), digits.count <= maximumBytes * 2 else { return nil }
        var bytes = [UInt8]()
        bytes.reserveCapacity(digits.count / 2)
        for index in stride(from: 0, to: digits.count, by: 2) {
            guard let high = Self.lowercaseHexValue(digits[index]), let low = Self.lowercaseHexValue(digits[index + 1]) else {
                return nil
            }
            bytes.append(high << 4 | low)
        }
        self.init(bytes)
    }

    private static func lowercaseHexValue(_ digit: UInt8) -> UInt8? {
        switch digit {
        case UInt8(ascii: "0")...UInt8(ascii: "9"): digit - UInt8(ascii: "0")
        case UInt8(ascii: "a")...UInt8(ascii: "f"): digit - UInt8(ascii: "a") + 10
        default: nil
        }
    }

    var lowercaseHex: String {
        let digits = Array("0123456789abcdef".utf8)
        var output = [UInt8]()
        output.reserveCapacity(count * 2)
        for byte in self {
            output.append(digits[Int(byte >> 4)])
            output.append(digits[Int(byte & 0x0F)])
        }
        return String(decoding: output, as: UTF8.self)
    }
}

extension String {
    /// JavaScript's String.prototype.trim, which the reference applies to
    /// scanned and typed text: Unicode White_Space other than U+0085, and the
    /// byte order mark.
    var trimmedLikeJavaScript: Substring {
        func isTrimmed(_ scalar: Unicode.Scalar) -> Bool {
            scalar == "\u{FEFF}" || (scalar.properties.isWhitespace && scalar != "\u{0085}")
        }
        let scalars = unicodeScalars
        guard let first = scalars.firstIndex(where: { !isTrimmed($0) }),
              let last = scalars.lastIndex(where: { !isTrimmed($0) })
        else { return "" }
        return Substring(scalars[first...last])
    }
}
