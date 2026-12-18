import EvenerDesign
import SwiftUI

/// One row of a conversation's work: a slot a tap target tall, holding one
/// line of words on the edge every row shares, with the mark that says what
/// kind of thing it is in the column ahead of them.
///
/// The slot is the row's own space: `Metrics.rowLineInset` above and below
/// its line, so rows in a run touch and still read apart. Words that wrap
/// grow the slot downward, and the mark stays level with their first line.
///
/// A list's row is a `MarkedRow`, which brings its own margins and a column
/// that does not grow with the text.
struct RowSlot<Mark: View, Words: View>: View {
    private let column = MarkColumn()
    private let mark: Mark
    private let words: Words

    init(@ViewBuilder mark: () -> Mark, @ViewBuilder words: () -> Words) {
        self.mark = mark()
        self.words = words()
    }

    var body: some View {
        HStack(alignment: .top, spacing: 0) {
            RowFirstLine()
                .frame(width: column.width, alignment: .leading)
                .overlay(alignment: .leading) { mark.frame(width: column.markSide) }
            words.frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(.vertical, Metrics.rowLineInset)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(Rectangle())
    }
}

extension RowSlot where Mark == EmptyView {
    /// A row with nothing in the mark column.
    init(@ViewBuilder words: () -> Words) {
        self.init(mark: { EmptyView() }, words: words)
    }
}

/// An unseen line of a row's text. It holds the height of a row's first
/// line at every text size, so a mark laid over it is level with the words
/// beside it whatever face they are in.
private struct RowFirstLine: View {
    var body: some View {
        Text(verbatim: " ").textStyle(.row).hidden().accessibilityHidden(true)
    }
}

/// The glyph of a kind of work, in the mark column.
struct RowGlyph: View {
    let symbol: String
    private let column = MarkColumn()

    var body: some View {
        Image(systemName: symbol)
            .font(column.glyphFont)
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityHidden(true)
    }
}

/// The line that joins the members of an open action group, drawn down the
/// mark column of one member. It stops short of the member's own mark, and
/// under the last member's first line.
struct GroupRail: View {
    /// The space above the member, which the line crosses to reach the
    /// member before it.
    let above: CGFloat
    /// Whether the member has a mark on its first line, which the line
    /// leaves clear.
    let hasMark: Bool
    /// Whether another member follows.
    let continues: Bool
    private let column = MarkColumn()
    @Environment(\.pixelLength) private var pixelLength

    var body: some View {
        VStack(spacing: 0) {
            line.frame(height: above + Metrics.rowLineInset)
            RowFirstLine().overlay { if !hasMark { line } }
            if continues { line.frame(maxHeight: .infinity) }
        }
        .frame(width: column.markSide)
        .frame(maxHeight: .infinity, alignment: .top)
        .padding(.top, -above)
        .accessibilityHidden(true)
    }

    private var line: some View {
        Theme.hairline.frame(width: pixelLength)
    }
}

extension View {
    /// Places what a row opened: under the row's words, starting close under
    /// its line and ending a row's own space above the next one, so it
    /// belongs to its line and not to the row that follows.
    ///
    /// Words start inside the row's own space. What holds controls on its
    /// first line starts `clearOfRow`, under that space, so each control
    /// keeps its whole tap target.
    func underRow(clearOfRow: Bool = false) -> some View {
        modifier(UnderRow(clearOfRow: clearOfRow))
    }
}

private struct UnderRow: ViewModifier {
    let clearOfRow: Bool
    private let column = MarkColumn()

    func body(content: Content) -> some View {
        content
            .padding(.leading, column.width)
            .padding(.top, clearOfRow ? 0 : Space.xs - Metrics.rowLineInset)
            .padding(.bottom, Metrics.rowLineInset)
            // Text that can be selected takes touches a little beyond
            // itself. Behind the row, what starts inside the row's own space
            // leaves the row's whole slot to the row.
            .zIndex(-1)
    }
}
