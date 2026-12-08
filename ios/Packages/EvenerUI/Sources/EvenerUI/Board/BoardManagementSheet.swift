import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

enum BoardManagementTarget: Identifiable {
    case session(String, NavigationSessionSummary?)
    case project(NavigationProjectSummary)
    case pins(NavigationPinSectionDescriptor)

    var id: String {
        switch self {
        case .session(let ref, _): "session/\(ref)"
        case .project(let project): "project/\(project.key)"
        case .pins(let section): "pins/\(section.id)"
        }
    }
}

struct BoardManagementSheet: View {
    let hub: HubScope
    let target: BoardManagementTarget
    /// Whether the conversation on screen presents this sheet rather than
    /// a Board row. Only the conversation's own settings offer Archive.
    var conversation = false

    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var location: NavigationSessionLocation?
    @State private var name = ""
    @State private var newSection = ""
    @State private var busy = false
    @State private var error: String?
    @State private var confirmation: Confirmation?

    private enum Confirmation {
        case shutdown, force, deleteSession, deleteProject, deleteSection, archiveProject

        var title: LocalizedStringKey {
            switch self {
            case .shutdown: "Shut down session"
            case .force: "Force shut down session"
            case .deleteSession: "Delete session permanently"
            case .deleteProject: "Delete project permanently"
            case .deleteSection: "Delete pin section"
            case .archiveProject: "Archive project"
            }
        }

        var message: LocalizedStringKey {
            switch self {
            case .shutdown: "The agent will stop. Its conversation stays on the hub."
            case .force: "Ends the local session daemon even if it is unresponsive. In-progress work can be lost."
            case .deleteSession: "The hub will remove the session and its stored conversation."
            case .deleteProject: "The hub will remove eligible session histories for this project. Your working directory stays on disk."
            case .deleteSection: "The sessions in this section will be unpinned."
            case .archiveProject: "This project and its sessions will move to Archived projects."
            }
        }
    }

    var body: some View {
        NavigationStack {
            if case .session(let ref, _) = target {
                SessionScopeReader(hub: hub, ref: ref) { scope in form(scope: scope) }
            } else {
                form(scope: nil)
            }
        }
        .task(id: target.id) { await loadLocation() }
    }

    private func form(scope: SessionScope?) -> some View {
        PaperForm {
            switch target {
            case .session(let ref, let fallback):
                if let scope {
                    SessionSettingsRows(scope: scope, hub: hub, conversation: conversation, close: { dismiss() })
                }
                if let row = location?.session ?? fallback { sessionActions(ref, row) }
                else if error == nil { ProgressView() }
            case .project(let project): projectActions(project)
            case .pins(let section):
                renameField(original: section.name) { try await hub.organization.renamePinSection(section.id, name: $0) }
                confirmButton(.deleteSection)
            }
            if let error {
                Section { Text(verbatim: error).foregroundStyle(Theme.inkSecondary).accessibilityIdentifier("manage.error") }
            }
        }
        .disabled(busy)
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                Button("Close", systemImage: "xmark") { dismiss() }.accessibilityIdentifier("manage.close")
            }
            if busy { ToolbarItem(placement: .confirmationAction) { ProgressView() } }
        }
        .confirmationDialog(confirmation?.title ?? "", isPresented: Binding(
            get: { confirmation != nil }, set: { if !$0 { confirmation = nil } }), titleVisibility: .visible,
            presenting: confirmation
        ) { action in
            Button(action.title, role: .destructive) { perform { try await confirm(action) } }
        } message: { Text($0.message) }
    }

    private func loadLocation() async {
        switch target {
        case .session(let ref, let fallback):
            name = fallback?.title ?? ""
            do {
                let fresh = try await hub.organization.location(ref)
                if name == (fallback?.title ?? "") { name = fresh.session?.title ?? name }
                location = fresh
            } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
        case .project: break
        case .pins(let section): name = section.name
        }
    }

    private var title: Text {
        switch target {
        case .session: Text("Session settings")
        case .project(let project): Text(verbatim: project.name)
        case .pins(let section): Text(verbatim: section.name)
        }
    }

    private func renameField(original: String, change: @escaping (String) async throws -> Void) -> some View {
        Section("Name") {
            TextField("Name", text: $name).accessibilityIdentifier("manage.name")
            let next = name.trimmingCharacters(in: .whitespacesAndNewlines)
            Button("Save name") { perform { try await change(next) } }
                .disabled(next.isEmpty || next == original)
                .accessibilityIdentifier("manage.rename")
        }
    }

    @ViewBuilder private func sessionActions(_ ref: String, _ row: NavigationSessionSummary) -> some View {
        if row.rename && !row.offline {
            renameField(original: row.title) { try await hub.organization.rename(ref, name: $0) }
        }
        if row.kind == "session" {
            Section("Pinned section") {
                if !hub.board.pinSections.isEmpty {
                    Menu {
                        ForEach(hub.board.pinSections) { item in
                            Button {
                                perform { try await hub.organization.setPin(ref: ref, section: item.id) }
                            } label: {
                                if location?.pinSectionId == item.id { Label(item.descriptor.name, systemImage: "checkmark") }
                                else { Text(verbatim: item.descriptor.name) }
                            }
                        }
                    } label: {
                        LabeledContent("Section") {
                            if let current = hub.board.pinSections.first(where: { $0.id == location?.pinSectionId }) {
                                Text(verbatim: current.descriptor.name)
                            } else { Text("Choose") }
                        }
                    }
                    if location?.pinSectionId.isEmpty == false {
                        Button("Unpin session") { perform { try await hub.organization.unpin(ref) } }
                    }
                }
                TextField("New section name", text: $newSection)
                    .accessibilityIdentifier("manage.newSection")
                Button("Pin to new section") {
                    perform { try await hub.organization.setPin(ref: ref, newSection: newSection.trimmingCharacters(in: .whitespacesAndNewlines)) }
                }
                .disabled(newSection.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier("manage.pin")
            }
        }
        Section {
            if row.live && !row.offline && row.state != "restartRequired" { confirmButton(.shutdown) }
            if BoardOrganization.canForceShutdown(row) { confirmButton(.force) }
            if BoardOrganization.canDelete(row) { confirmButton(.deleteSession) }
        }
    }

    @ViewBuilder private func projectActions(_ project: NavigationProjectSummary) -> some View {
        Section {
            Button {
                perform { try await hub.organization.setProject(project, favorite: !project.favorite) }
            } label: {
                if project.favorite { Label("Remove favorite", systemImage: "star.slash") }
                else { Label("Add to favorites", systemImage: "star") }
            }
            if project.isArchived {
                Button("Restore project", systemImage: "tray.and.arrow.up") {
                    perform { try await hub.organization.setProject(project, archived: false) }
                }
            } else { confirmButton(.archiveProject) }
        }
        if BoardOrganization.canDelete(project) { Section { confirmButton(.deleteProject) } }
    }

    private func confirmButton(_ action: Confirmation) -> some View {
        Button(action.title, role: .destructive) { confirmation = action }
    }

    private func confirm(_ action: Confirmation) async throws {
        switch (target, action) {
        case (.session(let ref, _), .shutdown): try await hub.shutdown(ref)
        case (.session(let ref, _), .force): try await hub.forceShutdown(ref)
        case (.session(let ref, _), .deleteSession): await removed(try await hub.organization.deleteSession(ref))
        case (.project(let project), .deleteProject):
            let result = try await hub.organization.deleteProject(project)
            await removed(result.deleted)
            if !result.skipped.isEmpty {
                error = String(localized: "Removed \(result.deleted.count) sessions. Kept \(result.skipped.count) in use.")
            }
        case (.project(let project), .archiveProject): try await hub.organization.setProject(project, archived: true)
        case (.pins(let section), .deleteSection): try await hub.organization.deletePinSection(section.id)
        default: break
        }
    }

    private func removed(_ ids: [String]) async {
        await hub.forgetDeletedSessions(ids)
        if let ref = app.router.selectedSession, ids.contains(where: { $0 == ref || "local:\($0)" == ref }) {
            app.router.closeConversation()
        }
    }

    private func perform(_ action: @escaping () async throws -> Void) {
        guard !busy else { return }
        busy = true
        error = nil
        Task {
            defer { busy = false }
            do {
                try await action()
                if error == nil { dismiss() }
            } catch { self.error = error.localizedDescription }
        }
    }
}
