import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct BoardArchivedSessions: View {
    let hub: HubScope
    let project: NavigationProjectSummary
    let host: String?

    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var archive: ArchivedSessionList
    @State private var restoreError: String?

    init(hub: HubScope, project: NavigationProjectSummary, catalog: NavigationCatalog, host: String?) {
        self.hub = hub
        self.project = project
        self.host = host
        _archive = State(initialValue: ArchivedSessionList(organization: hub.organization, project: project.key, catalog: catalog))
    }

    var body: some View {
        NavigationStack {
            PaperList {
                ForEach(archive.rows.filter { host == nil || $0.hostId == host }) { row in
                    Button {
                        dismiss()
                        app.router.open(row.ref)
                    } label: {
                        VStack(alignment: .leading, spacing: 4) {
                            row.titleText.textStyle(.rowTitle)
                            if let last = row.lastMessage { Text(verbatim: last).textStyle(.supporting).lineLimit(2).foregroundStyle(Theme.inkSecondary) }
                        }
                    }
                    .swipeActions { restoreButton(row) }
                    .contextMenu { restoreButton(row) }
                }
                if !archive.cursor.isEmpty {
                    Button("Load more sessions") { Task { await archive.read(more: true) } }
                        .disabled(archive.busy)
                }
                if archive.busy { ProgressView() }
                if let error = restoreError ?? archive.error { Text(verbatim: error).foregroundStyle(Theme.inkSecondary) }
                if !archive.busy, archive.pages > 0, archive.rows.isEmpty {
                    Text("No archived sessions").foregroundStyle(Theme.inkSecondary)
                }
            }
            .navigationTitle("Archived sessions")
            .navigationSubtitle(project.name)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Close", systemImage: "xmark") { dismiss() } } }
            .refreshable { await archive.read(more: false) }
            .task(id: hub.session.generation) {
                // The archive has no invalidation of its own. A revision check
                // also catches changes another device made while the sheet stays open.
                while !Task.isCancelled {
                    await archive.read(more: false)
                    do { try await Task.sleep(for: .seconds(30)) } catch { return }
                }
            }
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
                    case .confirmed: await archive.read(more: false)
                    case .notTaken: restoreError = String(localized: "The hub couldn't restore this session.")
                    case .unconfirmed: restoreError = String(localized: "Waiting for the hub to confirm the restore.")
                    }
                }
            }
            .disabled(hub.board.isArchiving(row))
        }
    }

}
