import AppWireTypes
import Foundation

public enum WorkspaceFileError: LocalizedError, Equatable {
    case invalidPath, directoryUnavailable

    public var errorDescription: String? {
        switch self {
        case .invalidPath: String(localized: "Choose a folder inside this workspace.")
        case .directoryUnavailable: String(localized: "The folder is no longer available on its host.")
        }
    }
}

public struct HostDirectoryEntry: Identifiable, Hashable, Sendable {
    public let path: String
    public let name: String
    public let isDirectory: Bool
    public var id: String { path }
}

public struct HostDirectoryPage: Sendable {
    public let directory: String
    public let entries: [HostDirectoryEntry]
    public let hasMore: Bool
}

extension HostSettings {
    /// Lists immediate children on this host. A larger limit rereads a longer
    /// prefix; the completion protocol has no continuation cursor.
    public func directoryEntries(in directory: String = "", matching prefix: String = "", limit: Int = 100,
                                 includeFiles: Bool = true, showHidden: Bool = false) async throws -> HostDirectoryPage {
        guard !prefix.contains("/"), !prefix.contains("\\"), prefix != "..",
              prefix.rangeOfCharacter(from: .controlCharacters) == nil else { throw WorkspaceFileError.invalidPath }
        let folder: String
        if directory.isEmpty {
            folder = try await validatedDirectory("~")
        } else {
            guard let absolute = absoluteDirectory(directory) else { throw WorkspaceFileError.invalidPath }
            folder = absolute
        }
        let base = folder == "/" ? "/" : folder + "/"
        let count = max(1, min(limit, Int.max - 1))
        func children(matching filter: String) async throws -> [HostDirectoryEntry] {
            let result = try await call(.evenerPathsComplete, PathsCompleteParams(
                prefix: base + filter, limit: count + 1, includeFiles: includeFiles))
            var seen: Set<String> = []
            return result.data.compactMap { raw in
                let path = raw.hasSuffix("/") ? String(raw.dropLast()) : raw
                guard path.hasPrefix(base) else { return nil }
                let name = String(path.dropFirst(base.count))
                guard !name.contains("/"), WorkingFile.normalize(name) == name, seen.insert(path).inserted else { return nil }
                return HostDirectoryEntry(path: path, name: name, isDirectory: !includeFiles || raw.hasSuffix("/"))
            }
        }
        let entries: [HostDirectoryEntry]
        if showHidden, prefix.isEmpty {
            async let visible = children(matching: "")
            async let dotted = children(matching: ".")
            // Go ranks leading dots ahead of fuzzy matches such as "readme.md".
            // Keep each name once, with a one-row lookahead in both halves.
            entries = try await dotted.filter { $0.name.hasPrefix(".") } + visible.filter { !$0.name.hasPrefix(".") }
        } else {
            entries = try await children(matching: prefix)
        }
        if entries.isEmpty, !directory.isEmpty {
            // Completion also answers an unreadable or vanished folder with [].
            _ = try await validatedDirectory(folder)
        }
        return HostDirectoryPage(directory: folder, entries: Array(entries.prefix(count)), hasMore: entries.count > count)
    }

    private func validatedDirectory(_ path: String) async throws -> String {
        let checked = try await call(.evenerPathValidate, PathValidateParams(path: path, kind: "dir"))
        guard checked.valid, let absolute = absoluteDirectory(checked.path) else { throw WorkspaceFileError.directoryUnavailable }
        return absolute
    }
}

private func absoluteDirectory(_ path: String) -> String? {
    guard path.hasPrefix("/"), !path.hasPrefix("//") else { return nil }
    return path == "/" ? path : WorkingFile.normalize(path.replacing(/\/+$/, with: ""))
}

public struct WorkspaceFileEntry: Identifiable, Hashable, Sendable {
    public let relativePath: String
    public let name: String
    public let file: WorkingFile?
    public var isDirectory: Bool { file == nil }
    public var id: String { relativePath }

    fileprivate init?(relativePath: String, directory: Bool, model: ThreadModel) {
        guard !relativePath.hasPrefix("/"), WorkingFile.normalize(relativePath) == relativePath,
              let target = WorkingFile(path: relativePath, model: model) else { return nil }
        self.relativePath = relativePath
        name = target.name
        file = directory ? nil : target
    }
}

public struct WorkspaceFilePage: Sendable {
    public let entries: [WorkspaceFileEntry]
    public let hasMore: Bool
    /// The ranked search hit its result limit or the host's walk budget.
    public let searchLimited: Bool
}

extension SessionScope {
    /// A folder is relative to the session's working directory. A nonempty
    /// search uses the session-scoped, recursively ranked index on its owner.
    public func workspaceFiles(in directory: String = "", matching query: String = "", limit: Int = 100,
                               showHidden: Bool = false) async throws -> WorkspaceFilePage {
        guard let model = thread.model, model.ref == ref, !model.imageSessionId.isEmpty,
              let root = absoluteDirectory(model.cwd) else { throw WorkspaceFileError.directoryUnavailable }
        guard directory.isEmpty || (!directory.hasPrefix("/") && WorkingFile.normalize(directory) == directory)
        else { throw WorkspaceFileError.invalidPath }
        let page: WorkspaceFilePage
        if query.isEmpty {
            let base = root == "/" ? "/" : root + "/"
            let folder = directory.isEmpty ? root : base + directory
            let listed = try await HostSettings(session: context.session, host: host)
                .directoryEntries(in: folder, limit: limit, showHidden: showHidden)
            let entries = listed.entries.compactMap {
                WorkspaceFileEntry(relativePath: String($0.path.dropFirst(base.count)), directory: $0.isDirectory, model: model)
            }
            page = WorkspaceFilePage(entries: entries, hasMore: listed.hasMore, searchLimited: false)
        } else {
            let count = min(max(1, limit), 50)
            let result = try await context.session.call(.evenerFilesSearch, FilesSearchParams(ref: ref, query: query, limit: count))
            var seen: Set<String> = []
            let entries = result.items.compactMap { match -> WorkspaceFileEntry? in
                guard ["file", "dir"].contains(match.kind), seen.insert(match.path).inserted else { return nil }
                return WorkspaceFileEntry(relativePath: match.path, directory: match.kind == "dir", model: model)
            }
            page = WorkspaceFilePage(entries: entries, hasMore: false, searchLimited: result.truncated || result.items.count >= count)
        }
        guard let current = thread.model, current.ref == model.ref, current.imageSessionId == model.imageSessionId,
              current.cwd == model.cwd else { throw WorkingFileError.sessionChanged }
        return page
    }
}
