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
    @Environment(\.markdownLinks) private var links

    var body: some View {
        let styled = InlineStyling.styled(links(text), in: style, codeSize: codeSize, textScale: textScale, codeScale: codeScale)
        Text(styled)
            .passageLine(in: styled)
            .textStyle(style)
            .foregroundStyle(ink)
            .tint(Theme.accentInk)
            .markdownSelection()
            .streamingCaret(trailsCaret)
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
