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
            FoldLine(words: Text(title), style: .supporting, isOpen: false)
                .overviewFoldRow(leading: Metrics.rowTextInset)
        }
        .disabled(loading)
        .overviewRow()
    }
}

/// A row that unfolds more rows in place: its words in secondary ink at the
/// row text, the fold's chevron after them.
struct OverviewDisclosure: View {
    @Binding var isExpanded: Bool
    /// Where the words start: the row text, or the page margin on a page
    /// whose rows start there.
    var leading: CGFloat = Metrics.rowTextInset
    let label: Text

    var body: some View {
        Button {
            isExpanded.toggle()
        } label: {
            FoldLine(words: label, style: .supporting, isOpen: isExpanded)
                .overviewFoldRow(leading: leading)
        }
        .accessibilityValue(isExpanded ? Text("Expanded") : Text("Collapsed"))
        .overviewRow(textInset: leading)
    }
}

private extension View {
    func overviewFoldRow(leading: CGFloat) -> some View {
        frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .padding(.leading, leading)
            .padding(.trailing, Metrics.pageMargin)
            .contentShape(Rectangle())
    }
}

/// What the end of a row says a tap does.
enum OverviewRowEnd {
    /// Nothing: the row goes nowhere.
    case none
    /// Goes to another page of the sheet.
    case push
    /// Leaves Evener, for Safari or another app.
    case leaves
}

/// The words of an Overview row: the title line, then the row's other
/// lines. The title line carries one short fact (an age, a count, a state)
/// and, at the trailing edge, the mark of where a tap goes.
///
/// At the accessibility text sizes the title needs the line's width, so the
/// fact leaves it for the row's last line. The end mark stays on the first
/// line at every size: its place is what tells it from a fold's chevron.
struct OverviewRowLines<Title: View, Fact: View, Lines: View>: View {
    var end: OverviewRowEnd = .none
    @ViewBuilder let title: () -> Title
    @ViewBuilder var fact: () -> Fact
    @ViewBuilder var lines: () -> Lines

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let factOnTitleLine = !dynamicTypeSize.isAccessibilitySize
        VStack(alignment: .leading, spacing: Space.xxs) {
            HStack(alignment: .firstTextBaseline, spacing: Space.s) {
                title()
                    .frame(maxWidth: .infinity, alignment: .leading)
                if factOnTitleLine { styledFact }
                endMark
            }
            lines()
            if !factOnTitleLine { styledFact }
        }
    }

    private var styledFact: some View {
        fact()
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
    }

    @ViewBuilder private var endMark: some View {
        switch end {
        case .none: EmptyView()
        case .push: PushChevron()
        case .leaves:
            Image(systemName: "arrow.up.right")
                .textStyle(.mark)
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
        }
    }
}

extension OverviewRowLines where Lines == EmptyView {
    init(
        end: OverviewRowEnd = .none, @ViewBuilder title: @escaping () -> Title,
        @ViewBuilder fact: @escaping () -> Fact
    ) {
        self.init(end: end, title: title, fact: fact) { EmptyView() }
    }
}

extension OverviewRowLines where Fact == EmptyView {
    init(
        end: OverviewRowEnd = .none, @ViewBuilder title: @escaping () -> Title,
        @ViewBuilder lines: @escaping () -> Lines
    ) {
        self.init(end: end, title: title, fact: { EmptyView() }, lines: lines)
    }
}

extension OverviewRowLines where Fact == EmptyView, Lines == EmptyView {
    init(end: OverviewRowEnd = .none, @ViewBuilder title: @escaping () -> Title) {
        self.init(end: end, title: title, fact: { EmptyView() }, lines: { EmptyView() })
    }
}

/// A label over a group of rows inside a page: Activity, Workspace.
struct GroupLabel: View {
    let title: LocalizedStringKey
    /// False for words set beside a label in its style, such as a goal's
    /// status, which VoiceOver must not stop on as the start of a group.
    let isHeading: Bool

    init(_ title: LocalizedStringKey, isHeading: Bool = true) {
        self.title = title
        self.isHeading = isHeading
    }

    var body: some View {
        Text(title)
            .textStyle(.groupLabel)
            .foregroundStyle(Theme.inkSecondary)
            .textCase(nil)
            .accessibilityAddTraits(isHeading ? .isHeader : [])
    }
}

extension View {
    /// The person's row-density preference also applies to multiline inspector rows.
    func inspectorRowPadding(_ standard: CGFloat = 12) -> some View {
        modifier(InspectorRowPadding(standard: standard))
    }

    /// A section of the Overview's list: hairlines only between its rows.
    /// A plain list draws the lines above the first row and under the last
    /// as the section's own separators, so hiding those leaves the rest.
    func overviewSection() -> some View {
        listSectionSeparator(.hidden)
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

/// The chevron at the trailing edge of a row that pushes a screen, kept at
/// every text size: its place at the edge is what tells it from a fold's.
struct PushChevron: View {
    var body: some View {
        Image(systemName: "chevron.forward")
            .textStyle(.mark)
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityHidden(true)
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
