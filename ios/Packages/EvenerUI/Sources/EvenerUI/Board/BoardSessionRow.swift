import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// One session's row, wherever the Board lists it: Working, Recent, a pinned
/// section or a project. Tapping it opens the conversation, a swipe archives
/// it, and a long press offers session actions.
struct BoardSessionRow: View {
    let hub: HubScope
    let row: BoardRow
    /// The row's conversation is the one open beside the Board.
    var isSelected = false
    /// The row sits inside an expanded project, a step in from the project.
    var isNested = false
    /// The last row of its list draws no line under itself.
    var isLast = false

    @Environment(AppModel.self) private var app
    @State private var managing = false

    var body: some View {
        let board = hub.board
        let canArchive = board.canArchive(row)
        Button {
            app.router.open(row.ref)
        } label: {
            BoardSessionRowLabel(row: row, isNested: isNested)
                .equatable()
        }
        .buttonStyle(BoardRowButtonStyle(isSelected: isSelected))
        // On the button itself, so the line drawn over it is not a second
        // element by the same name.
        .accessibilityIdentifier("board.row.\(row.ref)")
        .overlay(alignment: .bottom) {
            if !isLast {
                RowSeparator()
                    .padding(.leading, isNested ? BoardMetrics.nestedIndent : 0)
            }
        }
        .opacity(board.isArchiving(row) ? 0.4 : 1)
        .modifier(BoardArchiveSwipe(board: board, row: row, canArchive: canArchive))
        .contextMenu {
            Button {
                app.router.open(row.ref)
            } label: {
                Label {
                    Text("Open", comment: "Context menu action that opens a session's conversation.")
                } icon: {
                    Image(systemName: "bubble.left")
                }
            }
            if row.unseen { BoardMarkReadButton(board: board, row: row) }
            SessionSettingsButton { managing = true }
                .accessibilityIdentifier("board.rowAction.manage")
            if canArchive { BoardArchiveButton(board: board, row: row) }
        }
        .sheet(isPresented: $managing) { BoardManagementSheet(hub: hub, target: .session(row.ref, row.summary)) }
    }
}

/// Distances only the Board's rows use.
enum BoardMetrics {
    /// How far a project's sessions sit in from the project's own row.
    static let nestedIndent: CGFloat = 16
    /// The space between two sections of the Board.
    static let sectionGap: CGFloat = 30
}

/// Swipe to archive, on a row that can be archived. A row that cannot be
/// takes no swipe at all: one with nothing behind it would still slide.
/// Whether a row can be archived is a fact of the session, so a row is one
/// or the other for as long as it shows.
private struct BoardArchiveSwipe: ViewModifier {
    let board: BoardStore
    let row: BoardRow
    let canArchive: Bool

    func body(content: Content) -> some View {
        if canArchive {
            content.swipeActions(edge: .trailing) {
                BoardArchiveButton(board: board, row: row)
            }
        } else {
            content
        }
    }
}

/// Archives a session, or brings an archived one back. The row dims until
/// the hub's navigation settles it, and then shows wherever the hub has it.
private struct BoardArchiveButton: View {
    let board: BoardStore
    let row: BoardRow

    var body: some View {
        let archived = row.summary.archived
        Button {
            Task { _ = archived ? await board.unarchive(row) : await board.archive(row) }
        } label: {
            Label {
                archived
                    ? Text("Unarchive", comment: "Action that brings an archived session back.")
                    : Text("Archive", comment: "Action that archives a session.")
            } icon: {
                Image(systemName: archived ? "tray.and.arrow.up" : "archivebox")
            }
        }
        .tint(Theme.accentFill)
        .accessibilityIdentifier("board.rowAction.archive")
    }
}

/// Marks everything in a session as seen without opening it.
private struct BoardMarkReadButton: View {
    let board: BoardStore
    let row: BoardRow

    var body: some View {
        Button {
            board.opened(ref: row.ref)
        } label: {
            Label {
                Text("Mark as read", comment: "Action that clears a session's unread dot.")
            } icon: {
                Image(systemName: "envelope.open")
            }
        }
        .tint(Theme.secondaryAction)
        .accessibilityIdentifier("board.rowAction.markRead")
    }
}

/// What a row shows: the state's mark, the name, one line under it, and at
/// the trailing edge the pulse of a working session or the age of a settled
/// one. VoiceOver reads it as one element.
struct BoardSessionRowLabel: View, Equatable {
    let row: BoardRow
    let isNested: Bool

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.comfortableSpacing) private var comfortableSpacing

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.row == rhs.row && lhs.isNested == rhs.isNested
    }

    var body: some View {
        if let settledAt = row.settledAt, row.state != .working {
            // An age is only true for a minute.
            TimelineView(.everyMinute) { timeline in
                content(settledAt: settledAt, now: timeline.date)
            }
        } else {
            content(settledAt: nil, now: .distantPast)
        }
    }

    private func content(settledAt: Date?, now: Date) -> some View {
        // At the accessibility sizes a line holds a few words, so nothing
        // is cut short and the trailing fact moves under the text.
        let roomy = dynamicTypeSize.isAccessibilitySize
        return MarkedRow {
            mark
        } content: {
            VStack(alignment: .leading, spacing: 3) {
                BoardAdaptiveRow(alignment: .firstTextBaseline, spacing: 8) {
                    title
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if row.state == .working {
                        PulseTrace(levels: PulseLevels.levels(forCounts: row.pulse ?? [], ticks: BoardPulse.ticks))
                            .opacity(row.pulse == nil ? 0 : 1)
                    } else if let settledAt {
                        BoardWords.age(of: settledAt, now: now)
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkTertiary)
                    }
                }
                if let line = row.secondLine() {
                    line
                        .textStyle(.supporting)
                        .foregroundStyle(lineInk)
                        .lineLimit(roomy ? nil : 2)
                }
                if row.summary.manager {
                    Label("Manager", systemImage: "person.2")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                }
                if !isNested, !row.project.isEmpty {
                    Label(row.project, systemImage: "folder")
                        .labelStyle(.titleAndIcon)
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(roomy ? nil : 1)
                }
            }
        }
        .padding(.leading, isNested ? BoardMetrics.nestedIndent : 0)
        .padding(.vertical, comfortableSpacing ? 12 : 8)
        .frame(minHeight: Metrics.minimumTarget)
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(row.spokenLabel(now: now, includeProject: !isNested))
    }

    private var title: some View {
        row.titleText
            .textStyle(.rowTitle)
            .fontWeight(isEmphasized ? .semibold : .regular)
            .foregroundStyle(Theme.ink)
            .lineLimit(dynamicTypeSize.isAccessibilitySize ? nil : 2)
    }

    @ViewBuilder private var mark: some View {
        if let signal = row.state.signal {
            StatusMark(signal)
        } else if row.unseen {
            UnreadDot()
        }
    }

    /// A session with something going on, or something new, is set heavier
    /// than one at rest.
    private var isEmphasized: Bool {
        row.state.signal != nil || row.unseen
    }

    private var lineInk: Color {
        row.state == .working && row.reason?.asksForALook == true ? Signal.needsYou.ink : Theme.inkSecondary
    }
}

/// The pulse trace's window: the seven one-minute counts the hub reports.
enum BoardPulse {
    static let ticks = 7
}

/// A row's own press and selection: a wash of ink, rounded and a little in
/// from the edges, as a sidebar marks its selection.
struct BoardRowButtonStyle: ButtonStyle {
    let isSelected: Bool

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .background {
                RoundedRectangle(cornerRadius: 14, style: .continuous)
                    .fill(isSelected ? Theme.selectedRow : Theme.wash)
                    .padding(.horizontal, 8)
                    .opacity(isSelected || configuration.isPressed ? 1 : 0)
                    .animation(.easeOut(duration: 0.2), value: isSelected)
            }
            .accessibilityAddTraits(isSelected ? .isSelected : [])
    }
}


/// Things that share a line at ordinary text sizes and stack at the
/// accessibility sizes, where a line is too narrow to hold them side by side.
struct BoardAdaptiveRow<Content: View>: View {
    var alignment: VerticalAlignment = .center
    var spacing: CGFloat = 10
    @ViewBuilder let content: Content

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let layout = dynamicTypeSize.isAccessibilitySize
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: spacing))
            : AnyLayout(HStackLayout(alignment: alignment, spacing: spacing))
        layout {
            content
        }
    }
}
