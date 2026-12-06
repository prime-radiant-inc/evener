import AppWire
import EvenerCore
import EvenerDesign
import SwiftUI

/// The project: a path field that completes the host's folders and offers to
/// make one that is not there, and under it the host's recent projects.
///
/// The field is read as a folder and a fragment of the name of one of its
/// subfolders: `/Users/me/src/ha` lists `/Users/me/src` and shows the
/// subfolders whose names start with `ha`. A path with no slash is a
/// fragment in the host's home folder.
struct ProjectPicker: View {
    let launch: LaunchStore

    @Environment(\.dismiss) private var dismiss
    @State private var typed = ""
    @State private var creating = false
    @State private var createFailure: String?
    @FocusState private var fieldFocused: Bool

    var body: some View {
        let path = TypedPath(typed)
        PaperList {
            Section {
                TextField(
                    text: $typed,
                    prompt: Text(verbatim: "~/src/project")
                ) {
                    Text("Folder path", comment: "Accessibility label of the field for typing a project's path.")
                }
                .font(.system(.body, design: .monospaced))
                .foregroundStyle(Theme.ink)
                .keyboardType(.URL)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .submitLabel(.done)
                .focused($fieldFocused)
                .frame(minHeight: Metrics.minimumTarget)
                .onSubmit { if let target = path.existing(in: listing(for: path)) { use(target) } }
                .onChange(of: typed) { createFailure = nil }
                .accessibilityIdentifier("newSession.project.path")
                if !typed.isEmpty {
                    PathActions(
                        path: path,
                        listing: listing(for: path),
                        creating: creating,
                        createFailure: createFailure,
                        use: use,
                        create: create,
                        descend: { typed = FolderPaths.childrenPrefix($0) }
                    )
                }
            } header: {
                Text("Path", comment: "Header of the field for typing a project's path.")
            }
            if typed.isEmpty {
                RecentProjects(launch: launch, use: use)
            }
        }
        .navigationTitle(Text("Project", comment: "Title of the New session project picker."))
        .toolbarTitleDisplayMode(.inline)
        // Only a new folder asks the host again; typing within a name filters
        // what is already listed.
        .task(id: typed.isEmpty ? nil : path.folder) {
            guard !typed.isEmpty else { return }
            await launch.browseFolder(path.folder)
        }
    }

    /// The store's listing when it is of the folder the field names.
    private func listing(for path: TypedPath) -> FolderListing? {
        guard let listing = launch.folderListing, listing.dir == path.folder else { return nil }
        return listing
    }

    private func use(_ folder: String) {
        Task { await launch.setCwd(folder) }
        dismiss()
    }

    private func create(_ name: String) {
        creating = true
        createFailure = nil
        Task {
            defer { creating = false }
            do {
                let made = try await launch.createFolder(named: name)
                use(made)
            } catch {
                createFailure = (error as? WireCallError)?.message ?? ""
                // The reason shows under the field; the keyboard would cover it.
                fieldFocused = false
            }
        }
    }
}

/// The field's text as a folder to list and the start of a subfolder's name.
private struct TypedPath: Equatable {
    /// The folder to list: everything before the last slash, the root for
    /// `/name`, and the host's home folder (empty) when there is no slash.
    let folder: String
    /// What follows the last slash.
    let fragment: String

    init(_ text: String) {
        let text = text.trimmingCharacters(in: .whitespaces)
        if let slash = text.lastIndex(of: "/") {
            let before = String(text[..<slash])
            folder = before.isEmpty ? "/" : before
            fragment = String(text[text.index(after: slash)...])
        } else {
            folder = ""
            fragment = text
        }
    }

    /// The listed subfolders whose names start with the fragment.
    func matches(in listing: FolderListing?) -> [String] {
        guard let folders = listing?.folders else { return [] }
        let start = fragment.lowercased()
        return folders.filter { FolderPaths.basename($0).lowercased().hasPrefix(start) }
    }

    /// The folder the field names, when the host has listed it: the folder
    /// itself for a path ending in a slash, else the subfolder named exactly
    /// by the fragment.
    func existing(in listing: FolderListing?) -> String? {
        if fragment.isEmpty { return folder.isEmpty || listing?.failed == true ? nil : folder }
        return listing?.folders?.first { FolderPaths.basename($0) == fragment }
    }

    /// The name to make in `folder`, when the host listed it and has no
    /// subfolder of that name.
    func newFolderName(in listing: FolderListing?) -> String? {
        guard let listing, listing.folders != nil, !fragment.isEmpty, existing(in: listing) == nil,
              FolderPaths.folderNameProblem(fragment) == nil
        else { return nil }
        return fragment
    }
}

/// What the typed path offers: use it, make it, or one of the folders that
/// complete it.
private struct PathActions: View {
    let path: TypedPath
    let listing: FolderListing?
    let creating: Bool
    let createFailure: String?
    let use: (String) -> Void
    let create: (String) -> Void
    let descend: (String) -> Void

    var body: some View {
        if let existing = path.existing(in: listing) {
            ActionRow(symbol: "checkmark.circle", identifier: "newSession.project.use") {
                use(existing)
            } label: {
                Text("Use \(FolderPaths.projectName(existing))",
                     comment: "Chooses the typed folder as the project. The placeholder is the folder's name.")
            }
        } else if let name = path.newFolderName(in: listing) {
            ActionRow(symbol: "folder.badge.plus", identifier: "newSession.project.create") {
                create(name)
            } label: {
                Text("Create \(name) and use it",
                     comment: "Makes the typed folder on the host and chooses it as the project. The placeholder is the new folder's name.")
            }
            .disabled(creating)
        }
        if let createFailure {
            Group {
                if createFailure.isEmpty {
                    Text("Couldn't create the folder.", comment: "Shown when making a new project folder failed with no reason.")
                } else {
                    Text("Couldn't create the folder: \(createFailure)",
                         comment: "Shown when making a new project folder failed. The placeholder is the hub's reason.")
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.ink)
            .accessibilityIdentifier("newSession.project.createFailure")
        } else if listing?.failed == true {
            Text("Couldn't list this folder on the host.", comment: "Shown when the host could not list the typed folder.")
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        }
        ForEach(path.matches(in: listing), id: \.self) { folder in
            Button {
                descend(folder)
            } label: {
                HStack(spacing: 12) {
                    // A label, so the names line up with the action above.
                    Label {
                        Text(verbatim: FolderPaths.basename(folder))
                            .font(.system(.body, design: .monospaced))
                            .foregroundStyle(Theme.ink)
                    } icon: {
                        Image(systemName: "folder")
                            .foregroundStyle(Theme.inkSecondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    Image(systemName: "chevron.forward")
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityHint(Text("Lists the folders inside it.", comment: "Accessibility hint of a suggested folder in the project picker."))
            .accessibilityIdentifier("newSession.project.suggestion")
        }
    }
}

/// A row that acts on the typed path.
private struct ActionRow<Title: View>: View {
    let symbol: String
    let identifier: String
    let action: () -> Void
    @ViewBuilder let label: Title

    var body: some View {
        Button(action: action) {
            Label {
                label
                    .textStyle(.control)
                    .foregroundStyle(Theme.ink)
            } icon: {
                Image(systemName: symbol)
                    .foregroundStyle(Theme.ink)
            }
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier(identifier)
    }
}

/// The host's recent projects, newest first, each by its folder's name over
/// its path.
private struct RecentProjects: View {
    let launch: LaunchStore
    let use: (String) -> Void

    var body: some View {
        let chosen = launch.cwd.trimmingCharacters(in: .whitespacesAndNewlines)
        Section {
            ForEach(launch.projects, id: \.self) { project in
                ChoiceRow(
                    title: Text(verbatim: FolderPaths.projectName(project)),
                    detail: Text(verbatim: project),
                    monospacedDetail: true,
                    isChosen: project == chosen,
                    returnsToForm: false,
                    choose: { use(project) }
                )
                .accessibilityIdentifier("newSession.project.recent")
            }
        } header: {
            if !launch.projects.isEmpty {
                Text("Recent", comment: "Header of the recent projects in the New session project picker.")
            }
        } footer: {
            if launch.projectsFailed {
                Text("Couldn't read this host's recent projects. Type a path above.",
                     comment: "Shown when the host's recent projects could not be read.")
            }
        }
    }
}
