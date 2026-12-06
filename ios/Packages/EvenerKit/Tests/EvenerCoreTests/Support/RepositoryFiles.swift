import Foundation

/// Files in this repository that tests read in place, and where tests may
/// write.
enum RepositoryFiles {
    /// The repository root, found from this file's own path:
    /// ios/Packages/EvenerKit/Tests/EvenerCoreTests/Support/RepositoryFiles.swift.
    static let root: URL = {
        var url = URL(filePath: #filePath)
        for _ in 0..<7 { url.deleteLastPathComponent() }
        return url
    }()

    static func url(_ relativePath: String) -> URL {
        root.appending(path: relativePath)
    }

    static func data(_ relativePath: String) throws -> Data {
        try Data(contentsOf: url(relativePath))
    }

    /// Every file in `directory` whose name ends with `suffix`, sorted by name.
    static func files(in directory: String, endingWith suffix: String) throws -> [URL] {
        try FileManager.default.contentsOfDirectory(at: url(directory), includingPropertiesForKeys: nil)
            .filter { $0.lastPathComponent.hasSuffix(suffix) }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    /// Git-ignored room for files tests create.
    static let scratchRoot = url("ios/build/test-scratch/EvenerCoreTests")
}
