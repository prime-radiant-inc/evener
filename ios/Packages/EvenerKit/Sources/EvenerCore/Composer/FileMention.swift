import AppWireTypes
import Foundation

/// An @path at the insertion point, including the unfinished path after the caret.
public struct FileMention {
    public let query: String
    let range: Range<String.Index>

    public static func at(_ caret: String.Index, in text: String) -> Self? {
        let prefix = text[..<caret]
        guard prefix.contains("@"),
              let match = prefix.firstMatch(of: #/(?:^|[\s(\[{"<'])@(?:"((?:[^"\\\r\n]|\\.)*)|([^\s"@]*))\z/#)
        else { return nil }
        guard let start = prefix[match.range].firstIndex(of: "@") else { return nil }
        let end: String.Index
        let query: String
        if let quoted = match.1 {
            query = String(quoted).replacing(#/\\(["\\])/#) { String($0.1) }
            end = text[caret...].first == "\"" ? text.index(after: caret) : caret
        } else {
            query = String(match.2 ?? "")
            end = text[caret...].firstIndex { $0.isWhitespace || "\",;:!?)]}".contains($0) } ?? text.endIndex
        }
        return Self(query: query, range: start..<end)
    }

    public func inserting(_ item: FileSearchItem, in text: String) -> (text: String, caret: String.Index) {
        let directory = item.kind == "dir"
        let path = item.path + (directory && !item.path.hasSuffix("/") ? "/" : "")
        let quoted = path.hasPrefix("@") || path.contains(where: { $0.isWhitespace || $0 == "\"" })
        let escaped = path.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        var replacement = quoted ? "@\"" + escaped + "\"" : "@" + path
        let suffix = text[range.upperBound...]
        if !directory && !(suffix.first.map { $0.isWhitespace || ".,;:!?)]}'\"".contains($0) } ?? false) {
            replacement += " "
        }
        let offset = text.distance(from: text.startIndex, to: range.lowerBound) + replacement.count - (directory && quoted ? 1 : 0)
        let next = text.replacingCharacters(in: range, with: replacement)
        return (next, next.index(next.startIndex, offsetBy: offset))
    }
}
