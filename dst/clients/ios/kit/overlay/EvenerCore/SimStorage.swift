import Foundation
import Glibc

/// The one way EvenerCore's storage reaches the disk in the simulator.
///
/// `FilePersistence` and `ConversationCache` replace and remove whole files.
/// The extensions below stand in front of Foundation's methods of the same
/// names, so the host can refuse a write, or drop every change a client
/// makes after its simulated death.
public enum SimStorage {
    /// Asked before each change with the file's path. False drops the change
    /// without an error; throwing fails it.
    public nonisolated(unsafe) static var admits: (_ path: String) throws -> Bool = { _ in true }

    /// Writes `data` beside `path` and renames it into place, as
    /// `Data.WritingOptions.atomic` does.
    static func replace(_ path: String, with data: Data) throws {
        let staged = path + ".staged"
        let file = open(staged, O_WRONLY | O_CREAT | O_TRUNC, 0o600)
        guard file >= 0 else { throw CocoaError(errno == ENOENT ? .fileNoSuchFile : .fileWriteUnknown) }
        let complete = data.withUnsafeBytes { bytes -> Bool in
            var written = 0
            while written < bytes.count {
                let count = Glibc.write(file, bytes.baseAddress! + written, bytes.count - written)
                if count < 0 { return false }
                written += count
            }
            return true
        }
        close(file)
        guard complete, rename(staged, path) == 0 else {
            unlink(staged)
            throw CocoaError(.fileWriteOutOfSpace)
        }
    }
}

extension Data {
    func write(to url: URL, options: Data.WritingOptions = []) throws {
        let path = url.path(percentEncoded: false)
        if try SimStorage.admits(path) { try SimStorage.replace(path, with: self) }
    }
}

extension FileManager {
    func removeItem(at url: URL) throws {
        let path = url.path(percentEncoded: false)
        if try SimStorage.admits(path) { try removeItem(atPath: path) }
    }
}
