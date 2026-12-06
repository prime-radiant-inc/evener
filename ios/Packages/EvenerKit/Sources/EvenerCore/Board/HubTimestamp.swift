import Foundation

/// The hub's RFC 3339 timestamps (`2026-09-26T11:58:00.123Z`): the codec's
/// validator (`rfc3339Timestamp` in the navigation codec, which mirrors the
/// hub's own) and the instant one names, to the millisecond as the clients
/// compare them.
enum HubTimestamp {
    /// Milliseconds since the Unix epoch for a valid timestamp, nil for
    /// anything else. Fractional seconds past the millisecond are dropped.
    static func milliseconds(_ text: String?) -> Int64? {
        guard let text, let parts = parse(text) else { return nil }
        let days = daysFromCivil(year: parts.year, month: parts.month, day: parts.day)
        let seconds = days * 86_400 + Int64(parts.hour * 3600 + parts.minute * 60 + parts.second) - Int64(parts.offsetSeconds)
        return seconds * 1000 + Int64(parts.milliseconds)
    }

    /// The instant a valid timestamp names, nil for anything else.
    static func date(_ text: String?) -> Date? {
        milliseconds(text).map { Date(timeIntervalSince1970: Double($0) / 1000) }
    }

    static func isValid(_ text: String) -> Bool {
        parse(text) != nil
    }

    private struct Parts {
        var year: Int, month: Int, day: Int, hour: Int, minute: Int, second: Int
        var milliseconds: Int
        var offsetSeconds: Int
    }

    // YYYY-MM-DDTHH:MM:SS(.fraction of 1 to 9 digits)?(Z|±HH:MM), upper-case
    // T and Z only, with real calendar dates and no leap seconds.
    private static func parse(_ text: String) -> Parts? {
        let bytes = Array(text.utf8)
        var index = 0
        func digits(_ count: Int) -> Int? {
            guard index + count <= bytes.count else { return nil }
            var value = 0
            for byte in bytes[index..<index + count] {
                guard byte >= 0x30, byte <= 0x39 else { return nil }
                value = value * 10 + Int(byte - 0x30)
            }
            index += count
            return value
        }
        func literal(_ byte: UInt8) -> Bool {
            guard index < bytes.count, bytes[index] == byte else { return false }
            index += 1
            return true
        }
        guard let year = digits(4), literal(0x2D), let month = digits(2), literal(0x2D), let day = digits(2),
            literal(0x54), let hour = digits(2), literal(0x3A), let minute = digits(2), literal(0x3A),
            let second = digits(2)
        else { return nil }
        var milliseconds = 0
        if literal(0x2E) {
            var count = 0
            var fraction = 0
            while index < bytes.count, bytes[index] >= 0x30, bytes[index] <= 0x39 {
                if count < 3 { fraction = fraction * 10 + Int(bytes[index] - 0x30) }
                count += 1
                index += 1
            }
            guard (1...9).contains(count) else { return nil }
            if count < 3 {
                for _ in count..<3 { fraction *= 10 }
            }
            milliseconds = fraction
        }
        var offset = 0
        if literal(0x5A) {
            offset = 0
        } else if index < bytes.count, bytes[index] == 0x2B || bytes[index] == 0x2D {
            let sign = bytes[index] == 0x2D ? -1 : 1
            index += 1
            guard let zoneHour = digits(2), literal(0x3A), let zoneMinute = digits(2), zoneHour <= 23, zoneMinute <= 59
            else { return nil }
            offset = sign * (zoneHour * 3600 + zoneMinute * 60)
        } else {
            return nil
        }
        guard index == bytes.count, (1...12).contains(month), hour <= 23, minute <= 59, second <= 59 else { return nil }
        let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0)
        let daysInMonth = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31][month - 1]
        guard day >= 1, day <= daysInMonth else { return nil }
        return Parts(
            year: year, month: month, day: day, hour: hour, minute: minute, second: second,
            milliseconds: milliseconds, offsetSeconds: offset)
    }

    /// Days from 1970-01-01 to a proleptic Gregorian date (Howard Hinnant's
    /// days_from_civil).
    private static func daysFromCivil(year: Int, month: Int, day: Int) -> Int64 {
        let y = Int64(month <= 2 ? year - 1 : year)
        let era = (y >= 0 ? y : y - 399) / 400
        let yearOfEra = y - era * 400
        let m = Int64(month)
        let dayOfYear = (153 * (m > 2 ? m - 3 : m + 9) + 2) / 5 + Int64(day) - 1
        let dayOfEra = yearOfEra * 365 + yearOfEra / 4 - yearOfEra / 100 + dayOfYear
        return era * 146_097 + dayOfEra - 719_468
    }
}
