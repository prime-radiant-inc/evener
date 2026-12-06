import EvenerCore
import EvenerDesign
import SwiftUI

struct BrowseWorkspaceFilesButton: View {
    let workspace: FileWorkspace
    @Environment(AppModel.self) private var app

    var body: some View {
        Button { app.router.push(.files(workspace)) } label: {
            Label("Browse files", systemImage: "folder")
        }
        .accessibilityIdentifier("conversation.files")
    }
}

/// One directory on the visible conversation or inspector stack. Search is
/// session-wide, so matches include their containing path.
struct WorkspaceFilesView: View {
    let scope: SessionScope
    let workspace: FileWorkspace
    let directory: String

    @Environment(AppModel.self) private var app
    @SceneStorage("files.showHidden") private var showHidden = false
    @State private var query = ""
    @State private var limit = 100
    @State private var result: (term: String, instance: String?, showHidden: Bool, page: WorkspaceFilePage)?
    @State private var problem: String?
    @State private var loading = false
    @State private var readID: UUID?

    private struct Request: Equatable {
        let workspace: FileWorkspace?
        let instance: String?
        let reach: HubReach?
        let generation: Int?
        let term: String
        let limit: Int
        let showHidden: Bool
    }

    private var request: Request {
        let term = query.trimmingCharacters(in: .whitespacesAndNewlines)
        return Request(workspace: FileWorkspace(scope.thread.model), instance: scope.thread.model?.instanceId,
                       reach: app.hub?.reach, generation: app.hub?.session.generation,
                       term: term, limit: limit, showHidden: term.isEmpty && showHidden)
    }

    var body: some View {
        let demand = request
        let page = result.flatMap {
            $0.term == demand.term && $0.instance == demand.instance && $0.showHidden == demand.showHidden
                && demand.workspace == workspace ? $0.page : nil
        }
        PaperList(.flat) {
            if let page {
                ForEach(page.entries, id: \.id) { entry in
                    entryRow(entry, searching: !demand.term.isEmpty)
                }
                if page.hasMore && demand.term.isEmpty {
                    Button {
                        limit += 100
                    } label: {
                        Label("Show more", systemImage: "ellipsis")
                    }
                    .disabled(loading)
                    .accessibilityIdentifier("files.more")
                }
                if page.searchLimited && !demand.term.isEmpty {
                    Text("Refine your search to see more matches.")
                        .textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                }
            }
            if problem != nil && page?.entries.isEmpty == false {
                Button {
                    Task { await load(demand, debounce: false) }
                } label: {
                    Label("Couldn’t refresh files. Try again", systemImage: "arrow.clockwise")
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("files.list")
        .overlay {
            if page?.entries.isEmpty != false && page?.hasMore != true {
                if demand.workspace != nil && demand.workspace != workspace {
                    ContentUnavailableView("Workspace changed", systemImage: "folder",
                                           description: Text("Open files again from the current conversation."))
                } else if demand.reach == .unreachable || demand.reach == .credentialRefused
                            || demand.reach == .appNeedsUpdate || demand.reach == .hubNeedsUpdate
                            || (demand.workspace == nil && scope.thread.readFailure != nil) {
                    ContentUnavailableView("Files unavailable", systemImage: "externaldrive.badge.exclamationmark",
                                           description: Text("Files are read from the session’s host."))
                } else if let problem {
                    ContentUnavailableView {
                        Label("Couldn’t read files", systemImage: "folder")
                    } description: {
                        Text(verbatim: problem)
                    } actions: {
                        Button("Try again") { Task { await load(demand, debounce: false) } }
                    }
                } else if page != nil && !loading {
                    if demand.term.isEmpty {
                        ContentUnavailableView("Empty folder", systemImage: "folder")
                    } else {
                        ContentUnavailableView.search(text: demand.term)
                    }
                } else {
                    ProgressView().accessibilityLabel("Reading files")
                }
            }
        }
        .searchable(text: $query, placement: .navigationBarDrawer(displayMode: .always),
                    prompt: Text("Search workspace"))
        .navigationTitle(directory.isEmpty ? Text("Files") : Text(verbatim: (directory as NSString).lastPathComponent))
        .navigationSubtitle(Text(verbatim: demand.term.isEmpty && !directory.isEmpty
            ? (workspace.cwd as NSString).appendingPathComponent(directory) : workspace.cwd))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            if demand.term.isEmpty {
                ToolbarItem(placement: .primaryAction) {
                    Toggle(isOn: $showHidden) {
                        Label("Show hidden files", systemImage: showHidden ? "eye.fill" : "eye")
                    }
                    .toggleStyle(.button)
                    .accessibilityIdentifier("files.showHidden")
                }
            }
        }
        .task(id: demand) { await load(demand, debounce: true) }
        .refreshable { await load(demand, debounce: false) }
    }

    private func entryRow(_ entry: WorkspaceFileEntry, searching: Bool) -> some View {
        let parent = (entry.relativePath as NSString).deletingLastPathComponent
        return Button {
            if entry.isDirectory {
                app.router.push(.files(workspace, directory: entry.relativePath))
            } else if let file = entry.file {
                app.router.push(.document(file))
            }
        } label: {
            HStack(spacing: 8) {
                DirectoryEntryLabel(name: entry.name, isDirectory: entry.isDirectory,
                                    parentPath: searching && !parent.isEmpty ? parent : nil)
                Image(systemName: "chevron.forward")
                    .font(.footnote.weight(.semibold)).foregroundStyle(Theme.inkTertiary)
                    .accessibilityHidden(true)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityValue(entry.isDirectory ? Text("Folder") : Text("File"))
        .accessibilityIdentifier(searching ? "files.result." + entry.relativePath :
            (entry.isDirectory ? "files.folder." : "files.file.") + entry.name)
    }

    private func load(_ demand: Request, debounce: Bool) async {
        let id = UUID()
        readID = id
        problem = nil
        guard demand.workspace == workspace else { result = nil; loading = false; return }
        guard demand.reach == .connected else { loading = false; return }
        loading = true
        defer { if readID == id { loading = false } }
        do {
            if debounce && !demand.term.isEmpty { try await Task.sleep(for: .milliseconds(180)) }
            let page = try await scope.workspaceFiles(in: directory, matching: demand.term, limit: demand.limit,
                                                      showHidden: demand.showHidden)
            try Task.checkCancellation()
            guard readID == id, request == demand else { return }
            result = (demand.term, demand.instance, demand.showHidden, page)
        } catch {
            if !Task.isCancelled, readID == id, request == demand {
                problem = (error as? WorkspaceFileError)?.errorDescription
                    ?? String(localized: "The session’s host couldn’t return these files.")
            }
        }
    }
}

/// Shared by the working directory reader and host path pickers. A search result
/// can name its parent when two filenames would otherwise look identical.
struct DirectoryEntryLabel: View {
    let name: String
    let isDirectory: Bool
    var parentPath: String?

    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: isDirectory ? "folder" : "doc")
                .foregroundStyle(isDirectory ? Theme.accentInk : Theme.inkSecondary)
                .frame(width: 24)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: name)
                    .textStyle(.message)
                    .foregroundStyle(Theme.ink)
                    .lineLimit(2)
                    .truncationMode(.middle)
                if let parentPath {
                    Text(verbatim: parentPath)
                        .textStyle(.code).foregroundStyle(Theme.inkSecondary)
                        .lineLimit(1).truncationMode(.middle)
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .contentShape(Rectangle())
    }
}
