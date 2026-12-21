import Accessibility
import EvenerDesign
import SwiftUI

enum BoardDestination: String {
    case needsYou, working, waiting, recent, projects

    var title: LocalizedStringResource {
        switch self {
        case .needsYou: "Needs you"
        case .working: "Working"
        case .waiting: "Waiting"
        case .recent: "Recent"
        case .projects: "Projects"
        }
    }
}

/// The sections with something to see. Each count jumps past intervening
/// cards without collapsing them or changing which session is selected.
struct BoardIndex: View {
    let needsYou: Int
    let working: Int
    let waiting: Int
    let recent: Int
    let projects: Int
    let hasMoreLiveSessions: Bool
    let scroll: ScrollViewProxy

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    /// Between one section's count and label and the next's (board 16).
    private static let columnGap: CGFloat = 22
    /// Between the amber dot and the Needs you count (board 16).
    private static let dotToCount: CGFloat = 6

    var body: some View {
        let sections: [(destination: BoardDestination, count: Int)] = [
            (.needsYou, needsYou), (.working, working), (.waiting, waiting), (.recent, recent),
            (.projects, projects)
        ].filter { $0.1 > 0 }
        if sections.count > 1 {
            Group {
                if dynamicTypeSize.isAccessibilitySize {
                    sectionsMenu(sections)
                } else {
                    ViewThatFits(in: .horizontal) {
                        inlineShortcuts(sections)
                        sectionsMenu(sections)
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .foregroundStyle(Theme.ink)
            .padding(.vertical, 4)
            .overlay(alignment: .top) { Hairline() }
            .overlay(alignment: .bottom) { Hairline() }
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.bottom, 18)
        }
    }

    private func inlineShortcuts(_ sections: [(destination: BoardDestination, count: Int)]) -> some View {
        HStack(spacing: Self.columnGap) {
            ForEach(sections, id: \.destination) { section in
                Button {
                    jump(to: section.destination)
                } label: {
                    VStack(alignment: .leading, spacing: 1) {
                        HStack(spacing: Self.dotToCount) {
                            if section.destination == .needsYou {
                                // The label beside it already says Needs you.
                                StatusMark(.needsYou)
                                    .accessibilityHidden(true)
                            }
                            count(section.count, in: section.destination)
                                .textStyle(.rowTitle)
                                .monospacedDigit()
                        }
                        Text(section.destination.title)
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                    .fixedSize()
                    .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(Text(section.destination.title))
                .accessibilityValue(count(section.count, in: section.destination, spoken: true))
                .accessibilityHint("Jumps to this section")
                .accessibilityIdentifier("board.jump.\(section.destination.rawValue)")
            }
        }
    }

    private func sectionsMenu(_ sections: [(destination: BoardDestination, count: Int)]) -> some View {
        Menu {
            ForEach(sections, id: \.destination) { section in
                Button {
                    jump(to: section.destination)
                } label: {
                    Text("\(Text(section.destination.title)) (\(count(section.count, in: section.destination)))")
                }
                .accessibilityLabel(Text(section.destination.title))
                .accessibilityValue(count(section.count, in: section.destination, spoken: true))
                .accessibilityIdentifier("board.jump.\(section.destination.rawValue)")
            }
        } label: {
            Label {
                Text("Sections", comment: "The menu of the Board's sections, which jumps to the one picked.")
            } icon: {
                Image(systemName: "list.bullet")
            }
                .textStyle(.supporting)
                .frame(minHeight: Metrics.minimumTarget)
        }
        .accessibilityIdentifier("board.jump.menu")
    }

    private func count(_ value: Int, in section: BoardDestination, spoken: Bool = false) -> Text {
        // Live pages can add working, waiting and recent sessions.
        if hasMoreLiveSessions, section == .working || section == .waiting || section == .recent {
            return spoken ? Text("At least \(value)") : Text("\(value)+")
        }
        return Text(value, format: .number)
    }

    private func jump(to section: BoardDestination) {
        withAnimation(reduceMotion ? nil : .snappy) {
            scroll.scrollTo(section, anchor: .top)
        } completion: {
            AccessibilityNotification.PageScrolled(String(localized: section.title)).post()
        }
    }
}
