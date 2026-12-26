import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Failed, running and completed shell jobs, newest first within each group.
struct OverviewJobs<SearchStatus: View>: View {
    let store: SessionActivityStore
    let query: SessionObjectQuery
    let open: (ShellJobRow) -> Void
    @ViewBuilder let searchStatus: (Bool) -> SearchStatus

    var body: some View {
        let rows = jobRows
        let jobs = query.isActive ? rows.filter(query.matches) : rows
        if !jobs.isEmpty || (!query.isActive && store.jobs.hasMore) {
            Section {
                ForEach(jobs) { job in
                    JobRow(row: job, open: open)
                        .overviewRow()
                }
                if !query.isActive && store.jobs.hasMore {
                    MoreActivity(title: "More jobs", loading: store.jobs.read.loading) {
                        await store.loadMore(.jobs)
                    }
                    .accessibilityIdentifier("overview.more.jobs")
                }
            }
            .overviewSection()
        }
        if query.isActive { searchStatus(!jobs.isEmpty) }
    }

    private var jobRows: [ShellJobRow] {
        guard let root = store.presentation.root else { return [] }
        return orderedActivitySections(flattenActivity(root)).flatMap(\.rows).compactMap { row in
            if case .job(let job) = row { return job }
            return nil
        }
    }
}

struct OverviewWatches: View {
    let scope: SessionScope

    var body: some View {
        let store = scope.activity
        let watches = store.watches.rows.map {
            WatchRow($0, jobs: store.jobs.rows, delegates: scope.delegates.delegates.rows)
        }
        Section {
            ForEach(watches, id: \.id) { watch in
                NavigationLink {
                    WatchDetail(scope: scope, receiverRef: watch.watch.receiverRef, id: watch.watch.watch.id)
                } label: {
                    WatchRowView(row: watch, goes: true)
                }
                .navigationLinkIndicatorVisibility(.hidden)
                .accessibilityIdentifier("overview.watch")
                .overviewRow()
            }
            if store.watches.hasMore {
                MoreActivity(title: "More watches", loading: store.watches.read.loading) {
                    await store.loadMore(.watches)
                }
                .accessibilityIdentifier("overview.more.watches")
            }
        }
        .overviewSection()
    }
}

/// One shell job: its mark, what it is, the command, and how it is going.
private struct JobRow: View {
    let row: ShellJobRow
    let open: (ShellJobRow) -> Void

    var body: some View {
        Button {
            open(row)
        } label: {
            MarkedRow {
                switch row.state {
                case .running: StatusMark(.working)
                case .failed: StatusMark(.failed)
                case .done: EmptyView()
                }
            } content: {
                OverviewRowLines(end: .push) {
                    // Semibold only while it runs.
                    Text(verbatim: row.title)
                        .textStyle(.rowTitle)
                        .fontWeight(row.state == .running ? .semibold : .regular)
                        .foregroundStyle(Theme.ink)
                        .lineLimit(3)
                } fact: {
                    if row.state == .running { JobAge(row: row) }
                } lines: {
                    if let command {
                        Text(verbatim: command)
                            .textStyle(.code)
                            .foregroundStyle(Theme.inkSecondary)
                            .lineLimit(3)
                    }
                    JobOutcome(row: row)
                }
            }
            .inspectorRowPadding()
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .combine)
        .accessibilityHint(Text("Opens its output.", comment: "Hint on a shell job row in the Overview."))
        .accessibilityIdentifier("overview.job")
    }

    /// The command, when the title is a description rather than the
    /// command's own first line.
    private var command: String? {
        let command = row.job.command.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !command.isEmpty, command != row.title else { return nil }
        return command
    }
}

/// How long a running job has run, for the end of its title line. Measured
/// again every second.
private struct JobAge: View {
    let row: ShellJobRow

    var body: some View {
        if let started = row.startedAt {
            TimelineView(.periodic(from: .now, by: overviewClockTick)) { context in
                Duration.seconds(max(0, context.date.timeIntervalSince(started))).shortly
            }
        }
    }
}

/// How a job ended: how a failed one failed, and that a finished one
/// finished. A running job's title line says how long it has run.
private struct JobOutcome: View {
    let row: ShellJobRow

    var body: some View {
        switch row.state {
        case .running:
            EmptyView()
        case .failed:
            Group {
                if let code = row.job.exitCode, code != 0 {
                    Text("Exited with code \(code)", comment: "A shell job ended with a nonzero exit code.")
                } else {
                    Text("Failed", comment: "A shell job failed.")
                }
            }
            .textStyle(.caption)
            .foregroundStyle(Signal.failed.ink)
        case .done:
            Text("Finished", comment: "A shell job ended without failing.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
        }
    }
}

/// One watch: what it watches and how often it has fired.
private struct WatchRowView: View {
    let row: WatchRow
    /// Whether the row opens the watch's details.
    var goes = false
    var showsOutputRule = true
    /// Whether a watch with a note names what it watches under it; not where
    /// a row right after it already does.
    var showsSubject = true
    /// Whether the note shows whole; a list row keeps it to three lines.
    /// The transcript clips a long note, so the detail is where it reads in full.
    var showsWholeNote = false

    var body: some View {
        MarkedRow {
            RowGlyph(symbol: row.armed ? "eye" : "eye.slash")
        } content: {
            OverviewRowLines(end: goes ? .push : .none) {
                // An armed watch is live, so only it is semibold.
                Group {
                    if let note = row.note {
                        Text(verbatim: note)
                            .lineLimit(showsWholeNote ? nil : 3)
                    } else {
                        subject
                            .lineLimit(3)
                    }
                }
                .textStyle(.rowTitle)
                .fontWeight(row.armed ? .semibold : .regular)
                .foregroundStyle(Theme.ink)
            } lines: {
                if row.note != nil, showsSubject {
                    subject
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(2)
                }
                if showsOutputRule, let match = row.outputMatch {
                    Text(verbatim: match)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(1)
                }
                status
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .inspectorRowPadding()
        .accessibilityElement(children: .combine)
    }

    /// What the watch watches, by the name a person knows it by.
    private var subject: Text {
        switch row.subject {
        case .job(let title), .agent(let title):
            Text(verbatim: title)
        case .thisSession:
            Text("This session", comment: "What a watch watches: the session it belongs to.")
        case .parentSession:
            Text("The session that started this one", comment: "What a watch watches: the parent session.")
        case .unlistedJobOrAgent:
            Text(verbatim: row.watch.watch.source.isEmpty ? row.watch.watch.target : row.watch.watch.source)
        case .unknown:
            Text("Watch", comment: "A watch whose hub gave no name, note or source.")
        }
    }

    private var status: Text {
        let fired = Text(
            "Fired ^[\(row.deliveries) time](inflect: true)", comment: "How many times a watch has delivered.")
        if row.armed {
            return row.deliveries > 0
                ? Text("Watching · \(fired)", comment: "An armed watch, then how often it fired.")
                : Text("Watching", comment: "A watch that is armed and has not fired.")
        }
        return row.deliveries > 0
            ? Text("Ended · \(fired)", comment: "A watch that ended, then how often it fired.")
            : Text("Ended", comment: "A watch that ended without firing.")
    }
}

struct WatchDetail: View {
    let scope: SessionScope
    let receiverRef: String
    let id: String
    var recorded: WatchToolResult? = nil
    /// The job a notification said the watch watches.
    var watchedJob: String? = nil
    /// The note a notification carried, shown while the hub has no record
    /// of the watch.
    var note: String? = nil

    var body: some View {
        let collection = scope.activity.watches
        let watch = collection.rows.first { $0.receiverRef == receiverRef && $0.watch.id == id }
        PaperList(.flat) {
            if collection.read.failure != nil || collection.read.unavailable || !collection.issues.isEmpty {
                Text("Watch updates unavailable").foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("overview.watch.unavailable")
            } else if watch == nil {
                if collection.complete {
                    Text("Watch no longer listed").foregroundStyle(Theme.inkSecondary)
                        .accessibilityIdentifier("overview.watch.removed")
                } else if collection.hasMore && !collection.read.loading {
                    Text("Watch is outside the loaded results").foregroundStyle(Theme.inkSecondary)
                } else {
                    ProgressView("Loading…")
                }
            }
            if let watch {
                WatchDetailRows(row: WatchRow(watch, jobs: scope.activity.jobs.rows, delegates: scope.delegates.delegates.rows),
                                scope: scope, watchedJob: watchedJob)
            } else {
                if let note {
                    Section {
                        Text(verbatim: note)
                            .textStyle(.rowTitle)
                            .foregroundStyle(Theme.inkSecondary)
                            .accessibilityIdentifier("overview.watch.note")
                    }
                    .overviewSection()
                }
                if let recorded {
                    Section("Recorded watch") {
                        WatchToolRows(result: recorded, scope: scope, showsDestinations: false)
                    }
                    .overviewSection()
                }
                if let watchedJob {
                    Section {
                        WatchedJobRow(scope: scope, id: watchedJob, sourceRef: "")
                    }
                    .overviewSection()
                }
            }
        }
        .navigationTitle(Text("Watch"))
        .toolbarTitleDisplayMode(.inline)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("overview.watch.detail")
        .modifier(InspectorDemand(scope: scope, section: .watches))
        .task { await scope.activity.revealWatch(id, receiverRef: receiverRef) }
    }
}

private struct WatchDetailRows: View {
    let row: WatchRow
    let scope: SessionScope
    /// The job a notification said the watch reported on.
    let watchedJob: String?

    var body: some View {
        Section {
            // The job row names the job it watches, so the summary does not.
            WatchRowView(row: row, showsOutputRule: false, showsSubject: !watchesAJob, showsWholeNote: true)
                .accessibilityIdentifier("overview.watch.summary")
                .overviewRow()
            if watchesAJob {
                WatchedJobRow(scope: scope, id: row.watch.watch.source, sourceRef: row.watch.sourceRef)
            } else if let watchedJob {
                // A watch on a session reports on that session's jobs; the
                // notification says which one.
                WatchedJobRow(scope: scope, id: watchedJob, sourceRef: "")
            }
            FactRow(label: "Notifies", value: recipient, identifier: "overview.watch.notifies", copyable: false)
            FactRow(label: "Created",
                    value: row.createdAt?.formatted(.dateTime.year().month().day().hour().minute()),
                    identifier: "overview.watch.created", copyable: false)
            FactRow(label: "Ended", value: row.watch.watch.endReason, identifier: "overview.watch.ended",
                    copyable: false)
        }
        .overviewSection()
        if let outputRule = row.outputMatch {
            Section {
                Text(verbatim: outputRule)
                    .textStyle(.code)
                    .foregroundStyle(Theme.ink)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(Space.m)
                    .background(Theme.inset, in: RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
                    .accessibilityIdentifier("overview.watch.outputRule")
                    .padding(.horizontal, Metrics.pageMargin)
                    .overviewRow(textInset: Metrics.pageMargin)
                    .listRowSeparator(.hidden)
            } header: {
                GroupLabel("Output rule")
            }
            .overviewSection()
        }
        if !row.watch.watch.cadence.isEmpty {
            Section {
                ForEach(Array(row.watch.watch.cadence.enumerated()), id: \.offset) { _, cadence in
                    VStack(alignment: .leading, spacing: 4) {
                        condition(cadence)
                        if !cadence.filter.isEmpty { Text(verbatim: cadence.filter).textStyle(.code) }
                        if row.armed, ["after", "every", "progress"].contains(cadence.kind),
                           let next = hubDate(cadence.derivedNextFireAt), next > Date.now {
                            Text("Next around \(next.formatted(date: .abbreviated, time: .shortened))")
                                .textStyle(.caption)
                        }
                    }
                }
            } header: {
                GroupLabel("Conditions")
            }
            .overviewSection()
        }
        if !row.deliveryTimes.isEmpty {
            Section {
                ForEach(Array(row.deliveryTimes.reversed().enumerated()), id: \.offset) { _, time in
                    Text(time, format: .dateTime.year().month().day().hour().minute().second())
                }
            } header: {
                if row.deliveries > row.deliveryTimes.count {
                    GroupLabel("Last \(row.deliveryTimes.count) of \(row.deliveries) deliveries")
                } else {
                    GroupLabel("Deliveries")
                }
            }
            .overviewSection()
        }
    }

    /// Whom the watch notifies. A watch lives in its receiver's collection,
    /// and this page reads the collection of the session it shows, so the
    /// receiver is that session. Should that ever not hold, the fact is left
    /// out: no row is right, and a raw reference or a wrong name is not.
    private var recipient: String? {
        guard row.watch.receiverRef == scope.ref else { return nil }
        return String(localized: "This session", comment: "Whom a watch notifies: the session on screen.")
    }

    /// Whether what the watch watches is a job, listed in the session or not.
    private var watchesAJob: Bool {
        if case .job = row.subject { return true }
        return row.watch.watch.source.hasPrefix("job_")
    }

    private func condition(_ cadence: EvenerWatchCadence) -> Text {
        watchCadenceText(cadence, events: row.watch.watch.events)
    }
}

func watchCadenceText(_ cadence: EvenerWatchCadence, events: [String] = []) -> Text {
    func safePeriod(_ seconds: Double) -> Text? {
        guard seconds.isFinite, seconds >= 0, seconds < Double(Int64.max) else { return nil }
        return Duration.seconds(seconds).shortly
    }
    switch cadence.kind {
    case "after":
        guard let period = safePeriod(cadence.seconds) else { return Text(verbatim: cadence.kind) }
        return Text("After \(period)")
    case "every", "progress":
        guard let period = safePeriod(cadence.seconds) else { return Text(verbatim: cadence.kind) }
        return Text("Every \(period)")
    case "output": return Text("On output")
    case "events":
        let eventList = events.joined(separator: ", ")
        let trigger = cadence.every > 1 ? Text("Every \(cadence.every) matching events") : Text("On matching events")
        return eventList.isEmpty ? trigger : Text("\(trigger) · \(eventList)")
    default: return Text(verbatim: cadence.kind)
    }
}

/// The row on a watch's details that goes to the log of the job it watches,
/// named as the session names the job, else by its id.
private struct WatchedJobRow: View {
    let scope: SessionScope
    let id: String
    /// The session the watch reads from, which holds the job's log when
    /// this session does not list the job.
    let sourceRef: String
    @Environment(AppModel.self) private var app

    var body: some View {
        let name: String =
            if case .job(let title) = scope.activity.watchSubject(id) { title } else { id }
        let identifier = DestinationKind.job.identifier("overview.watch")
        Group {
            if let go {
                // One button over the glyph, the words and the chevron, so a
                // tap anywhere on the row opens the log. The words inside are
                // the destination row's, drawn without a button of their own.
                Button(action: go) {
                    row(name: name, identifier: identifier, goes: true)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityElement(children: .combine)
                .accessibilityHint(Text("Opens the job log"))
                .accessibilityIdentifier(identifier)
            } else {
                row(name: name, identifier: identifier, goes: false)
            }
        }
        // A hairline starts at the text of the row under it: the facts that
        // follow this row start at the page margin.
        .overviewRow(textInset: Metrics.pageMargin)
    }

    private func row(name: String, identifier: String, goes: Bool) -> some View {
        MarkedRow {
            RowGlyph(symbol: OverviewSection.jobs.symbol)
        } content: {
            HStack(alignment: .firstTextBaseline, spacing: Space.s) {
                DestinationRow(kind: .job, name: name, identifier: identifier, go: nil)
                if goes { PushChevron() }
            }
        }
    }

    private var go: (() -> Void)? {
        if let owner = scope.activity.jobs.rows.first(where: { $0.jobId == id })?.ownerRef, !owner.isEmpty {
            return { app.router.push(.jobLog(ownerRef: owner, jobId: id)) }
        }
        if !sourceRef.isEmpty { return { app.router.push(.jobLog(ownerRef: sourceRef, jobId: id)) } }
        guard let link = SessionEntityLink(id), case .job = link else { return nil }
        return { Task { await app.router.open(link, from: scope) } }
    }
}
