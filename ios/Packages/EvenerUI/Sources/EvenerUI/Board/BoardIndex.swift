import EvenerCore
import EvenerDesign
import SwiftUI

extension BoardBand {
    var title: LocalizedStringResource {
        switch self {
        case .needsYou: "Needs you"
        case .working: "Working"
        case .waiting: "Waiting"
        case .idle: "Idle"
        }
    }

    var filterName: String {
        switch self {
        case .needsYou: "needsYou"
        case .working: "working"
        case .waiting: "waiting"
        case .idle: "idle"
        }
    }
}

/// The counts describe sessions, not the extra places they appear under a
/// pin or a project. All is the only control that clears a filter.
struct BoardIndex: View {
    let needsYou: Int
    let bands: BoardBands
    let recent: Int
    let hasMoreLiveSessions: Bool
    let hasMoreNeedsYou: Bool
    @Binding var selection: BoardBand?

    var body: some View {
        WrappingRows(spacing: Space.s, fillsWidth: true) {
            filter(nil)
            ForEach(BoardBand.allCases, id: \.self) { band in
                filter(band)
            }
        }
        .padding(.vertical, 4)
        .padding(.horizontal, Metrics.pageMargin)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Filter sessions")
    }

    func total(in band: BoardBand?) -> Int {
        if let band { return band == .needsYou ? needsYou : bands[band].count }
        return needsYou + bands.working.count + bands.waiting.count + bands.idle.count + recent
    }

    private func filter(_ band: BoardBand?) -> some View {
        let selected = selection == band
        let total = total(in: band)
        let title = band?.title ?? "All"
        return Button {
            selection = band
        } label: {
            VStack(spacing: 1) {
                count(total, in: band)
                    .textStyle(.rowTitle)
                    .monospacedDigit()
                Text(title)
                    .textStyle(.caption)
            }
            .foregroundStyle(selected ? Theme.ink : Theme.inkSecondary)
            .padding(.bottom, 4)
            .frame(minWidth: Metrics.minimumTarget, maxWidth: .infinity, minHeight: Metrics.minimumTarget)
            .overlay(alignment: .bottom) {
                if selected { Rectangle().fill(Theme.accent).frame(height: 2) }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(Text(title))
        .accessibilityValue(count(total, in: band, spoken: true))
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityIdentifier("board.filter.\(band?.filterName ?? "all")")
    }

    func count(_ value: Int, in band: BoardBand?, spoken: Bool = false) -> Text {
        let partial = switch band {
        case nil: hasMoreLiveSessions || hasMoreNeedsYou
        case .needsYou: hasMoreNeedsYou
        case .working, .waiting, .idle: hasMoreLiveSessions
        }
        if partial {
            return spoken ? Text("At least \(value)") : Text("\(value)+")
        }
        return Text(value, format: .number)
    }
}
