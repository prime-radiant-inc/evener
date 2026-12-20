import SwiftUI

/// Distances the app's screens share.
public enum Metrics {
    /// The inset from a screen's edge to its structure: section headers,
    /// card edges, prose. It matches the system's own margin, so these line
    /// up with a navigation bar's large title.
    public static let pageMargin: CGFloat = 16

    /// The inset from a screen's edge to the text of a row. A row's status
    /// mark is centered in the space this leaves, and the separator between
    /// two rows starts here.
    public static let rowTextInset: CGFloat = 36

    /// The space above and below the line of a conversation's row. With the
    /// line itself it makes a tap target, so rows that touch still read
    /// apart. Fixed, so at the largest text sizes it takes nothing from the
    /// words.
    public static let rowLineInset: CGFloat = Space.m

    /// The smallest tap target.
    public static let minimumTarget: CGFloat = 44

    /// The corner of a raised surface: a card, a banner.
    public static let surfaceCorner: CGFloat = 22
}

/// The steps space is set in, at the default text size.
public enum Space {
    /// Between the lines of one row.
    public static let xxs: CGFloat = 2
    public static let xs: CGFloat = 4
    public static let s: CGFloat = 8
    public static let m: CGFloat = 12
    /// The inside of a card, on all four sides.
    public static let l: CGFloat = 16
    public static let xl: CGFloat = 24
    public static let xxl: CGFloat = 32
}

/// The corners shapes are drawn with. Every corner is continuous.
public enum Radius {
    /// What a machine wrote, on the inset surface: code, output, a rule.
    public static let block: CGFloat = 12
}

/// The column ahead of a row's words in a conversation: the space between
/// the margin prose reads from (`Metrics.pageMargin`) and the edge every
/// row's words share (`Metrics.rowTextInset`). It holds one mark, in a box
/// at its leading edge: the glyph of a kind of work, or a status mark.
///
/// The column and its mark grow with the text beside them until the mark
/// would crowd the words, as a status mark does.
public struct MarkColumn: DynamicProperty {
    @ScaledMetric(relativeTo: .subheadline) private var scaledWidth = Metrics.rowTextInset - Metrics.pageMargin
    @ScaledMetric(relativeTo: .subheadline) private var scaledMarkSide: CGFloat = 14
    @Environment(\.readingTextScale) private var readingScale

    private static let largestWidth: CGFloat = 28
    private static let largestMarkSide: CGFloat = 20

    public init() {}

    public var width: CGFloat { min(scaledWidth * readingScale, Self.largestWidth) }

    /// The side of the box a mark stands in.
    public var markSide: CGFloat { min(scaledMarkSide * readingScale, Self.largestMarkSide) }

    /// How much of its box a glyph fills: what `TextStyle.mark`'s footnote
    /// fills of the box at the default text size, so a glyph and a chevron
    /// beside the same words are one size there.
    private static let glyphShare: CGFloat = 13.0 / 14

    /// The font of a glyph in the column, never larger than its box.
    public var glyphFont: Font { .system(size: markSide * Self.glyphShare, weight: .semibold) }
}

/// A one-pixel line in the hairline color.
public struct Hairline: View {
    @Environment(\.pixelLength) private var pixelLength

    public init() {}

    public var body: some View {
        Theme.hairline
            .frame(height: pixelLength)
            .accessibilityHidden(true)
    }
}

/// The line between two rows. It starts at the row text, not at the screen's
/// edge, so a status mark is never underlined.
public struct RowSeparator: View {
    public init() {}

    public var body: some View {
        Hairline()
            .padding(.leading, Metrics.rowTextInset)
    }
}

/// A full-width row with a status mark ahead of its text.
///
/// The row's text starts at `Metrics.rowTextInset` whether or not it has a
/// mark, so every row in a list shares one text edge. The mark sits in the
/// space before it, centered on the first line of that text. Place the row
/// edge to edge; it brings its own margins.
public struct MarkedRow<Mark: View, Content: View>: View {
    private let mark: Mark
    private let content: Content

    public init(@ViewBuilder mark: () -> Mark, @ViewBuilder content: () -> Content) {
        self.mark = mark()
        self.content = content()
    }

    public var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 0) {
            ZStack {
                Color.clear.frame(width: Metrics.rowTextInset, height: 0)
                mark
            }
            .centeredOnRowTitle()
            content
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(.trailing, Metrics.pageMargin)
    }
}

extension View {
    /// In a row aligned on first baselines, centers this view on the capitals
    /// of the `rowTitle` beside it, at every text size. A mark or a pulse
    /// trace has no baseline of its own to line up with.
    func centeredOnRowTitle() -> some View {
        modifier(RowTitleCentering())
    }
}

private struct RowTitleCentering: ViewModifier {
    // Half the cap height of `TextStyle.rowTitle`.
    @ScaledMetric(relativeTo: .body) private var rise: CGFloat = 6

    func body(content: Content) -> some View {
        let rise = rise
        content.alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + rise }
    }
}

extension MarkedRow where Mark == EmptyView {
    /// A row with no mark: an idle session.
    public init(@ViewBuilder content: () -> Content) {
        self.init(mark: { EmptyView() }, content: content)
    }
}

/// The title of a section of the Board, with how many sessions it holds.
public struct SectionHeader: View {
    private let title: LocalizedStringResource
    private let count: Int?

    public init(_ title: LocalizedStringResource, count: Int? = nil) {
        self.title = title
        self.count = count
    }

    public var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(title)
                .textStyle(.sectionTitle)
                .foregroundStyle(Theme.ink)
            if let count {
                Text(count, format: .number)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, Metrics.pageMargin)
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(.isHeader)
    }
}

extension Radius {
    /// Attachment chips and thumbnails, and small tags inside a line.
    public static let chip: CGFloat = 8
    /// A message bubble.
    public static let bubble: CGFloat = 20
    /// A card, a banner, a dock card.
    public static let surface: CGFloat = 22
}
