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
    /// The row stands in Needs you, where it says which session waits on
    /// the person and leaves what it waits on to the conversation.
    var isNeedsYou = false
    /// Opens the row's session; nil opens its conversation.
    var open: (() -> Void)?

    @Environment(AppModel.self) private var app

    var body: some View {
        let board = hub.board
        let canArchive = board.canArchive(row)
        Button {
            openSession()
        } label: {
            BoardSessionRowLabel(row: row, isNested: isNested, isNeedsYou: isNeedsYou)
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

/// What a row shows: the state's mark, the name, one line under it, and at
/// the trailing edge the pulse of a working session or the age of a settled
/// one. VoiceOver reads it as one element.
struct BoardSessionRowLabel: View, Equatable {
    let row: BoardRow
    let isNested: Bool
    var isNeedsYou = false

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.comfortableSpacing) private var comfortableSpacing

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.row == rhs.row && lhs.isNested == rhs.isNested && lhs.isNeedsYou == rhs.isNeedsYou
    }

    var body: some View {
        // A Needs-you row's age is how long it has waited on the person.
        if let settledAt = isNeedsYou ? row.updatedAt : row.settledAt, row.signal != .working {
            // An age is only true for a minute.
            TimelineView(.everyMinute) { timeline in
                content(settledAt: settledAt, now: timeline.date)
            }
        } else {
            content(settledAt: nil, now: .distantPast)
        }
    }

    private func content(settledAt: Date?, now: Date) -> some View {
        // At the accessibility sizes a line holds a few words, so the title
        // has its line to itself, and the age and the pulse join the row's
        // last line.
        let roomy = dynamicTypeSize.isAccessibilitySize
        let age = settledAt.map { BoardWords.age(of: $0, now: now) }
        let place = isNested || isNeedsYou || row.project.isEmpty ? nil : Text(verbatim: row.project)
        return MarkedRow {
            mark
        } content: {
            VStack(alignment: .leading, spacing: roomy ? Space.xs : Space.xxs) {
                HStack(alignment: .firstTextBaseline, spacing: Space.s) {
                    title
                        .frame(maxWidth: .infinity, alignment: .leading)
                    if !roomy {
                        if row.signal == .working {
                            pulse
                        } else if let age {
                            fact(age)
                        }
                    }
                }
                // A Needs-you row's last line is the one under its title.
                if let line = isNeedsYou ? row.needsYouLine(age: roomy ? age : nil) : row.secondLine() {
                    line
                        .textStyle(.supporting)
                        .foregroundStyle(lineInk)
                        .lineLimit(lineLimit(roomy: roomy))
                }
                if row.summary.manager {
                    Text("Manager")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                }
                if roomy {
                    let facts = BoardWords.joined([place, isNeedsYou ? nil : age])
                    if facts != nil || row.signal == .working {
                        HStack(spacing: Space.m) {
                            if let facts {
                                fact(facts)
                                    .frame(maxWidth: .infinity, alignment: .leading)
                            }
                            if row.signal == .working { pulse }
                        }
                    }
                } else if let place {
                    fact(place)
                        .lineLimit(1)
                }
            }
        }
        .padding(.leading, isNested ? BoardMetrics.nestedIndent : 0)
        .padding(.vertical, comfortableSpacing ? 12 : 8)
        .frame(minHeight: Metrics.minimumTarget)
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(
            isNeedsYou ? row.needsYouSpokenLabel(now: now) : row.spokenLabel(now: now, includeProject: !isNested))
    }

    private var title: some View {
        row.titleText
            .textStyle(.rowTitle)
            .fontWeight(isEmphasized ? .semibold : .regular)
            .foregroundStyle(Theme.ink)
            .lineLimit(2)
    }

    private var pulse: some View {
        PulseTrace(levels: PulseLevels.levels(forCounts: row.pulse ?? [], ticks: BoardPulse.ticks))
            .opacity(row.pulse == nil ? 0 : 1)
    }

    /// The age and the project, said quietly.
    private func fact(_ text: Text) -> some View {
        text
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
    }

    /// What a session is doing takes one line, cut at its end, and the preview
    /// of its last reply two. A Needs-you line wraps at the accessibility
    /// sizes, where it also carries the age.
    private func lineLimit(roomy: Bool) -> Int? {
        if isNeedsYou { return roomy ? nil : 1 }
        switch row.state {
        case .idle, .shutDown: return 2
        default: return 1
        }
    }

    @ViewBuilder private var mark: some View {
        if let signal = row.signal {
            StatusMark(signal)
        } else if row.unseen {
            UnreadDot()
        }
    }

    /// A session with something going on, or something new, is set heavier
    /// than one at rest.
    private var isEmphasized: Bool {
        row.signal != nil || row.unseen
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
                RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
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
