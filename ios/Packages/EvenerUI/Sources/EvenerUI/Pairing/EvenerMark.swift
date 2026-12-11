import EvenerDesign
import SwiftUI

/// The app's mark: two level bars, an equals sign, with the upper bar giving
/// up its trailing end to an amber dot.
///
/// The amber dot is the "needs you" signal, and on the first screen it means
/// just that: nothing can happen until the person pairs a hub.
struct EvenerMark: View {
    // The mark stands over a large title and grows with it.
    @ScaledMetric(relativeTo: .largeTitle) private var width: CGFloat = 56

    var body: some View {
        // The app icon's proportions (ios/scripts/render-app-icon.swift): on
        // a mark 548 units wide the bars are 116 thick and 108 apart, and the
        // dot, as wide as a bar is thick, stands 46 clear of the upper bar.
        let unit = width / 548
        let bar = 116 * unit
        VStack(alignment: .leading, spacing: 108 * unit) {
            HStack(spacing: 46 * unit) {
                Capsule()
                    .fill(Theme.ink)
                    .frame(width: (548 - 116 - 46) * unit, height: bar)
                Circle()
                    .fill(Signal.needsYou.mark)
                    .frame(width: bar, height: bar)
            }
            Capsule()
                .fill(Theme.ink)
                .frame(width: width, height: bar)
        }
        // A mark keeps its shape where text runs right to left.
        .environment(\.layoutDirection, .leftToRight)
        .accessibilityElement()
        .accessibilityLabel(Text("Evener", comment: "Accessibility label of the app's mark on the pairing screen."))
        .accessibilityAddTraits(.isImage)
    }
}
