import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/warningFold.ts: a warning
// notification's params folded into the one shape every warning reads.

/// The longest any folded warning string gets, in Unicode scalars.
let warningTextLimit = 2000

/// A warning notification's facts, each bounded and blank-as-absent.
struct WarningFold: Hashable, Sendable {
    var text: String
    var title: String?
    var hint: String?
    var source: String?
    var code: String?

    /// The text is `message` when non-blank, else the `warning` member when it
    /// is a non-blank string or an object with a non-blank `message`. A frame
    /// with none of those, and no title or hint either, shows the frame
    /// itself, bounded, so a malformed warning is visible instead of silent.
    init(_ params: WarningParams) {
        title = boundedWarningText(params.title)
        hint = boundedWarningText(params.hint)
        source = boundedWarningText(params.source)
        code = boundedWarningText(params.code)
        let message =
            boundedWarningText(params.message)
            ?? params.warning.stringValue.flatMap(boundedWarningText)
            ?? nestedMessage(params.warning).flatMap(boundedWarningText)
        if let message {
            text = message
        } else if title != nil || hint != nil {
            text = ""
        } else {
            text = rawWarningFrame(params)
        }
    }

    var itemWarning: ItemWarning {
        ItemWarning(source: source, title: title, hint: hint, code: code)
    }
}

/// The `message` member of an object-shaped `warning`, matched by the
/// WarningParams field of the same wire name so no name is spelled here.
private func nestedMessage(_ warning: JSONValue) -> String? {
    guard case .object = warning,
        let nested = try? warning.decode(WarningParams.self)
    else { return nil }
    return nested.message
}

/// A non-blank string bounded from its first non-whitespace content, or nil
/// when it is blank. A short value is returned unchanged.
private func boundedWarningText(_ value: String) -> String? {
    guard value.unicodeScalars.contains(where: { !$0.properties.isWhitespace }) else { return nil }
    let scalars = value.unicodeScalars
    if scalars.count <= warningTextLimit { return value }
    let start = scalars.firstIndex { !$0.properties.isWhitespace } ?? scalars.startIndex
    return String(String.UnicodeScalarView(scalars[start...].prefix(warningTextLimit)))
}

/// The frame itself as JSON, bounded.
private func rawWarningFrame(_ params: WarningParams) -> String {
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.sortedKeys]
    let json = (try? encoder.encode(params)).map { String(decoding: $0, as: UTF8.self) } ?? ""
    return String(String.UnicodeScalarView(json.unicodeScalars.prefix(warningTextLimit)))
}
