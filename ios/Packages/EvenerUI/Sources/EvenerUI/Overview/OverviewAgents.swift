import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Failed and active delegate branches, with routine finished work folded.
/// Tapping a delegate pushes its transcript; a running one can be stopped.
///
/// Absent until the first read has rows, so it never shows empty.
struct OverviewAgents<SearchStatus: View>: View {
    let store: SessionActivityStore
    let query: SessionObjectQuery
    /// Whether the session's hub can stop a delegate directly.
    let canStop: Bool
    let open: (String) -> Void
    @ViewBuilder let searchStatus: (Bool) -> SearchStatus

    @State private var confirming: SubagentRow?
    /// Stops this sheet asked for whose answer has not come back.
    @State private var stopsSent: Set<String> = []
    @State private var problem: StopProblem?
    @State private var finishedExpanded = false

    var body: some View {
        let triage = store.presentation.root.map(DelegateTriage.init)
        let priority = triage?.priority ?? []
        let finished = triage?.finished ?? []
        let visible = query.isActive ? (priority + finished).filter(query.matches) : priority
        if !visible.isEmpty || (!query.isActive && (!finished.isEmpty || store.delegates.hasMore)) {
            Section {
                agentRows(visible)
                if !query.isActive && store.delegates.hasMore {
                    MoreActivity(title: moreTitle, loading: store.delegates.read.loading) {
                        await store.loadMore(.delegates)
                    }
                    .accessibilityIdentifier("overview.more.agents")
                }
                if !query.isActive && !finished.isEmpty {
                    OverviewDisclosure(isExpanded: $finishedExpanded) {
                        Text("^[\(finished.count) finished agent](inflect: true)")
                    }
                    .accessibilityIdentifier("overview.agents.finished")
                    if finishedExpanded { agentRows(finished) }
                }
            }
            .confirmationDialog(
                Text("Stop this agent?", comment: "Title of the confirmation before stopping a delegate."),
                item: $confirming,
                titleVisibility: .visible
            ) { row in
                Button {
                    stop(row)
                } label: {
                    Text("Stop \(row.title)", comment: "Confirms stopping a delegate. The placeholder is its name.")
                }
                .accessibilityIdentifier("overview.agent.stop.confirm")
                Button(role: .cancel) {} label: {
                    Text("Keep running", comment: "Cancels stopping a delegate.")
                }
            } message: { _ in
                Text(
                    "Its current run ends. Agents it started keep running.",
                    comment: "What stopping a delegate does.")
            }
            .alert(
                LocalizedStringResource("Couldn't stop the agent", comment: "Title when a delegate could not be stopped."),
                item: $problem
            ) { _ in
                Button(role: .cancel) {} label: {
                    Text("OK", comment: "Closes a message.")
                }
            } message: { problem in
                problem.message
            }
        }
        if query.isActive { searchStatus(!visible.isEmpty) }
    }

    private var moreTitle: LocalizedStringResource {
        let loaded = store.delegates.rows.count
        if let counts = store.summary?.delegates, counts.known, counts.total > loaded {
            return "More agents (\(loaded) of \(counts.total) loaded)"
        }
        return "More agents"
    }

    private func agentRows(_ rows: [SubagentRow]) -> some View {
        ForEach(rows) { row in
            let stopping = stopsSent.contains(row.id) || row.delegate.phase == DelegatePhase.stopping.rawValue
            AgentRow(row: row, target: row.transcript(in: store.ref), stopping: stopping, open: open)
                // A delegate already stopping has nothing more to stop.
                .modifier(StopOffer(row: row, offered: canStop && row.state == .running && !stopping) {
                    confirming = row
                })
                .overviewRow()
        }
    }

    private func stop(_ row: SubagentRow) {
        stopsSent.insert(row.id)
        Task {
            let result = await store.stopDelegate(row.delegateId)
            stopsSent.remove(row.id)
            switch result {
            case .stopping, .notRunning, .notFound:
                // The delegates collection says how it ended.
                break
            case .unsupported:
                problem = StopProblem(agent: row.title, kind: .unsupported)
            case .failed:
                problem = StopProblem(agent: row.title, kind: .failed)
            }
        }
    }
}

/// Why a stop the person asked for did not happen.
private struct StopProblem {
    enum Kind { case unsupported, failed }
    let agent: String
    let kind: Kind

    var message: Text {
        switch kind {
        case .unsupported:
            Text(
                "This hub can't stop an agent directly. Ask the session to stop \(agent) instead.",
                comment: "Why a delegate could not be stopped. The placeholder is its name.")
        case .failed:
            Text(
                "The hub didn't take the stop for \(agent).",
                comment: "Why a delegate could not be stopped. The placeholder is its name.")
        }
    }
}

/// Stop, offered on a running delegate as a swipe, in the long-press menu,
/// and as a VoiceOver action.
private struct StopOffer: ViewModifier {
    let row: SubagentRow
    let offered: Bool
    let ask: () -> Void

    func body(content: Content) -> some View {
        if offered {
            content
                .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                    Button(action: ask) { stopLabel }
                        .tint(Theme.destructiveAction)
                        .accessibilityIdentifier("overview.agent.stop")
                }
                .contextMenu {
                    Button(action: ask) { stopLabel }
                }
                .accessibilityAction(named: Text("Stop", comment: "Action that stops a running delegate."), ask)
        } else {
            content
        }
    }

    private var stopLabel: some View {
        Label {
            Text("Stop", comment: "Action that stops a running delegate.")
        } icon: {
            Image(systemName: "stop.circle")
        }
    }
}

/// One delegate: its mark, name, what it is doing, and for a running one
/// how long it has run and how long it has been quiet.
private struct AgentRow: View {
    let row: SubagentRow
    let target: String?
    /// A stop was asked for here, or the hub says the run is stopping.
    let stopping: Bool
    let open: (String) -> Void

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        Button {
            if let target { open(target) }
        } label: {
            MarkedRow {
                mark
            } content: {
                HStack(alignment: .center, spacing: 10) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(verbatim: row.title)
                            .textStyle(.rowTitle)
                            .foregroundStyle(Theme.ink)
                            .lineLimit(3)
                        if let nesting {
                            nesting
                                .textStyle(.caption)
                                .foregroundStyle(Theme.inkSecondary)
                                .lineLimit(2)
                        }
                        if let doing {
                            doing
                                .textStyle(.supporting)
                                .foregroundStyle(row.state == .failed ? Signal.failed.ink : Theme.inkSecondary)
                                .lineLimit(4)
                        }
                        if row.state == .running {
                            RunningClock(row: row)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    if target != nil { PushChevron() }
                }
            }
            .padding(.leading, indent)
            .inspectorRowPadding()
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(target == nil)
        .accessibilityElement(children: .combine)
        .accessibilityHint(target == nil ? Text("Transcript unavailable") : Text("Opens its transcript."))
        .accessibilityIdentifier("overview.agent")
    }

    @ViewBuilder private var mark: some View {
        switch row.state {
        case .running: StatusMark(.working)
        case .failed: StatusMark(.failed)
        case .done: EmptyView()
        }
    }

    /// One step of indentation per level of nesting. Deep trees stop
    /// indenting after a few levels, and at the accessibility text sizes
    /// sooner, so the name keeps room to read.
    private var indent: CGFloat {
        let levels = min(row.depth, dynamicTypeSize.isAccessibilitySize ? 1 : 3)
        return CGFloat(levels) * 18
    }

    private var nesting: Text? {
        guard let parent = row.parentTitle else { return nil }
        return Text("Started by \(parent)", comment: "The delegate that started this one.")
    }

    /// What the delegate is doing, or how it ended. A delegate that finished
    /// normally says nothing.
    private var doing: Text? {
        let delegate = row.delegate
        switch row.state {
        case .failed:
            let error = delegate.error.trimmingCharacters(in: .whitespacesAndNewlines)
            return error.isEmpty ? Text("Failed", comment: "A delegate's run failed.") : Text(verbatim: error)
        case .done:
            return row.stopped ? Text("Stopped", comment: "A delegate's run was stopped.") : nil
        case .running:
            if stopping {
                return Text("Stopping", comment: "A delegate is stopping.")
            }
            if row.heldByJobs > 0 {
                return Text(
                    "Waiting on ^[\(row.heldByJobs) job](inflect: true)",
                    comment: "A delegate waits for its shell jobs to end before it finishes.")
            }
            if row.heldBySubagents > 0 {
                return Text(
                    "Waiting on ^[\(row.heldBySubagents) agent](inflect: true)",
                    comment: "A delegate waits for the delegates it started before it finishes.")
            }
            let intent = delegate.latestIntent.trimmingCharacters(in: .whitespacesAndNewlines)
            if !intent.isEmpty { return Text(verbatim: intent) }
            if delegate.phase == DelegatePhase.settling.rawValue {
                return Text("Finishing", comment: "A delegate is settling its run.")
            }
            // Between turns a delegate waits on the session that started
            // it, never on the person, so it says whom it waits on.
            if delegate.phase == DelegatePhase.idle.rawValue {
                return Text(
                    "Waiting on the session",
                    comment: "A running delegate is idle until the session that started it sends it more work.")
            }
            return nil
        }
    }
}

/// How long a running delegate has run, and how long it has been quiet once
/// that is long enough to notice. Measured again every second.
private struct RunningClock: View {
    let row: SubagentRow

    var body: some View {
        TimelineView(.periodic(from: .now, by: overviewClockTick)) { context in
            let timing = row.timing(now: context.date)
            if let words = words(timing) {
                words
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
    }

    private func words(_ timing: DelegateTiming) -> Text? {
        let quiet = timing.quietFor.flatMap { $0 >= delegateQuietAfter ? $0 : nil }
        switch (timing.duration, quiet) {
        case (let duration?, let quiet?):
            return Text(
                "\(duration.shortly) · quiet for \(quiet.shortly)",
                comment: "How long a delegate has run, then how long it has been silent.")
        case (let duration?, nil):
            return duration.shortly
        case (nil, let quiet?):
            return Text("Quiet for \(quiet.shortly)", comment: "How long a running delegate has been silent.")
        case (nil, nil):
            return nil
        }
    }
}
