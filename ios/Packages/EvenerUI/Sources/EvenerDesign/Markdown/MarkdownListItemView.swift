import EvenerMarkdown
import SwiftUI

/// One item of a list: its marker hanging in a column of its own, and the
/// item's blocks beside it.
///
/// Every item of a list gives its marker the same room, so the items' text
/// shares one leading edge, and a list inside an item starts at that edge.
struct MarkdownListItemView: View {
    let item: MarkdownListItem
    let marker: MarkdownListMarker
    let trailsCaret: Bool

    @ScaledMetric(relativeTo: .body) private var markerGap: CGFloat = 9

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: markerGap) {
            ListMarkerView(marker: marker)
            NestedRows(blocks: item.blocks, depth: marker.depth + 1, trailsCaret: trailsCaret)
        }
    }
}

private struct ListMarkerView: View {
    let marker: MarkdownListMarker
    @Environment(\.quietMarkdown) private var quiet

    var body: some View {
        switch marker.kind {
        case .bullet:
            // As wide as a task's box, so a list that mixes the two keeps one text edge.
            ZStack {
                Image(systemName: "circle")
                    .hidden()
                    .accessibilityHidden(true)
                Text(verbatim: bullet)
                    .accessibilityLabel(Text("Bullet", comment: "VoiceOver: the marker of an unordered list item."))
            }
            .font(.system(quiet ? .subheadline : .body, design: .default, weight: .regular))
            .foregroundStyle(Theme.inkSecondary)
        case .number(let number):
            // Sized by the list's widest number, so the periods line up
            // and every item's text starts at the same edge.
            ZStack(alignment: .trailing) {
                Text(verbatim: widestNumberPlaceholder)
                    .hidden()
                    .accessibilityHidden(true)
                Text(verbatim: "\(number).")
            }
            .font((quiet ? TextStyle.aside : .prose).font.monospacedDigit())
            .foregroundStyle(Theme.inkSecondary)
        case .task(let checked):
            Image(systemName: checked ? "checkmark.circle.fill" : "circle")
                .font(.system(quiet ? .subheadline : .body, design: .default, weight: .regular))
                .foregroundStyle(checked ? Theme.ink : Theme.inkTertiary)
                .accessibilityLabel(
                    checked
                        ? Text("Done", comment: "VoiceOver: a checked task-list item.")
                        : Text("Not done", comment: "VoiceOver: an unchecked task-list item.")
                )
        }
    }

    /// A different mark at each depth, so a nested list reads apart from
    /// the list around it without leaning on its indent alone.
    private var bullet: String {
        switch marker.depth {
        case 0: "•"
        case 1: "–"
        default: "◦"
        }
    }

    /// Room for at least two digits: a list that grows past nine items
    /// while it streams does not shift the text of the items above.
    private var widestNumberPlaceholder: String {
        let digits = max(2, String(marker.widestNumber ?? 0).count)
        return String(repeating: "0", count: digits) + "."
    }
}
