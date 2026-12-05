import EvenerCore
import EvenerDesign
import SwiftUI

/// A path selected here belongs to the host whose settings are being edited.
struct HostPathPicker: View {
    let settings: HostSettings
    let directoriesOnly: Bool
    let choose: (String) -> Void
    @State private var directory: String
    @State private var query = ""
    @State private var limit = 100
    @State private var page: HostDirectoryPage?
    @State private var problem: String?
    @State private var retry = 0

    init(settings: HostSettings, directory: String, directoriesOnly: Bool, choose: @escaping (String) -> Void) {
        self.settings = settings
        self.directoriesOnly = directoriesOnly
        self.choose = choose
        _directory = State(initialValue: directory)
    }

    private struct Request: Equatable {
        let directory: String
        let query: String
        let limit: Int
        let generation: Int
        let connected: Bool
        let retry: Int
    }

    var body: some View {
        let request = Request(directory: directory, query: query, limit: limit, generation: settings.session.generation,
                              connected: settings.session.isConnectionReady, retry: retry)
        PaperList {
            if let folder = page?.directory {
                Section {
                    if folder != "/" {
                        Button { open(FolderPaths.parent(of: folder)) } label: {
                            Label("Enclosing folder", systemImage: "arrow.up")
                        }
                        .accessibilityIdentifier("hostPath.parent")
                    }
                    if directoriesOnly {
                        Button { choose(folder) } label: {
                            Label("Use this folder", systemImage: "checkmark")
                        }
                        .accessibilityIdentifier("hostPath.useFolder")
                    }
                } header: { Text(verbatim: folder).textCase(nil) }
            }
            if let page {
                ForEach(page.entries) { entry in
                    Button {
                        if entry.isDirectory { open(entry.path) } else { choose(entry.path) }
                    } label: { DirectoryEntryLabel(name: entry.name, isDirectory: entry.isDirectory) }
                    .accessibilityIdentifier("hostPath.entry." + entry.name)
                }
                if page.hasMore {
                    Button("Show more") { limit += 100 }
                } else if page.entries.isEmpty {
                    Text(query.isEmpty ? "No entries to show" : "No matching entries")
                        .foregroundStyle(Theme.inkSecondary)
                }
            } else if let problem {
                Text(verbatim: problem)
                Button("Try again", systemImage: "arrow.clockwise") { retry += 1 }
                if !directory.isEmpty {
                    Button("Open home folder", systemImage: "house") { open("") }
                }
            } else if request.connected {
                ProgressView()
            } else {
                Label("Waiting for the hub", systemImage: "wifi.slash")
            }
        }
        .navigationTitle(directoriesOnly ? "Choose folder" : "Choose file")
        .navigationBarTitleDisplayMode(.inline)
        .searchable(text: $query, prompt: "Filter this folder")
        .task(id: request) {
            problem = nil
            guard request.connected else { page = nil; return }
            do {
                if !request.query.isEmpty { try await Task.sleep(for: .milliseconds(150)) }
                let listing = try await settings.directoryEntries(in: request.directory, matching: request.query,
                    limit: request.limit, includeFiles: !directoriesOnly)
                try Task.checkCancellation()
                page = listing
            } catch {
                guard !Task.isCancelled else { return }
                page = nil
                problem = error.localizedDescription
            }
        }
        .onChange(of: query) { limit = 100; page = nil }
    }

    private func open(_ folder: String) {
        page = nil
        directory = folder
        query = ""
        limit = 100
    }
}
