import Foundation

// The Markdown half of AttributedString, which corelibs Foundation leaves
// out. The presentation attributes are complete: EvenerMarkdown sets them
// from its own parse. AttributedString's own Markdown parser is not here, so
// MarkdownLinks.inline takes its written fallback, the plain source: only
// Find, search snippets and links in notes read that.

public struct InlinePresentationIntent: OptionSet, Hashable, Codable, Sendable {
    public let rawValue: UInt
    public init(rawValue: UInt) { self.rawValue = rawValue }

    public static let emphasized = InlinePresentationIntent(rawValue: 1 << 0)
    public static let stronglyEmphasized = InlinePresentationIntent(rawValue: 1 << 1)
    public static let code = InlinePresentationIntent(rawValue: 1 << 2)
    public static let strikethrough = InlinePresentationIntent(rawValue: 1 << 5)
    public static let softBreak = InlinePresentationIntent(rawValue: 1 << 6)
    public static let lineBreak = InlinePresentationIntent(rawValue: 1 << 7)
    public static let inlineHTML = InlinePresentationIntent(rawValue: 1 << 8)
    public static let blockHTML = InlinePresentationIntent(rawValue: 1 << 9)
}

public struct MarkdownSourcePosition: Hashable, Codable, Sendable {}

extension Range where Bound == String.Index {
    public init?(_ position: MarkdownSourcePosition, in string: String) { return nil }
}

public struct SimMarkdownAttributes: AttributeScope {
    public let inlinePresentationIntent: InlinePresentationIntentAttribute
    public let markdownSourcePosition: MarkdownSourcePositionAttribute

    public enum InlinePresentationIntentAttribute: AttributedStringKey {
        public typealias Value = InlinePresentationIntent
        public static let name = "NSInlinePresentationIntent"
    }

    public enum MarkdownSourcePositionAttribute: AttributedStringKey {
        public typealias Value = MarkdownSourcePosition
        public static let name = "NSMarkdownSourcePosition"
    }
}

extension AttributeDynamicLookup {
    public subscript<T: AttributedStringKey>(
        dynamicMember keyPath: KeyPath<SimMarkdownAttributes, T>
    ) -> T { self[T.self] }
}

extension AttributedString {
    public struct MarkdownParsingOptions: Sendable {
        public enum InterpretedSyntax: Sendable { case full, inlineOnly, inlineOnlyPreservingWhitespace }
        public init(interpretedSyntax: InterpretedSyntax = .full, appliesSourcePositionAttributes: Bool = false) {}
    }

    public init(markdown: String, options: MarkdownParsingOptions = MarkdownParsingOptions()) throws {
        throw CocoaError(.featureUnsupported)
    }
}
