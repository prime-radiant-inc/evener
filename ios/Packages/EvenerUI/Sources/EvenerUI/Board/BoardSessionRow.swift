import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// One session's row, wherever the Board lists it: a live band, a pinned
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
    /// The deck owns the Needs you rows, including how a decision opens.
    var isNeedsYou = false
    var band: BoardBand?
    /// Opens the row's session; nil opens its conversation.
    var open: (() -> Void)?

    @Environment(AppModel.self) private var app

    var body: some View {
        let board = hub.board
        let canArchive = board.canArchive(row)
        Button {
            openSession()
        } label: {
            BoardSessionRowLabel(
                row: row, isNested: isNested, band: isNeedsYou ? .needsYou : band,
                hostLabel: board.manifest?.sources.first { $0.id == row.hostId }?.label)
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
                openSession()
            } label: {
                Label {
                    Text("Open", comment: "Context menu action that opens a session's conversation.")
                } icon: {
                    Image(systemName: "bubble.left")
                }
            }
            if row.unseen { BoardMarkReadButton(board: board, row: row) }
            Button("Session info", systemImage: "info.circle") {
                app.router.present(.overview(ref: row.ref, section: .info, boardRow: row.summary))
            }
            .accessibilityIdentifier("board.rowAction.info")
            if canArchive { BoardArchiveButton(board: board, row: row) }
        }
    }

    private func openSession() {
        if let open { open() } else { app.router.open(row.ref) }
    }
}

/// Distances only the Board's rows use.
enum BoardMetrics {
    /// How far a project's sessions sit in from the project's own row.
    static let nestedIndent: CGFloat = 16
    /// The space between two sections of the Board.
    static let sectionGap = Space.xl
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

/// Name, activity and metadata. VoiceOver reads them as one element.
struct BoardSessionRowLabel: View, Equatable {
    let row: BoardRow
    let isNested: Bool
    var band: BoardBand?
    var hostLabel: String?

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.comfortableSpacing) private var comfortableSpacing

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.row == rhs.row && lhs.isNested == rhs.isNested && lhs.band == rhs.band && lhs.hostLabel == rhs.hostLabel
    }

    var body: some View {
        if row.activityDate != nil {
            // An age is only true for a minute.
            TimelineView(.everyMinute) { timeline in
                content(now: timeline.date)
            }
        } else {
            content(now: .distantPast)
        }
    }

    private var remoteHost: Text? {
        guard !LaunchHost.isLocal(row.hostId) else { return nil }
        return Text(verbatim: hostLabel ?? row.hostId)
    }

    private func content(now: Date) -> some View {
        let roomy = dynamicTypeSize.isAccessibilitySize
        let age = row.activityDate.map { BoardWords.age(of: $0, now: now) }
        let project = isNested || row.project.isEmpty ? nil : Text(verbatim: row.project)
        let manager = StateWords.managerRole(
            manager: row.summary.manager, projectManager: row.summary.projectManager)
        let facts = BoardWords.joined([project, remoteHost?.fontWeight(.medium), manager, age])
        return MarkedRow {
            mark
        } content: {
            VStack(alignment: .leading, spacing: roomy ? Space.xs : Space.xxs) {
                HStack(alignment: .firstTextBaseline, spacing: Space.s) {
                    row.titleText
                        .textStyle(.rowTitle)
                        .fontWeight(row.unseen ? .semibold : .medium)
                        .foregroundStyle(Theme.ink)
                        .lineLimit(roomy ? 2 : 1)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if !roomy, row.signal == .working { pulse }
                }
                if let line = row.secondLine() ?? row.state.word {
                    line
                        .textStyle(.supporting)
                        .fontWeight(.regular)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(roomy && row.state != .working ? 2 : 1)
                }
                if facts != nil || (roomy && row.signal == .working) {
                    HStack(spacing: Space.m) {
                        if let facts {
                            facts
                                .textStyle(.caption)
                                .foregroundStyle(Theme.inkSecondary)
                                .lineLimit(roomy ? nil : 1)
                                .truncationMode(.middle)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                        if roomy, row.signal == .working { pulse }
                    }
                }
            }
        }
        .padding(.leading, isNested ? BoardMetrics.nestedIndent : 0)
        .padding(.vertical, comfortableSpacing ? 12 : 8)
        .frame(minHeight: Metrics.minimumTarget)
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(row.spokenLabel(
            now: now, includeProject: !isNested, remoteHost: remoteHost))
    }

    private var pulse: some View {
        PulseTrace(levels: PulseLevels.levels(forCounts: row.pulse ?? [], ticks: BoardPulse.ticks))
            .opacity(row.pulse == nil ? 0 : 1)
    }

    @ViewBuilder private var mark: some View {
        if let signal = row.signal {
            // The section names its own signal. A failure in Needs you and
            // work on behalf of a waiting session still need their marks.
            if !(band == .needsYou && signal == .needsYou || band == .working && signal == .working) {
                StatusMark(signal)
            }
        } else if row.unseen {
            UnreadDot()
        }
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
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .background {
                RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
                    .fill(Theme.wash)
                    .padding(.horizontal, 8)
                    .opacity(isSelected || configuration.isPressed ? 1 : 0)
                    .animation(reduceMotion ? nil : .easeOut(duration: 0.2), value: isSelected)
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
