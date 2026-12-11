import Foundation

/// Path arithmetic for browsing a host's folders, on paths as the hub spells
/// them. Pure string work: the paths belong to another machine.
public enum FolderPaths {
    /// The last path component, ignoring trailing slashes.
    public static func basename(_ path: String) -> String {
        let trimmed = trimmingTrailingSlashes(path)
        guard let slash = trimmed.lastIndex(of: "/") else { return trimmed }
        return String(trimmed[trimmed.index(after: slash)...])
    }

    /// One level up, bottoming out at the filesystem root.
    public static func parent(of dir: String) -> String {
        let trimmed = trimmingTrailingSlashes(dir)
        guard let slash = trimmed.lastIndex(of: "/"), slash != trimmed.startIndex else { return "/" }
        return String(trimmed[..<slash])
    }

    /// The prefix that lists a directory's own children. An empty directory
    /// stays empty: the hub resolves that to the home directory.
    public static func childrenPrefix(_ dir: String) -> String {
        if dir.isEmpty { return "" }
        return dir.hasSuffix("/") ? dir : dir + "/"
    }

    /// A project's name: its folder, or the whole path when it has none.
    public static func projectName(_ cwd: String) -> String {
        let name = basename(cwd)
        return name.isEmpty ? cwd : name
    }

    /// Why `name` cannot name a new folder in the browser's folder, or nil
    /// when it can. A blank name would ask the hub for the folder itself,
    /// and a name with a slash for some other folder than a child.
    public static func folderNameProblem(_ name: String) -> FolderNameProblem? {
        let name = name.trimmingCharacters(in: .whitespacesAndNewlines)
        if name.isEmpty { return .blank }
        if name.contains("/") { return .containsSlash }
        return nil
    }

    static func trimmingTrailingSlashes(_ path: String) -> String {
        var trimmed = Substring(path)
        while trimmed.hasSuffix("/") { trimmed = trimmed.dropLast() }
        return String(trimmed)
    }
}

/// Why a name cannot name a new folder. `LaunchStore.createFolder(named:)`
/// throws it without asking the hub.
public enum FolderNameProblem: Error, Hashable, Sendable {
    /// Nothing but white space.
    case blank
    /// A slash, which would name a path rather than one folder.
    case containsSlash
}

/// One folder of a host as the browser shows it.
public struct FolderListing: Hashable, Sendable {
    /// The folder listed; empty is the host's home folder.
    public let dir: String
    /// The folder one level up, or nil at the root and at the unresolved home
    /// folder, which has no parent the app can name.
    public var parent: String? {
        dir.isEmpty || dir == "/" ? nil : FolderPaths.parent(of: dir)
    }
    /// The folder's subfolders as full paths, in the hub's order; nil while
    /// the host has not answered and after it could not.
    public internal(set) var folders: [String]?
    /// The host could not list this folder.
    public internal(set) var failed: Bool

    init(dir: String, folders: [String]? = nil, failed: Bool = false) {
        self.dir = dir
        self.folders = folders
        self.failed = failed
    }
}
