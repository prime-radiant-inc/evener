import EvenerMarkdown
import SwiftUI

/// A run of inline Markdown set in one of the app's text styles: emphasis
/// in the style's own italic and bold, code in SF Mono, and links that open.
///
/// Its text can be selected, and held to copy, except in a view with
/// `markdownSelectionDisabled()`.
struct InlineText: View {
    let text: AttributedString
    let style: TextStyle
    var trailsCaret = false

    @Environment(\.readingTextScale) private var textScale
    @Environment(\.readingCodeScale) private var codeScale
    @Environment(\.readingCodeDynamicType) private var codeSize
    @Environment(\.markdownInk) private var ink

    var body: some View {
        LinkedMarkdown(text) { linked in
            let styled = InlineStyling.styled(linked, in: style, codeSize: codeSize, textScale: textScale, codeScale: codeScale)
            Text(styled)
                .passageLine(in: styled)
                .textStyle(style)
                .foregroundStyle(ink)
                .tint(Theme.accentInk)
                .markdownSelection()
                .streamingCaret(trailsCaret)
        }
    }
}

/// File links can arrive after the first draw. A streaming edit, a Find mark
/// or a change of session invalidates the result before the next draw.
public struct MarkdownFileScan: Sendable {
    package struct Key: Equatable, Sendable {
        let source: AttributedString
        let context: [String?]
    }

    package struct Result: Sendable {
        fileprivate let key: Key
        fileprivate let linked: AttributedString
    }

    package let key: Key
    private let authored: @Sendable (AttributedString) -> AttributedString
    private let link: @Sendable (AttributedString) -> AttributedString

    public init(
        source: AttributedString, context: [String?],
        authored: @escaping @Sendable (AttributedString) -> AttributedString,
        link: @escaping @Sendable (AttributedString) -> AttributedString
    ) {
        key = Key(source: source, context: context)
        self.authored = authored
        self.link = link
    }

    @concurrent
    package func run() async -> Result? {
        guard !Task.isCancelled else { return nil }
        let linked = link(key.source)
        guard !Task.isCancelled else { return nil }
        return Result(key: key, linked: linked)
    }

    func text(using result: Result?, resolving links: (AttributedString) -> AttributedString = { $0 }) -> AttributedString {
        // An ID in a filename must not become an entity link while the scan is pending.
        guard let result, result.key == key else { return authored(key.source) }
        return links(result.linked)
    }

    package func allowsSplit(using result: Result?) -> Bool {
        guard let result, result.key == key else { return false }
        return result.linked == key.source
    }
}

/// Resolve authored links immediately. Keep the same
/// view in place while SwiftUI cancels scans for superseded text.
public struct LinkedMarkdown<Content: View>: View {
    private let source: AttributedString
    private let content: (AttributedString) -> Content
    @Environment(\.markdownLinks) private var links
    @Environment(\.markdownFileScan) private var fileScan
    @State private var result: MarkdownFileScan.Result?

    public init(_ source: AttributedString, @ViewBuilder content: @escaping (AttributedString) -> Content) {
        self.source = source
        self.content = content
    }

    public var body: some View {
        let scan = fileScan(source)
        content(scan?.text(using: result, resolving: links) ?? links(source))
            .task(id: scan?.key) {
                guard let scan, let linked = await scan.run(), !Task.isCancelled else { return }
                result = linked
            }
    }
}

extension View {
    /// Keeps touch and hold from selecting a word of the prose, code and
    /// diffs in this view. For Markdown that carries the app's own menu,
    /// which the same touch opens.
    public func markdownSelectionDisabled() -> some View {
        environment(\.selectsMarkdown, false)
    }

    /// Lets touch and hold select this text, unless the Markdown around it
    /// has `markdownSelectionDisabled()`.
    public func markdownSelection() -> some View {
        modifier(MarkdownSelection())
    }
}

private struct MarkdownSelection: ViewModifier {
    @Environment(\.selectsMarkdown) private var isSelectable

    func body(content: Content) -> some View {
        if isSelectable {
            content.textSelection(.enabled)
        } else {
            content.textSelection(.disabled)
        }
    }
}

extension EnvironmentValues {
    /// Whether touch and hold selects a word of Markdown, code or a diff.
    @Entry var selectsMarkdown = true
    /// Standalone Markdown opens external URLs. A session adds its documents and entities.
    @Entry public var markdownLinks: @MainActor @Sendable (AttributedString) -> AttributedString = MarkdownLinks.externalOnly
    @Entry public var markdownFileScan: @MainActor @Sendable (AttributedString) -> MarkdownFileScan? = { _ in nil }
    /// The ink Markdown prose is set in. A block quote sets its own.
    @Entry public var markdownInk: Color = Theme.ink
    /// The ink of Markdown's first three heading levels; deeper headings
    /// and quiet Markdown's are always in secondary ink. Text set wholly in
    /// one ink sets this to it too.
    @Entry public var markdownHeadingInk: Color = Theme.ink
}

enum InlineStyling {
    /// `text` with what Markdown says about each run turned into type:
    /// the model marks a run as emphasized, strong, code, struck through,
    /// or a link, and leaves the faces to the renderer.
    static func styled(_ text: AttributedString, in style: TextStyle, codeSize: DynamicTypeSize?,
                       textScale: CGFloat = 1, codeScale: CGFloat = 1) -> AttributedString {
        var styled = AttributedString()
        var isPlain = true
        for run in text.runs {
            let intent = run.inlinePresentationIntent ?? []
            let isStyled = intent.contains(.stronglyEmphasized) || intent.contains(.emphasized)
                || intent.contains(.code) || intent.contains(.strikethrough) || run.link != nil
            var piece = AttributedString(text[run.range])
            piece.inlinePresentationIntent = nil
            guard isStyled else {
                styled.append(piece)
                continue
            }
            isPlain = false

            if intent.contains(.code) {
                // Code keeps one face: it is told from prose by that face
                // alone, with no box or tint to shout over the sentence.
                var font = (codeSize?.inlineCodeFont(style.inlineCodeSize)
                    ?? .system(style.inlineCodeSize.textStyle, design: .monospaced)).scaled(by: codeScale)
                if intent.contains(.stronglyEmphasized) { font = font.weight(.semibold) }
                piece.swiftUI.font = font
            } else {
                var font = style.font.scaled(by: textScale)
                if intent.contains(.stronglyEmphasized) { font = font.bold() }
                if intent.contains(.emphasized) { font = font.italic() }
                piece.swiftUI.font = font
            }
            // A run that already has an ink was marked (Find): its mark's ink
            // stands over the ink its style would give.
            let marked = run.swiftUI.foregroundColor != nil
            if intent.contains(.strikethrough) {
                piece.swiftUI.strikethroughStyle = Text.LineStyle(pattern: .solid, color: Theme.inkTertiary)
                if !marked { piece.swiftUI.foregroundColor = Theme.inkSecondary }
            }
            if run.link != nil {
                if !marked { piece.swiftUI.foregroundColor = Theme.accentInk }
                piece.swiftUI.underlineStyle = Text.LineStyle(pattern: .solid, color: Theme.accentInk)
            }
            styled.append(piece)
        }
        // Text with nothing to style is the common case, and the model's
        // own value is the cheapest thing to hand to a Text.
        return isPlain && text.runs.count <= 1 ? text : styled
    }
}
