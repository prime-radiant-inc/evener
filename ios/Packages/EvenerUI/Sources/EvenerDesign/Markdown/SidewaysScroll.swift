import SwiftUI

/// Content that scrolls sideways inside its own bounds when it is wider
/// than they are: a line of code, a table.
///
/// Where more lies past an edge, the content fades out toward it, so a
/// line cut off mid-word reads as more to scroll to and not as a mistake.
/// Content that fits does not scroll or bounce.
struct SidewaysScroll<Content: View>: View {
    /// The color of what the content sits on, which it fades into.
    let ground: Color
    @ViewBuilder let content: Content

    @State private var hidden = Hidden()

    private struct Hidden: Equatable {
        var leading = false
        var trailing = false
    }

    private static var fadeWidth: CGFloat { 20 }

    var body: some View {
        ScrollView(.horizontal) {
            content
        }
        .scrollIndicators(.hidden)
        .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
        .onScrollGeometryChange(for: Hidden.self) { geometry in
            let offset = geometry.contentOffset.x + geometry.contentInsets.leading
            let past = geometry.contentSize.width - offset - geometry.containerSize.width
            return Hidden(leading: offset > 1, trailing: past > 1)
        } action: { _, hidden in
            self.hidden = hidden
        }
        .overlay(alignment: .leading) {
            fade(from: .leading)
                .opacity(hidden.leading ? 1 : 0)
        }
        .overlay(alignment: .trailing) {
            fade(from: .trailing)
                .opacity(hidden.trailing ? 1 : 0)
        }
    }

    private func fade(from edge: UnitPoint) -> some View {
        LinearGradient(
            colors: [ground, ground.opacity(0)],
            startPoint: edge,
            endPoint: edge == .leading ? .trailing : .leading
        )
        .frame(width: Self.fadeWidth)
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }
}
