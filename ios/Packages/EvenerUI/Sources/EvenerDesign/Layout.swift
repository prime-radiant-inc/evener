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

    /// How far the lines a list's header opens to stand in from it: an
    /// open action group's thoughts and calls. Fixed, so at the largest
    /// text sizes it takes no word from a line.
    public static let listMemberIndent: CGFloat = 14

    /// The smallest tap target.
    public static let minimumTarget: CGFloat = 44

    /// The corner of a raised surface: a card, a banner.
    public static let surfaceCorner: CGFloat = 22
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
