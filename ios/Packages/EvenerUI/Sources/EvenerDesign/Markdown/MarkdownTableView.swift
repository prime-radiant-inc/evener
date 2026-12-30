import EvenerMarkdown
import SwiftUI
import UIKit

/// A table. Each column is as wide as its widest cell, up to a width a
/// sentence still reads well at, where the cell wraps. A table too wide for
/// the screen scrolls sideways inside its own bounds; its columns are never
/// squeezed.
struct MarkdownTableView: View {
    let table: MarkdownTable

    @ScaledMetric(relativeTo: .subheadline) private var widestCell: CGFloat = 220
    @ScaledMetric(relativeTo: .subheadline) private var columnGap: CGFloat = 22
    @ScaledMetric(relativeTo: .subheadline) private var rowPadding: CGFloat = 9
    @Environment(\.readingTextScale) private var textScale
    @Environment(\.readingCodeScale) private var codeScale
    @Environment(\.readingCodeDynamicType) private var codeSize
    @Environment(\.markdownInk) private var ink
    @Environment(\.wrapsToolContent) private var wraps
    @Environment(\.contentGround) private var ground
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        let columns = max(1, table.alignments.count)
        Group {
            if wraps && (columns > 2 || typeSize.isAccessibilitySize) {
                records
            } else if wraps {
                LazyVGrid(columns: Array(repeating: GridItem(.flexible(minimum: 0), spacing: 0, alignment: .topLeading), count: columns), spacing: 0) { cells }
            } else {
                SidewaysScroll(ground: ground) {
                    TableLayout(columns: columns, widestCell: widestCell + columnGap) { cells }
                }
            }
        }
        .contextMenu {
            Button {
                UIPasteboard.general.string = table.tabSeparatedText
            } label: {
                Label {
                    Text("Copy table", comment: "Context menu action: copies a table from an agent's reply.")
                } icon: {
                    Image(systemName: "square.on.square")
                }
            }
        }
    }

    @ViewBuilder private var cells: some View {
        ForEach(table.header.indices, id: \.self) { column in
            cell(table.header[column], column: column, style: .state)
                .overlay(alignment: .bottom) { rule(Theme.edge) }
                .accessibilityAddTraits(.isHeader)
        }
        ForEach(table.rows.indices, id: \.self) { row in
            ForEach(table.rows[row].indices, id: \.self) { column in
                cell(table.rows[row][column], column: column, style: .tableCell)
                    .overlay(alignment: .top) { if row > 0 { rule(Theme.hairline) } }
                    .accessibilityLabel(label(row: row, column: column))
                    .accessibilityIdentifier("markdown.cell.\(row).\(column)")
            }
        }
    }

    /// At a reading width too narrow for columns, keep each value with
    /// its own heading, including when a row has a missing or extra cell.
    private var records: some View {
        LazyVStack(alignment: .leading, spacing: 10) {
            if table.rows.isEmpty {
                ForEach(table.header.indices, id: \.self) { column in
                    cell(table.header[column], column: column, style: .state)
                }
            }
            ForEach(table.rows.indices, id: \.self) { row in
                if row > 0 { rule(Theme.hairline) }
                ForEach(table.rows[row].indices, id: \.self) { column in
                    VStack(alignment: .leading, spacing: 2) {
                        if table.header.indices.contains(column) {
                            Text(table.header[column]).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                        LinkedMarkdown(table.rows[row][column]) { text in
                            Text(InlineStyling.styled(text, in: .tableCell, codeSize: codeSize, textScale: textScale, codeScale: codeScale))
                        }
                        .textStyle(.tableCell)
                        .foregroundStyle(ink)
                        .fixedSize(horizontal: false, vertical: true)
                    }
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("markdown.cell.\(row).\(column)")
                }
            }
        }
    }

    /// A cell fills the place the layout gives it, so the rule along its
    /// edge meets its neighbors' and runs the width of the table.
    private func cell(_ text: AttributedString, column: Int, style: TextStyle) -> some View {
        let alignment = alignment(of: column)
        let isLast = column == table.alignments.count - 1
        // A plain text, not the selectable one prose uses: a table has many
        // cells, and it is copied whole from its menu.
        return LinkedMarkdown(text) { linked in
            Text(InlineStyling.styled(linked, in: style, codeSize: codeSize, textScale: textScale, codeScale: codeScale))
        }
            .textStyle(style)
            .foregroundStyle(ink)
            .tint(Theme.accentInk)
            .multilineTextAlignment(alignment.text)
            .lineLimit(nil)
            .fixedSize(horizontal: false, vertical: true)
            .padding(.vertical, rowPadding)
            .padding(.trailing, isLast ? 0 : columnGap)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: alignment.frame)
    }

    private func rule(_ color: Color) -> some View {
        color
            .frame(height: 1)
            .accessibilityHidden(true)
    }

    private func alignment(of column: Int) -> (text: TextAlignment, frame: Alignment) {
        switch column < table.alignments.count ? table.alignments[column] : .unspecified {
        case .center: (.center, .top)
        case .right: (.trailing, .topTrailing)
        case .left, .unspecified: (.leading, .topLeading)
        }
    }

    /// A body cell is read with its column's header, the way a sighted
    /// reader takes it in.
    private func label(row: Int, column: Int) -> Text {
        let header = column < table.header.count ? String(table.header[column].characters) : ""
        let value = String(table.rows[row][column].characters)
        return header.isEmpty ? Text(verbatim: value) : Text(verbatim: "\(header): \(value)")
    }
}

/// Lays cells out in rows of `columns`. A column is as wide as its widest
/// cell wants to be on one line, up to `widestCell`. A row is as tall as
/// its tallest cell once each has wrapped to its column.
///
/// `Grid` cannot do this inside a sideways scroll: offered no width, it
/// sizes its rows for cells that have not wrapped.
private struct TableLayout: Layout {
    let columns: Int
    let widestCell: CGFloat

    struct Measure {
        var columnWidths: [CGFloat] = []
        var rowHeights: [CGFloat] = []

        var size: CGSize {
            CGSize(width: columnWidths.reduce(0, +), height: rowHeights.reduce(0, +))
        }
    }

    func makeCache(subviews: Subviews) -> Measure {
        var measure = Measure()
        measure.columnWidths = (0..<columns).map { column in
            let widest = stride(from: column, to: subviews.count, by: columns)
                .map { subviews[$0].sizeThatFits(.unspecified).width }
                .max() ?? 0
            return min(widest.rounded(.up), widestCell)
        }
        measure.rowHeights = stride(from: 0, to: subviews.count, by: columns).map { first in
            (first..<min(first + columns, subviews.count)).map { index in
                let width = measure.columnWidths[index - first]
                return subviews[index].sizeThatFits(ProposedViewSize(width: width, height: nil)).height
            }.max() ?? 0
        }
        return measure
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout Measure) -> CGSize {
        cache.size
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout Measure) {
        var y = bounds.minY
        for (row, height) in cache.rowHeights.enumerated() {
            var x = bounds.minX
            for (column, width) in cache.columnWidths.enumerated() {
                let index = row * columns + column
                guard index < subviews.count else { break }
                subviews[index].place(
                    at: CGPoint(x: x, y: y),
                    anchor: .topLeading,
                    proposal: ProposedViewSize(width: width, height: height)
                )
                x += width
            }
            y += height
        }
    }
}
