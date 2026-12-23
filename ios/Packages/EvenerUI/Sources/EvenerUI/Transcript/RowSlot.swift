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
    private let mark: Mark
    private let words: Words

    init(@ViewBuilder mark: () -> Mark, @ViewBuilder words: () -> Words) {
        self.mark = mark()
        self.words = words()
    }

    var body: some View {
        HStack(alignment: .top, spacing: 0) {
            RowMarkColumn { mark }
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

/// A row's mark column, one line of the row's text tall, with the mark
/// level with that line.
struct RowMarkColumn<Mark: View>: View {
    private let column = MarkColumn()
    private let mark: Mark

    init(@ViewBuilder mark: () -> Mark) {
        self.mark = mark()
    }

    var body: some View {
        RowFirstLine()
            .frame(width: column.width, alignment: .leading)
            .overlay(alignment: .leading) { mark.frame(width: column.markSide) }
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

/// A status mark in the column ahead of a row's words, drawn beside the
/// row's button rather than inside it, so it is an element of its own that
/// VoiceOver reads and a test finds. It is drawn in a mark column of its own
/// over the button's empty one, so its frame is the mark's and not the
/// row's. Stack it under the row's button, aligned to their top leading
/// corners.
struct RowSlotMark: View {
    let signal: Signal
    let identifier: String

    var body: some View {
        RowMarkColumn {
            StatusMark(signal).accessibilityIdentifier(identifier)
        }
        .padding(.top, Metrics.rowLineInset)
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
    func underRow() -> some View {
        modifier(UnderRow())
    }

    /// Places what a call opened: one inset block that starts close under
    /// the call's row and ends a row's own space above the next one. The
    /// text inside it keeps the edge the row's words are on.
    func blockUnderRow() -> some View {
        modifier(BlockUnderRow())
    }
}

/// The space between the edge of the block a call opens and the text
/// inside it.
let callBlockInset = Space.m

/// How far the block a call opens starts inside the call's row's own space.
/// The row stays in front there, so it takes every touch on that strip.
let callBlockOverlap = Space.xs

extension EnvironmentValues {
    /// How far below its frame a link's touch target sits. A link on an
    /// opened call's line has the row in front of its top `callBlockOverlap`,
    /// so its target moves down by as much: it stays a whole row tall, and
    /// every touch it gets is one the row does not take.
    @Entry var linkTargetShift: CGFloat = 0
}

extension View {
    /// Makes this link's whole frame its touch target, moved down by
    /// `linkTargetShift`. Apply it to a button's label.
    func linkTarget() -> some View {
        modifier(LinkTarget())
    }
}

private struct LinkTarget: ViewModifier {
    @Environment(\.linkTargetShift) private var shift

    func body(content: Content) -> some View {
        content
            .contentShape(Rectangle().offset(y: shift))
            // Only the touch target moves; VoiceOver's frame is the link's
            // own.
            .contentShape(.accessibility, Rectangle())
    }
}

private struct UnderRow: ViewModifier {
    private let column = MarkColumn()

    func body(content: Content) -> some View {
        content
            .padding(.leading, column.width)
            .padding(.top, Space.xs - Metrics.rowLineInset)
            .padding(.bottom, Metrics.rowLineInset)
            // Text that can be selected takes touches a little beyond
            // itself. Behind the row, what starts inside the row's own space
            // leaves the row's whole slot to the row.
            .zIndex(-1)
    }
}

private struct BlockUnderRow: ViewModifier {
    private let column = MarkColumn()

    func body(content: Content) -> some View {
        let shape = RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
        content
            .padding(.horizontal, callBlockInset)
            .background(Theme.inset, in: shape)
            .environment(\.contentGround, Theme.inset)
            // A changed line's tint runs to the block's edges and stops at
            // its corners.
            .clipShape(shape)
            .padding(.leading, column.width - callBlockInset)
            .padding(.top, -callBlockOverlap)
            .padding(.bottom, Metrics.rowLineInset)
            // The block starts inside the row's own space, which stays the
            // row's to the touch.
            .zIndex(-1)
    }
}
