import SwiftUI

/// The app's named text styles.
///
/// Three faces, each with one job: New York (the system serif) sets what an
/// agent wrote and the titles; SF sets controls, labels, and what the person
/// wrote; SF Mono sets code, paths, and output.
///
/// Every style is built on a system text style, so it follows the person's
/// text size setting. Where a style sets its own leading, it is a multiple of
/// the font's point size for the same reason. A style carries no color: pair
/// it with one of the inks in `Theme`.
public struct TextStyle: Sendable {
    let font: Font
    let lineHeight: AttributedString.LineHeight?
    private(set) var usesCodeSize = false
    /// The size of code inside text in this style: SF Mono a size under
    /// the text around it, where its taller letters sit level with New
    /// York's.
    private(set) var inlineCodeSize: Font.TextStyle = .subheadline

    /// The Board's title and other screen titles. New York.
    public static let largeTitle = TextStyle(
        font: .system(.largeTitle, design: .serif, weight: .bold),
        lineHeight: nil
    )

    /// A section of the Board, or a heading in what an agent wrote. New York.
    public static let sectionTitle = TextStyle(
        font: .system(.title3, design: .serif, weight: .semibold),
        lineHeight: nil
    )

    /// What an agent wrote, set for reading: New York with generous leading.
    public static let prose = TextStyle(
        font: .system(.body, design: .serif, weight: .regular),
        lineHeight: .multiple(factor: 1.5)
    )

    /// What an agent thought, or said it was about to do: New York a size
    /// under prose, so it reads beside the conversation rather than as part
    /// of it.
    public static let aside = TextStyle(
        font: .system(.subheadline, design: .serif, weight: .regular),
        lineHeight: .multiple(factor: 1.4),
        inlineCodeSize: .footnote
    )

    /// A heading in what an agent thought: no larger than the text it heads.
    static let asideHeading = TextStyle(
        font: .system(.subheadline, design: .serif, weight: .semibold),
        lineHeight: .multiple(factor: 1.4),
        inlineCodeSize: .footnote
    )

    /// The first-level heading of what an agent wrote. New York.
    public static let heading1 = TextStyle(
        font: .system(.title2, design: .serif, weight: .bold),
        lineHeight: .multiple(factor: 1.22)
    )

    /// A second-level heading in what an agent wrote. New York.
    public static let heading2 = TextStyle(
        font: .system(.title3, design: .serif, weight: .semibold),
        lineHeight: .multiple(factor: 1.25)
    )

    /// A third-level heading: the size of the prose it heads, and heavier.
    public static let heading3 = TextStyle(
        font: .system(.body, design: .serif, weight: .bold),
        lineHeight: .multiple(factor: 1.3)
    )

    /// A heading below the third level. Pair it with secondary ink.
    public static let heading4 = TextStyle(
        font: .system(.callout, design: .serif, weight: .semibold),
        lineHeight: .multiple(factor: 1.3)
    )

    /// A cell of a table. SF, because a table is read across, like a label.
    public static let tableCell = TextStyle(
        font: .system(.subheadline, design: .default, weight: .regular).monospacedDigit(),
        lineHeight: .multiple(factor: 1.3)
    )

    /// What the person wrote. SF, a little looser than a label.
    public static let message = TextStyle(
        font: .system(.body, design: .default, weight: .regular),
        lineHeight: .multiple(factor: 1.38)
    )

    /// A session's name in a row or on a card.
    public static let rowTitle = TextStyle(
        font: .system(.body, design: .default, weight: .semibold),
        lineHeight: nil
    )

    /// The line under a title that says what is happening or why.
    public static let supporting = TextStyle(
        font: .system(.subheadline, design: .default, weight: .regular),
        lineHeight: nil
    )

    /// A state word: Question, Approval, Failed. Pair it with a signal's ink.
    public static let state = TextStyle(
        font: .system(.subheadline, design: .default, weight: .semibold),
        lineHeight: nil
    )

    /// Metadata: ages, counts, notices. Digits keep one width so a ticking
    /// clock does not shift the text beside it.
    public static let caption = TextStyle(
        font: .system(.footnote, design: .default, weight: .regular).monospacedDigit(),
        lineHeight: nil
    )

    /// The label of a button.
    public static let control = TextStyle(
        font: .system(.body, design: .default, weight: .semibold),
        lineHeight: nil
    )

    /// Code, paths, and command output. SF Mono.
    public static let code = TextStyle(
        font: .system(.footnote, design: .monospaced, weight: .regular),
        lineHeight: .multiple(factor: 1.5),
        usesCodeSize: true
    )
}

extension View {
    /// Sets the text in this view in one of the app's named styles.
    public func textStyle(_ style: TextStyle) -> some View {
        modifier(ReadingTextStyle(style: style))
    }
}

private struct ReadingTextStyle: ViewModifier {
    let style: TextStyle
    @Environment(\.readingTextScale) private var textScale
    @Environment(\.readingCodeScale) private var codeScale

    @ViewBuilder func body(content: Content) -> some View {
        let scale = style.usesCodeSize ? codeScale : textScale
        let styled = content.font(style.font.scaled(by: scale)).lineHeight(style.lineHeight)
        if style.usesCodeSize { styled.readingCodeSize() } else { styled }
    }
}
