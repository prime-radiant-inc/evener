import SwiftUI

/// A horizontal scroll takes precedence over a pull for timestamps.
package struct SidewaysScrolling: PreferenceKey {
    package static let defaultValue = false

    package static func reduce(value: inout Bool, nextValue: () -> Bool) {
        value = value || nextValue()
    }
}

/// Lets a horizontal scroll of content wider than its bounds go on scrolling
/// in a row that is disabled. The page disables its rows as it starts to show
/// the times, which can come just before the scroll starts under the same
/// finger. What the scroll holds is enabled with it, so the caller disables
/// that as its row is.
package struct SidewaysPan: ViewModifier {
    @State private var dragging = false
    @State private var isWide = false
    @Environment(\.isEnabled) private var isEnabled

    package init() {}

    package func body(content: Content) -> some View {
        content
            .environment(\.isEnabled, isEnabled || isWide)
            .onScrollGeometryChange(for: Bool.self) { geometry in
                geometry.contentSize.width - geometry.containerSize.width > 1
            } action: { _, wide in
                isWide = wide
            }
            .onScrollPhaseChange { _, phase in dragging = phase == .interacting }
            .preference(key: SidewaysScrolling.self, value: dragging)
            .scrollIndicators(.hidden)
            .scrollBounceBehavior(.basedOnSize, axes: .horizontal)
    }
}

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
    @Environment(\.isEnabled) private var isEnabled

    private struct Hidden: Equatable {
        var leading = false
        var trailing = false
    }

    private static var fadeWidth: CGFloat { 20 }

    var body: some View {
        ScrollView(.horizontal) {
            content.disabled(!isEnabled)
        }
        .modifier(SidewaysPan())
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
