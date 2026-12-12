import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

enum BoardManagementTarget: Identifiable {
    case project(NavigationProjectSummary)
    case pins(NavigationPinSectionDescriptor)

    var id: String {
        switch self {
        case .project(let project): "project/\(project.key)"
        case .pins(let section): "pins/\(section.id)"
        }
    }
}

struct BoardManagementSheet: View {
    let hub: HubScope
    let target: BoardManagementTarget
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var busy = false
    @State private var error: String?
    @State private var confirmation: Confirmation?

    private enum Confirmation {
        case deleteProject, deleteSection, archiveProject

        var title: LocalizedStringKey {
            switch self {
            case .deleteProject: "Delete project permanently"
            case .deleteSection: "Delete pin section"
            case .archiveProject: "Archive project"
            }
        }

        var message: LocalizedStringKey {
            switch self {
            case .deleteProject: "The hub will remove eligible session histories for this project. Your working directory stays on disk."
            case .deleteSection: "The sessions in this section will be unpinned."
            case .archiveProject: "This project and its sessions will move to Archived projects."
            }
        }
    }

    var body: some View {
        NavigationStack {
            form
        }
        .task(id: target.id) {
            if case .pins(let section) = target { name = section.name }
        }
    }

    private var form: some View {
        PaperForm {
            switch target {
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

    private var title: Text {
        switch target {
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
