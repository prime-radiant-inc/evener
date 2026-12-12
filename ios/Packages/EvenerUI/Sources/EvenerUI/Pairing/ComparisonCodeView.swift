import EvenerDesign
import SwiftUI

/// The comparison code, set large enough to read across a desk.
///
/// It is laid out as the hub lays it out beside the Approve button: four
/// lines of two groups (docs/device-pairing.md), so the two can be compared
/// line by line.
struct ComparisonCodeView: View {
    /// Eight groups of four hexadecimal digits.
    let groups: [String]

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            // The lines never move, so each is known by its place.
            ForEach(lines.indices, id: \.self) { index in
                Text(lines[index])
                    .lineLimit(1)
                    .minimumScaleFactor(0.4)
            }
        }
        .font(.system(.largeTitle, design: .monospaced, weight: .semibold))
        // The code is the one thing on this screen read from a distance, so
        // it is never set smaller than an accessibility size, whatever the
        // person's text size. Each line still shrinks to fit a narrow window.
        .dynamicTypeSize(DynamicTypeSize.accessibility3...)
        .foregroundStyle(Theme.ink)
        .padding(.vertical, 18)
        .padding(.horizontal, 20)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Theme.inset, in: RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous))
        .accessibilityElement()
        .accessibilityLabel(Text("Comparison code", comment: "Accessibility label of the code compared during pairing."))
        .accessibilityValue(Text(spoken))
    }

    /// Two groups to a line, parted the way the hub parts them.
    private var lines: [String] {
        stride(from: 0, to: groups.count, by: 2).map { groups[$0..<min($0 + 2, groups.count)].joined(separator: "  ") }
    }

    /// The code digit by digit, with a pause between groups, so VoiceOver
    /// spells it instead of reading groups as words or numbers.
    private var spoken: String {
        groups.map { $0.map(String.init).joined(separator: " ") }.joined(separator: ", ")
    }
}
