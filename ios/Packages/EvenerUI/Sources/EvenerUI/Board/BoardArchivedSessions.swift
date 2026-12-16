import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct BoardArchivedSessions: View {
    let hub: HubScope
    let project: NavigationProjectSummary
    let host: String?
    let projectRows: [BoardRow]
    let showHosts: Bool

    @Environment(AppModel.self) private var app
    @State private var archive: ArchivedSessionList
    @State private var restoreError: String?
    @State private var collapsedBuckets: Set<ArchiveRecency> = []

    init(
        hub: HubScope, project: NavigationProjectSummary, catalog: NavigationCatalog, host: String?,
        projectRows: [BoardRow] = [], showHosts: Bool = false
    ) {
        self.hub = hub
        self.project = project
        self.host = host
        self.projectRows = projectRows
        self.showHosts = showHosts
        _archive = State(
            initialValue: ArchivedSessionList(
                organization: hub.organization, project: hub.board.wireProjectKey(project.key), catalog: catalog))
    }

    private var projectRefs: Set<String> {
        Set(projectRows.filter { host == nil || $0.hostId == host }.map(\.ref))
    }

    var body: some View {
        let rows = ArchivedSessionRows.combined(
            projectRows: projectRows, archivedRows: archive.rows, host: host,
            orderedByActivity: archive.orderedByActivity)
        TimelineView(.everyMinute) { timeline in
            let groups = Dictionary(grouping: rows) {
                ArchiveRecency(date: $0.updatedAt ?? $0.createdAt, now: timeline.date)
            }
            LazyVStack(alignment: .leading, spacing: 0) {
                if archive.pages > 0, !archive.orderedByActivity, !rows.isEmpty || !archive.cursor.isEmpty {
                    Text("This hub pages archived sessions by creation date.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                        .padding(.leading, Metrics.rowTextInset + BoardMetrics.nestedIndent)
                }
                ForEach(ArchiveRecency.ordered(groups.keys), id: \.self) { bucket in
                    if let bucketRows = groups[bucket] {
                        let collapsed = collapsedBuckets.contains(bucket)
                        Button {
                            if collapsed {
                                collapsedBuckets.remove(bucket)
                            } else {
                                collapsedBuckets.insert(bucket)
                            }
                        } label: {
                            HStack(spacing: 4) {
                                Image(systemName: collapsed ? "chevron.right" : "chevron.down")
                                    .font(.caption2)
                                bucket.title.textStyle(.caption)
                            }
                            .foregroundStyle(Theme.inkSecondary)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityAddTraits(.isHeader)
                        .accessibilityIdentifier("board.archive.bucket")
                        .accessibilityValue(collapsed ? "Collapsed" : "Expanded")
                        .padding(.leading, Metrics.rowTextInset + BoardMetrics.nestedIndent)
                        .padding(.top, 8)
                        if !collapsed {
                            if showHosts {
                                let byHost = Dictionary(grouping: bucketRows, by: \.hostId)
                                ForEach(byHost.keys.sorted(), id: \.self) { id in
                                    BoardHostLabel(id: id, hub: hub)
                                    let hostRows = byHost[id] ?? []
                                    let lastRef = hostRows.last?.ref
                                    ForEach(hostRows) { row in
                                        archivedRow(row, isLast: row.ref == lastRef)
                                    }
                                }
                            } else {
                                let lastRef = bucketRows.last?.ref
                                ForEach(bucketRows) { row in
                                    archivedRow(row, isLast: row.ref == lastRef)
                                }
                            }
                        }
                    }
                }
                VStack(alignment: .leading, spacing: 0) {
                    if !archive.cursor.isEmpty {
                        Button("Load more sessions") { Task { await archive.read(more: true) } }
                            .disabled(archive.busy)
                            .accessibilityIdentifier("board.archive.more")
                            .frame(minHeight: Metrics.minimumTarget)
                    }
                    if archive.busy { ProgressView() }
                    if let error = restoreError ?? archive.error {
                        Text(verbatim: error).foregroundStyle(Theme.inkSecondary)
                    }
                    if archive.error != nil, archive.cursor.isEmpty {
                        Button("Retry") { Task { await archive.read(more: false) } }
                            .frame(minHeight: Metrics.minimumTarget)
                    }
                    if !archive.busy, archive.pages > 0, rows.isEmpty, archive.cursor.isEmpty {
                        Text("No archived sessions").foregroundStyle(Theme.inkSecondary)
                    }
                }
                .textStyle(.supporting)
                .padding(.leading, Metrics.rowTextInset + BoardMetrics.nestedIndent)
            }
        }
        .task(id: hub.session.generation) {
            // The archive's revision check catches changes made elsewhere.
            while !Task.isCancelled {
                if !archive.busy { await archive.read(more: false) }
                do { try await Task.sleep(for: .seconds(30)) } catch { return }
            }
        }
    }

    @ViewBuilder private func archivedRow(_ row: BoardRow, isLast: Bool) -> some View {
        if projectRefs.contains(row.ref) {
            BoardSessionRow(
                hub: hub, row: row, isSelected: row.ref == app.router.selectedSession,
                isNested: true, isLast: isLast)
        } else {
            Button {
                app.router.open(row.ref)
            } label: {
                BoardSessionRowLabel(row: row, isNested: true)
            }
            .buttonStyle(BoardRowButtonStyle(isSelected: false))
            .contextMenu { restoreButton(row) }
            .accessibilityIdentifier("board.archive.row.\(row.ref)")
        }
    }

    @ViewBuilder private func restoreButton(_ row: BoardRow) -> some View {
        if hub.board.canArchive(row), !project.isArchived {
            Button("Restore session", systemImage: "tray.and.arrow.up") {
                Task {
                    let observation = hub.board.observe()
                    defer { observation.end() }
                    let outcome = await hub.board.unarchive(row)
                    switch outcome {
                    case .confirmed:
                        restoreError = nil
                        await archive.read(more: false)
                    case .notTaken: restoreError = String(localized: "The hub couldn't restore this session.")
                    case .unconfirmed: restoreError = String(localized: "Waiting for the hub to confirm the restore.")
                    }
                }
            }
            .disabled(hub.board.isArchiving(row))
        }
    }
}

private extension ArchiveRecency {
    var title: Text {
        switch self {
        case .today: Text("Today")
        case .yesterday: Text("Yesterday")
        case .thisWeek: Text("This week")
        case .thisMonth: Text("This month")
        case .lastMonth: Text("Last month")
        case .older: Text("Older")
        case .undated: Text("Date unknown")
        }
    }
}
