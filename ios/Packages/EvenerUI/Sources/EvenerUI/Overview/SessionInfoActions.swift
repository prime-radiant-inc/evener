import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct SessionInfoActions: View {
    let scope: SessionScope
    let hub: HubScope
    let row: NavigationSessionSummary?
    let allowsArchive: Bool

    @Environment(AppModel.self) private var app
    @State private var archiveCandidate: BoardRow?
    @State private var confirmation: Confirmation?
    @State private var busy = false
    @State private var error: String?
    @State private var skipped: [DeletionSkip] = []

    private enum Confirmation: String, Identifiable {
        case shutdown, force, delete
        var id: Self { self }

        var title: LocalizedStringKey {
            switch self {
            case .shutdown: "Shut down session"
            case .force: "Force shut down session"
            case .delete: "Delete session permanently"
            }
        }

        func message(deletesChildren: Bool) -> LocalizedStringKey {
            switch self {
            case .shutdown: return "The agent will stop. Its conversation stays on the hub."
            case .force: return "Ends the local session daemon even if it is unresponsive. In-progress work can be lost."
            case .delete:
                if deletesChildren {
                    return "The hub will remove the session, its stored conversation, and every delegated child transcript."
                }
                return "The hub will remove the session and its stored conversation."
            }
        }
    }

    var body: some View {
        let commands: [SessionCommand] = [.aside, .compact, .clear].filter(scope.supports)
        let destructive = destructiveActions
        let archive = canCheckArchive ? archiveCandidate : nil
        if !commands.isEmpty || !destructive.isEmpty || archive != nil || canCheckArchive {
            Menu {
                ForEach(commands) { command in
                    Button(role: command == .clear ? .destructive : nil) {
                        app.router.inspectorPath.append(.sessionCommand(ref: scope.ref, command: command))
                    } label: {
                        Label(command.title, systemImage: command.icon)
                    }
                    .accessibilityIdentifier("overview.info.action.\(command.rawValue)")
                }
                if let archive {
                    Button("Archive", systemImage: "archivebox", action: archiveConversation)
                        .disabled(hub.board.isArchiving(archive))
                        .accessibilityIdentifier("overview.info.action.archive")
                }
                ForEach(destructive) { action in
                    Button(action.title, role: .destructive) { confirmation = action }
                        .accessibilityIdentifier("overview.info.action.\(action.rawValue)")
                }
            } label: {
                // The menu opens here, so the chevron follows the words.
                HStack(alignment: .firstTextBaseline, spacing: Space.xs) {
                    Text("Session actions").textStyle(.rowTitle).foregroundStyle(Theme.ink)
                    Image(systemName: "chevron.forward").textStyle(.mark).foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
                .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(busy || (commands.isEmpty && destructive.isEmpty && archive == nil))
            .accessibilityIdentifier("overview.info.actions")
            .confirmationDialog(confirmation?.title ?? "", isPresented: Binding(
                get: { confirmation != nil }, set: { if !$0 { confirmation = nil } }), titleVisibility: .visible,
                presenting: confirmation
            ) { action in
                Button(action.title, role: .destructive) { confirm(action) }
                    .accessibilityIdentifier("overview.info.confirm.\(action.rawValue)")
            } message: { Text($0.message(deletesChildren: row?.deletesChildren == true)) }
            .padding(.horizontal, Metrics.pageMargin)
            .overviewRow(textInset: Metrics.pageMargin)
            .listRowSeparator(.hidden, edges: .bottom)
            .task(id: canCheckArchive) { await archiveOffer() }
        }
        if !skipped.isEmpty {
            VStack(alignment: .leading, spacing: 4) {
                ForEach(skipped, id: \.self) { skip in
                    Text(verbatim: "\(skip.id): \(skip.reason)")
                        .accessibilityIdentifier("overview.info.skipped.\(skip.id)")
                        .accessibilityValue(skip.reason)
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("overview.info.skipped")
        }
        if let error {
            Text(verbatim: error).textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("overview.info.actionError")
        }
    }

    private var destructiveActions: [Confirmation] {
        guard let row else { return [] }
        var actions: [Confirmation] = []
        if row.live && !row.offline && row.state != "restartRequired" { actions.append(.shutdown) }
        if BoardOrganization.canForceShutdown(row) { actions.append(.force) }
        if BoardOrganization.canDelete(row) { actions.append(.delete) }
        return actions
    }

    /// Only the stopped conversation actually selected below this inspector may archive.
    private var canCheckArchive: Bool {
        guard allowsArchive, app.router.selectedSession == scope.ref, hub.reach == .connected,
              let status = scope.thread.model?.status.type else { return false }
        return status == ThreadStatusType.closed || status == ThreadStatusType.notLoaded
    }

    private func archiveOffer() async {
        archiveCandidate = nil
        guard canCheckArchive else { return }
        let candidate = await hub.board.stoppedSessionToArchive(scope.ref)
        if !Task.isCancelled, canCheckArchive { archiveCandidate = candidate }
    }

    private func archiveConversation() {
        Task {
            // Keep the Board's binding while rechecking and confirming the archive.
            let showing = hub.board.observe()
            defer { showing.end() }
            guard canCheckArchive, let row = await hub.board.stoppedSessionToArchive(scope.ref), canCheckArchive else { return }
            let outcome = await hub.board.archive(row)
            if outcome != .notTaken, app.router.selectedSession == row.ref { app.router.closeConversation() }
        }
    }

    private func confirm(_ action: Confirmation) {
        guard !busy else { return }
        busy = true
        error = nil
        skipped = []
        Task {
            defer { busy = false }
            do {
                switch action {
                case .shutdown: try await hub.shutdown(scope.ref)
                case .force: try await hub.forceShutdown(scope.ref)
                case .delete:
                    let result = try await hub.deleteSession(
                        scope.ref, includeChildren: row?.deletesChildren == true)
                    guard result.skipped.isEmpty else {
                        skipped = result.skipped
                        return
                    }
                    let deleted = result.deleted.isEmpty ? [scope.ref] : result.deleted
                    app.router.closeConversation(ifDeleted: deleted)
                }
                app.router.dismissSheet()
            } catch { self.error = error.localizedDescription }
        }
    }
}
