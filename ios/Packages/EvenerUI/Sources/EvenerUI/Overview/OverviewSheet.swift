import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// Session details and the conversations, logs, and evidence opened from them
/// share one stack so Back returns to the collection that opened the item.
struct OverviewSheet: View {
    let scope: SessionScope
    let hub: HubScope
    let boardRow: NavigationSessionSummary?
    @Environment(AppModel.self) private var app

    var body: some View {
        @Bindable var router = app.router
        NavigationStack(path: $router.inspectorPath) {
            OverviewPage(scope: scope, hub: hub, section: nil)
                .navigationDestination(for: InspectorPage.self) { page in
                    if let hub = app.hub {
                        switch page {
                        case let .task(ref, id):
                            SessionScopeReader(hub: hub, ref: ref) { owner in
                                TaskDetail(scope: owner, id: id)
                                    .sessionMarkdownLinks(scope: owner)
                            }
                        case let .watch(ref, id, recorded, watchedJob):
                            SessionScopeReader(hub: hub, ref: ref) { receiver in
                                WatchDetail(scope: receiver, receiverRef: ref, id: id, recorded: recorded,
                                            watchedJob: watchedJob)
                                    .sessionMarkdownLinks(scope: receiver)
                            }
                        case let .overview(ref, section, taskID):
                            if ref == scope.ref {
                                OverviewPage(scope: scope, hub: hub, section: section, taskID: taskID,
                                             allowsArchive: boardRow == nil, boardRow: boardRow)
                            } else {
                                SessionScopeReader(hub: hub, ref: ref) { child in
                                    OverviewPage(scope: child, hub: hub, section: section, taskID: taskID)
                                }
                            }
                        case let .conversation(push):
                            PushedView(hub: hub, push: push)
                        case let .sessionCommand(ref, command):
                            SessionScopeReader(hub: hub, ref: ref) { owner in
                                SessionCommandEditor(command: command, scope: owner,
                                                     close: command == .aside ? { router.dismissSheet() } : nil)
                            }
                        }
                    }
                }
        }
        .presentationDetents([.large])
        .presentationDragIndicator(.visible)
        .presentationBackground(Theme.paper)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("sheet.overview")
    }
}

/// A visible directory reads the subtree summary. Only a visible collection
/// keeps its rows live. Jobs and watches belong to this session; agents to its subtree.
struct InspectorDemand: ViewModifier {
    let scope: SessionScope
    let section: OverviewSection?
    @State private var observation: ActivityObservation?
    @State private var summaryObservation: ActivityObservation?

    func body(content: Content) -> some View {
        let tasks = section == .tasks ? scope.tasks : nil
        return content
            .task(id: tasks.map(ObjectIdentifier.init)) {
                guard !Task.isCancelled else { return }
                observation?.release()
                summaryObservation?.release()
                summaryObservation = section == .agents ? scope.delegates.observeSummary() : nil
                switch section {
                case nil: observation = scope.delegates.observeSummary()
                case .agents: observation = scope.delegates.observe(.delegates)
                case .jobs: observation = scope.activity.observe(.jobs)
                case .watches: observation = scope.activity.observe(.watches)
                case .tasks: observation = tasks?.observe()
                case .links, .notes, .info: observation = nil
                }
            }
            .onDisappear {
                observation?.release()
                observation = nil
                summaryObservation?.release()
                summaryObservation = nil
            }
    }
}

private struct OverviewPage: View {
    let scope: SessionScope
    let hub: HubScope
    let section: OverviewSection?
    var taskID: Int? = nil
    var allowsArchive = false
    var boardRow: NavigationSessionSummary? = nil
    @Environment(AppModel.self) private var app
    @State private var searchText = ""
    @State private var finishedScan: SessionActivityStore.SearchScanID?

    private var query: SessionObjectQuery { SessionObjectQuery(searchText) }

    var body: some View {
        page
            .modifier(InspectorDemand(scope: scope, section: section))
            .id(InspectorPage.overview(ref: scope.ref, section: section, taskID: taskID))
            .onChange(of: section) { searchText = "" }
            .onChange(of: scope.ref) { searchText = "" }
    }

    @ViewBuilder private var page: some View {
        if let section {
            category(section)
        } else {
            PaperList(.flat) {
                directoryGroup("Activity", sections: [.agents, .jobs, .watches, .tasks], workspace: FileWorkspace(scope.thread.model))
                directoryGroup("Session", sections: [.info, .links, .notes])
            }
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle("Session details")
            .navigationSubtitle(Text(verbatim: scope.title))
            .toolbarTitleDisplayMode(.inline)
            .toolbar { closeButton }
            .task { await scope.notes.retryKeptNote() }
        }
    }

    private func directoryGroup(
        _ title: LocalizedStringKey, sections: [OverviewSection], workspace: FileWorkspace? = nil
    ) -> some View {
        Section {
            ForEach(sections, id: \.self) { section in
                NavigationLink(value: InspectorPage.overview(ref: scope.ref, section: section)) {
                    directoryRow(Text(section.title), symbol: section.symbol, count: directoryCount(for: section))
                }
                .listRowInsets(EdgeInsets(top: 0, leading: Metrics.pageMargin, bottom: 0, trailing: Metrics.pageMargin))
                .listRowSeparatorTint(Theme.hairline)
                .accessibilityIdentifier("overview.directory.\(section.rawValue)")
            }
            if let workspace {
                NavigationLink(value: InspectorPage.conversation(.files(workspace))) {
                    directoryRow(Text("Files"), symbol: "folder")
                }
                .listRowInsets(EdgeInsets(top: 0, leading: Metrics.pageMargin, bottom: 0, trailing: Metrics.pageMargin))
                .listRowSeparatorTint(Theme.hairline)
                .accessibilityIdentifier("overview.directory.files")
            }
        } header: {
            Text(title)
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .textCase(nil)
                .accessibilityAddTraits(.isHeader)
        }
    }

    private func directoryRow(_ title: Text, symbol: String, count: Text? = nil) -> some View {
        HStack(spacing: 14) {
            Image(systemName: symbol)
                .font(.body)
                .frame(width: 24)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityHidden(true)
            title
                .font(.body.weight(.medium))
                .foregroundStyle(Theme.ink)
            Spacer(minLength: 6)
            if let count {
                count
                    .font(.subheadline.monospacedDigit())
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
        .frame(minHeight: Metrics.minimumTarget)
    }

    private func directoryCount(for section: OverviewSection) -> Text? {
        switch section {
        case .agents: return activityCount(scope.delegates.summary?.delegates)
        case .jobs: return activityCount(scope.activity.summary?.jobs)
        case .watches: return activityCount(scope.activity.summary?.watches, showsRunning: false)
        case .tasks: return scope.thread.model?.tasks.map { Text($0.total, format: .number) }
        case .links: return scope.thread.model.map { Text($0.sessionUrls.count, format: .number) }
        case .notes:
            guard let model = scope.thread.model else { return nil }
            let count = [scope.notes.text, model.agentNote].filter { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }.count
            return Text(count, format: .number)
        case .info: return nil
        }
    }

    private func activityCount(_ counts: SessionActivityCounts?, showsRunning: Bool = true) -> Text? {
        guard let counts, counts.known else { return nil }
        if showsRunning, counts.active > 0 {
            return Text("\(counts.active) of \(counts.total) running")
        }
        return Text(counts.total, format: .number)
    }

    @ViewBuilder private func category(_ section: OverviewSection) -> some View {
        switch section {
        case .agents:
            let scan = scope.delegates.searchScanID(for: scope.delegates.delegates, matching: query)
            categoryList(section)
                .searchable(text: $searchText, placement: .navigationBarDrawer(displayMode: .always), prompt: "Search agents")
                .task(id: scan) {
                    await searchPages(scope.delegates, kind: .delegates, scan: scan)
                }
        case .jobs:
            let scan = scope.activity.searchScanID(for: scope.activity.jobs, matching: query)
            categoryList(section)
                .searchable(text: $searchText, placement: .navigationBarDrawer(displayMode: .always), prompt: "Search jobs")
                .task(id: scan) {
                    await searchPages(scope.activity, kind: .jobs, scan: scan)
                }
        case .links:
            categoryList(section)
                .searchable(text: $searchText, placement: .navigationBarDrawer(displayMode: .always), prompt: "Search saved links")
        default:
            categoryList(section)
        }
    }

    private func categoryList(_ section: OverviewSection) -> some View {
        ScrollViewReader { reader in
            PaperList(.flat) { rows(for: section) }
                .task(id: visibleTaskID) {
                    guard let id = visibleTaskID else { return }
                    await Task.yield()
                    if !Task.isCancelled { reader.scrollTo(id, anchor: .center) }
                }
        }
        .scrollDismissesKeyboard(section == .info ? .immediately : .interactively)
            .navigationTitle(Text(section.title))
        .navigationSubtitle(Text(verbatim: section == .info ? "" : scope.title))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Menu {
                        OverviewSectionMenuItems(current: section, identifierPrefix: "overview.jump") { destination in
                            guard section != destination, let current = app.router.inspectorPath.indices.last else { return }
                            app.router.inspectorPath[current] = .overview(ref: scope.ref, section: destination)
                        }
                    } label: {
                        Label("Switch section", systemImage: "list.bullet")
                    }
                    .menuOrder(.fixed)
                    .accessibilityIdentifier("overview.sections")
                }
                closeButton
            }
    }

    private var visibleTaskID: Int? {
        guard let taskID,
              app.router.inspectorPath.last == .overview(ref: scope.ref, section: .tasks, taskID: taskID),
              scope.tasks?.tasks?.contains(where: { $0.id == taskID }) == true
        else { return nil }
        return taskID
    }

    @ToolbarContentBuilder private var closeButton: some ToolbarContent {
        ToolbarItem(placement: .topBarTrailing) {
            Button("Close", systemImage: "xmark") { app.router.dismissSheet() }
                .accessibilityIdentifier("sheet.overview.done")
        }
    }

    @ViewBuilder private func rows(for section: OverviewSection) -> some View {
        switch section {
        case .agents:
            if let id = app.router.unresolvedAgentID {
                Text("The hub couldn’t identify a transcript for \(id).")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("overview.agent.unavailable")
            }
            OverviewAgents(store: scope.delegates, query: query, canStop: scope.thread.model?.capabilities.stopSubagent == true) { ref in
                app.router.push(.delegate(ref: ref))
            } searchStatus: { hasMatches in
                searchStatus(scope.delegates.delegates, in: scope.delegates, hasMatches: hasMatches)
            }
            if !query.isActive { collectionStatus(scope.delegates.delegates, empty: "No agents") }
        case .jobs:
            OverviewJobs(store: scope.activity, query: query) { row in
                app.router.push(.jobLog(ownerRef: row.ownerRef, jobId: row.job.jobId))
            } searchStatus: { hasMatches in
                searchStatus(scope.activity.jobs, in: scope.activity, hasMatches: hasMatches)
            }
            if !query.isActive { collectionStatus(scope.activity.jobs, empty: "No jobs") }
        case .watches:
            OverviewWatches(scope: scope)
            collectionStatus(scope.activity.watches, empty: "No watches")
        case .tasks:
            if let store = scope.tasks {
                if store.failure != nil || store.unsupported {
                    message("Tasks unavailable").accessibilityIdentifier("overview.tasks.unavailable")
                } else if let tasks = store.tasks {
                    if tasks.isEmpty { message("No tasks") }
                } else { loading }
                if let tasks = store.tasks, !tasks.isEmpty { OverviewTasks(scope: scope, tasks: tasks, taskID: taskID) }
            } else { threadStatus }
        case .links:
            if let model = scope.thread.model {
                let query = query
                let links = query.isActive ? model.sessionUrls.filter(query.matches) : model.sessionUrls
                if links.isEmpty {
                    if query.isActive { message("No matching saved links").accessibilityIdentifier("overview.search.empty") }
                    else { message("No saved links") }
                } else {
                    OverviewLinks(notes: scope.notes, links: links, writable: model.canEditSharedNotes)
                        .sessionMarkdownLinks(scope: scope)
                }
            } else { threadStatus }
        case .notes:
            if let model = scope.thread.model {
                OverviewNotes(notes: scope.notes, agentNote: model.agentNote, writable: model.canEditSharedNotes)
                    .sessionMarkdownLinks(scope: scope)
                    .task { await scope.notes.retryKeptNote() }
            } else { threadStatus }
        case .info:
            OverviewInfo(scope: scope, hub: hub, allowsArchive: allowsArchive, boardRow: boardRow)
            if scope.thread.model == nil { threadStatus }
        }
    }

    private func searchPages(
        _ store: SessionActivityStore, kind: ActivityCollectionKind, scan: SessionActivityStore.SearchScanID?
    ) async {
        guard !Task.isCancelled else { return }
        finishedScan = nil
        guard let scan else { return }
        await store.loadRemaining(kind)
        if !Task.isCancelled { finishedScan = scan }
    }

    @ViewBuilder private func searchStatus<Row>(
        _ collection: ActivityCollection<Row>, in store: SessionActivityStore, hasMatches: Bool
    ) -> some View {
        let incomplete = collection.read.failure != nil || collection.read.unavailable || !collection.issues.isEmpty
        if !incomplete && collection.complete && !collection.read.pending {
            if !hasMatches {
                message("No matches").accessibilityIdentifier("overview.search.empty")
            }
        } else if !incomplete && (collection.read.loading || collection.context == nil
                    || (collection.hasMore && finishedScan != store.searchScanID(for: collection, matching: query))) {
            ProgressView("Searching…")
                .frame(maxWidth: .infinity)
                .listRowSeparator(.hidden)
                .accessibilityIdentifier("overview.search.loading")
        } else {
            message("Some search results may be missing")
                .accessibilityIdentifier("overview.search.incomplete")
        }
    }

    @ViewBuilder private func collectionStatus<Row>(_ collection: ActivityCollection<Row>, empty: LocalizedStringKey) -> some View {
        if collection.read.failure != nil || collection.read.unavailable || !collection.issues.isEmpty {
            if collection.rows.isEmpty { message("Activity unavailable") }
            else { message("Some activity is unavailable") }
        } else if collection.rows.isEmpty && !collection.hasMore {
            if collection.complete { message(empty) } else { loading }
        }
    }

    @ViewBuilder private var threadStatus: some View {
        if scope.thread.readFailure == nil {
            loading
        } else {
            message("Session details unavailable")
        }
    }

    private func message(_ title: LocalizedStringKey) -> some View {
        Text(title)
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .inspectorRowPadding()
            .listRowSeparator(.hidden)
    }

    private var loading: some View {
        ProgressView("Loading…")
            .frame(maxWidth: .infinity)
            .listRowSeparator(.hidden)
    }

}
