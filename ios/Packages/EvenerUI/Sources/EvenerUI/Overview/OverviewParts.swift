import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

extension OverviewSection {
    var title: LocalizedStringResource {
        switch self {
        case .agents: "Agents"
        case .jobs: "Jobs"
        case .watches: "Watches"
        case .tasks: "Tasks"
        case .links: "Saved links"
        case .notes: "Notes"
        case .info: "Session info"
        }
    }

    var symbol: String {
        switch self {
        case .agents: "person.2"
        case .jobs: "terminal"
        case .watches: "eye"
        case .tasks: "checklist"
        case .links: "link"
        case .notes: "note.text"
        case .info: "info.circle"
        }
    }
}

/// The section choices the inspector's switcher and the conversation's
/// session menu share, in the one order `OverviewSection` declares.
/// `current` marks the page on show; the conversation has none.
struct OverviewSectionMenuItems: View {
    let current: OverviewSection?
    let identifierPrefix: String
    let choose: (OverviewSection) -> Void

    var body: some View {
        ForEach(OverviewSection.allCases, id: \.self) { destination in
            Button {
                choose(destination)
            } label: {
                Label {
                    Text(destination.title)
                } icon: {
                    Image(systemName: destination == current ? "checkmark" : destination.symbol)
                }
            }
            .accessibilityIdentifier("\(identifierPrefix).\(destination.rawValue)")
        }
    }
}

/// The next page stays available even when the first page had no visible
/// rows. Each request belongs to the collection whose button was pressed.
struct MoreActivity: View {
    let title: LocalizedStringResource
    let loading: Bool
    let load: () async -> Void

    var body: some View {
        Button {
            Task { await load() }
        } label: {
            Label {
                Text(title)
            } icon: {
                Image(systemName: "chevron.down")
            }
            .textStyle(.supporting)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .padding(.horizontal, Metrics.pageMargin)
        }
        .disabled(loading)
        .overviewRow()
    }
}

struct OverviewDisclosure<Label: View>: View {
    @Binding var isExpanded: Bool
    @ViewBuilder let label: () -> Label

    var body: some View {
        Button {
            isExpanded.toggle()
        } label: {
            SwiftUI.Label {
                label()
            } icon: {
                Image(systemName: isExpanded ? "chevron.down" : "chevron.right")
            }
            .textStyle(.supporting)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .padding(.horizontal, Metrics.pageMargin)
            .contentShape(Rectangle())
        }
        .accessibilityValue(isExpanded ? Text("Expanded") : Text("Collapsed"))
        .overviewRow()
    }
}

extension View {
    /// The person's row-density preference also applies to multiline inspector rows.
    func inspectorRowPadding(_ standard: CGFloat = 12) -> some View {
        modifier(InspectorRowPadding(standard: standard))
    }

    /// A row of the Overview's list: flat on the paper, edge to edge so the
    /// row brings its own margins, its separator starting at the row text.
    func overviewRow(textInset: CGFloat = Metrics.rowTextInset) -> some View {
        listRowInsets(EdgeInsets())
            .listRowSeparatorTint(Theme.hairline)
            .alignmentGuide(.listRowSeparatorLeading) { _ in textInset }
    }

    /// A long press offers Copy for `value`: a path, a branch, a model.
    /// VoiceOver offers the same Copy as an action on the row.
    func copiesOnLongPress(_ value: String) -> some View {
        let copy = Button {
            UIPasteboard.general.string = value
        } label: {
            Label {
                Text("Copy", comment: "Menu item that copies a value, such as a path, to the clipboard.")
            } icon: {
                Image(systemName: "doc.on.doc")
            }
        }
        .accessibilityIdentifier("overview.copy")
        return contextMenu { copy }
            .accessibilityActions { copy }
    }
}

private struct InspectorRowPadding: ViewModifier {
    let standard: CGFloat
    @Environment(\.comfortableSpacing) private var comfortable

    func body(content: Content) -> some View {
        content.padding(.vertical, comfortable ? standard : standard - 4)
    }
}

/// The chevron at the trailing edge of a row that pushes a screen. At the
/// accessibility text sizes the row's text needs the width more, so it is
/// left out.
struct PushChevron: View {
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        if !dynamicTypeSize.isAccessibilitySize {
            Image(systemName: "chevron.forward")
                .font(.system(.footnote, design: .default, weight: .semibold))
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
        }
    }
}

extension Duration {
    /// A short span in its largest unit: "40s", "3m", "2h".
    var shortly: Text {
        Text(self, format: .units(allowed: [.hours, .minutes, .seconds], width: .narrow, maximumUnitCount: 1))
    }
}

/// How often a running row's clock words ("3m", "Quiet for 40s") are
/// measured again. Seconds are the finest unit they show.
let overviewClockTick: TimeInterval = 1
