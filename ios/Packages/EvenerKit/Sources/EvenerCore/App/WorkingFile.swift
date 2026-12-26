import AppWireTypes
import CryptoKit
import Foundation
import HubPairing

/// A document belongs to the session and absolute path that supplied its link.
public struct WorkingFile: Hashable, Sendable {
    public let ref: String
    public let sessionID: String
    public let path: String
    public let name: String
    public let previewAsImage: Bool
    public let expectedSha: String?

    public init?(path: String, model: ThreadModel) {
        guard let normalized = Self.normalize(path), !model.imageSessionId.isEmpty else { return nil }
        func root(_ value: String?) -> String? {
            guard let value, value.hasPrefix("/") else { return nil }
            guard value != "/" else { return "/" }
            return Self.normalize(FolderPaths.trimmingTrailingSlashes(value))
        }
        let cwd = root(model.cwd)
        let target: String
        if normalized.hasPrefix("/") {
            let roots = [cwd, root(model.artifactsDir), root(model.scratchDir)].compactMap { $0 }
            guard roots.contains(where: { normalized.hasPrefix($0 == "/" ? "/" : $0 + "/") && normalized != $0 })
            else { return nil }
            target = normalized
        } else {
            guard let cwd else { return nil }
            target = (cwd == "/" ? "/" : cwd + "/") + normalized
        }
        self.init(target: target, name: (normalized as NSString).lastPathComponent, model: model, image: true)
    }

    public init?(attachment: AttachedFile, inherited: Bool, model: ThreadModel) {
        guard !inherited else { return nil }
        self.init(stagedPath: attachment.path, name: attachment.name, size: attachment.size,
                  expectedSha: attachment.sha.trimmed.nonEmpty, model: model)
    }

    public init?(pendingFile item: InputItem, model: ThreadModel) {
        guard item.type == InputItemTypeValue.file else { return nil }
        self.init(stagedPath: item.path, name: item.name, size: item.metadata["size"].flatMap(Int.init) ?? 0,
                  expectedSha: item.metadata["sha"].flatMap { $0.trimmed.nonEmpty }, model: model)
    }

    private init?(
        stagedPath path: String, name: String, size: Int, expectedSha: String?, model: ThreadModel
    ) {
        guard !model.imageSessionId.isEmpty, let target = Self.normalize(path), target.hasPrefix("/") else {
            return nil
        }
        let component = (name as NSString).lastPathComponent
        self.init(target: target, name: component.isEmpty ? (target as NSString).lastPathComponent : component,
                  model: model, image: size <= AttachmentLimits.maxImageBytes, expectedSha: expectedSha)
    }

    private init(target: String, name: String, model: ThreadModel, image: Bool, expectedSha: String? = nil) {
        self.ref = model.ref
        self.sessionID = model.imageSessionId
        self.path = target
        self.name = [".", "..", "", "/"].contains(name) ? (target as NSString).lastPathComponent : name
        previewAsImage = image && ["png", "jpg", "jpeg", "webp", "gif"].contains((name as NSString).pathExtension.lowercased())
        self.expectedSha = expectedSha
    }

    static func normalize(_ path: String) -> String? {
        guard !path.isEmpty, !path.hasPrefix("//"), !path.hasSuffix("/"), !path.contains("\\"),
              path.rangeOfCharacter(from: .controlCharacters) == nil else { return nil }
        let segments = path.split(separator: "/")
        guard !segments.contains(".."), segments.last != "." else { return nil }
        return (path.hasPrefix("/") ? "/" : "") + segments.filter { $0 != "." }.joined(separator: "/")
    }

    func verify(_ data: Data) throws {
        guard let expectedSha else { return }
        let digest = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        guard digest == expectedSha else { throw WorkingFileError.contentMismatch }
    }

    @discardableResult
    func verify(_ response: HubHTTPResponse) throws -> WorkingFileIntegrity {
        guard let expectedSha else { return .verified }
        if let revision = response.revision {
            guard revision == expectedSha else { throw WorkingFileError.contentMismatch }
            return .verified
        }
        guard !response.truncated else { return .unverified }
        try verify(response.body)
        return .verified
    }

    func verifyDownloadedFile(at destination: URL) throws {
        guard expectedSha != nil else { return }
        guard let data = try? Data(contentsOf: destination) else { throw WorkingFileError.contentUnverified }
        try verify(data)
    }

    public init?(url: URL, model: ThreadModel) {
        guard url.user == nil, url.password == nil, url.port == nil,
              url.host == nil || url.host == "" || (url.isFileURL && url.host == "localhost"),
              url.isFileURL || url.scheme == nil,
              !url.path.isEmpty else { return nil }
        var pathname = url.path(percentEncoded: true)
        if url.isFileURL {
            guard url.absoluteString.lowercased().hasPrefix("file://"), pathname.hasPrefix("/") else { return nil }
        } else {
            guard pathname.firstMatch(of: /%(?:2[fF]|5[cC])/) == nil else { return nil }
            // Strip a source location before decoding. An escaped colon belongs to the filename.
            pathname = Self.withoutLocation(pathname)
        }
        guard let decoded = pathname.removingPercentEncoding else { return nil }
        self.init(path: decoded, model: model)
    }

    /// The path as the session reads it: from `workingDirectory` when the
    /// file is inside it, else in full. A working directory of `/` shortens
    /// nothing, since every path starts there.
    public func shownPath(workingDirectory: String?) -> String {
        Self.pathFromWorkingDirectory(path, workingDirectory: workingDirectory)
    }

    /// `path` as the session reads it: from `workingDirectory` when the path
    /// is inside it, else unchanged. A working directory that is empty, `/`,
    /// relative or not a clean absolute path shortens nothing.
    public static func pathFromWorkingDirectory(_ path: String, workingDirectory: String?) -> String {
        guard let directory = workingDirectory.flatMap({ normalize($0.replacing(/\/+$/, with: "")) }),
              directory.hasPrefix("/"), path.hasPrefix(directory + "/"),
              path.count > directory.count + 1 else { return path }
        return String(path.dropFirst(directory.count + 1))
    }

    /// Only inline code can name a file without a directory.
    public static func mayContainPath(_ source: AttributedString) -> Bool {
        guard source.utf8.contains(UInt8(ascii: ".")) else { return false }
        if source.runs.contains(where: { $0.inlinePresentationIntent?.contains(.code) == true }) { return true }
        guard let slash = source.utf8.firstIndex(of: UInt8(ascii: "/")) else { return false }
        // A slash and an extension must occur in the same word. Leave exact
        // token boundaries and path validation to the background scan.
        var inPath = false
        var afterDot = false
        for byte in source.utf8[slash...] {
            if byte <= 32 || byte == UInt8(ascii: "/") {
                inPath = byte == UInt8(ascii: "/")
                afterDot = false
            } else if inPath && byte == UInt8(ascii: ".") {
                afterDot = true
            } else if afterDot {
                return true
            }
        }
        return false
    }

    private static func separatesPaths(_ character: Character) -> Bool {
        character.isWhitespace || "\"'“”‘’".contains(character)
    }

    private static let location = try! NSRegularExpression(pattern: #":\d+(?::\d+)?$"#)
    private static let remoteOrVersion = try! NSRegularExpression(
        pattern: #"^[a-zA-Z][a-zA-Z0-9+.\-]*:|^(?:\./)?(?:(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,}|[vV]?\d+(?:\.\d+)+)/"#)
    private static let codeFile = try! NSRegularExpression(pattern: #"(?:^|/)[^/]+\.(?:[A-Za-z][A-Za-z0-9+]*|7z)$"#)
    private static let proseFile = try! NSRegularExpression(pattern: #"/[^/]+\.[^./]+$"#)

    private static func withoutLocation(_ text: String) -> String {
        guard text.contains(":"), let suffix = location.firstMatch(in: text, range: NSRange(text.startIndex..., in: text)),
              let range = Range(suffix.range, in: text) else { return text }
        return String(text[..<range.lowerBound])
    }

    /// Inline code can name a bare filename, whose extension must start with a
    /// letter (or be `7z`), so a model name like `vendor/model-4.1-flash` or
    /// `z-ai/glm-4.6v` is not a file. Ordinary prose must name a
    /// directory and filename. Explicit Markdown links retain their own destination.
    public static func linkingPaths(in source: AttributedString, model: ThreadModel) -> AttributedString {
        guard !model.cwd.isEmpty, !model.imageSessionId.isEmpty, mayContainPath(source) else { return source }
        let text = String(source.characters)
        var result = source
        // Stretches that differ only in how they are drawn, such as a Find
        // mark over part of a path, read as one.
        var runs = source.runs[\.link, \.inlinePresentationIntent].makeIterator()
        var run = runs.next()
        for token in text.split(whereSeparator: separatesPaths) {
            if Task.isCancelled { return source }
            guard token.utf8.contains(UInt8(ascii: ".")) else { continue }
            for candidate in proseCandidates(token) {
                guard !candidate.isEmpty, let start = AttributedString.Index(candidate.startIndex, within: source) else { continue }
                while let current = run, current.2.upperBound <= start { run = runs.next() }
                guard let (link, intent, span) = run, link == nil else { continue }
                let code = intent?.contains(.code) == true
                let located: Substring
                if code {
                    guard let range = Range(span, in: text),
                          token.startIndex <= range.lowerBound, range.upperBound <= token.endIndex,
                          text[token.startIndex..<range.lowerBound].allSatisfy({ openings.contains($0) }),
                          text[range.upperBound..<token.endIndex].allSatisfy({ closings.contains($0) || punctuation.contains($0) })
                    else { continue }
                    located = text[range]
                } else {
                    guard candidate.contains("/") else { continue }
                    located = candidate
                }
                guard located.contains(".") else { continue }
                let path = withoutLocation(String(located))
                let bounds = NSRange(path.startIndex..., in: path)
                guard !path.contains("@"), !path.contains(where: { openings.contains($0) || closings.contains($0) }),
                      remoteOrVersion.firstMatch(in: path, range: bounds) == nil,
                      (code ? codeFile : proseFile).firstMatch(in: path, range: bounds) != nil,
                      let file = WorkingFile(path: path, model: model) else { continue }
                let surface = code ? located : located.prefix(path.count)
                guard let range = Range(surface.startIndex..<surface.endIndex, in: source),
                      span.upperBound >= range.upperBound else { continue }
                result[range].link = URL(filePath: file.path)
            }
        }
        return result
    }

    private static let pairs: [Character: Character] = ["(": ")", "[": "]", "{": "}", "<": ">"]
    private static let openings = "([{<"
    private static let closings = ")]}>"
    private static let punctuation = ".,;:!?…"

    /// Adjacent bracketed references each name a file. Other tokens are considered
    /// whole, so inline emphasis or punctuation inside a URL cannot create a local path.
    private static func proseCandidates(_ token: Substring) -> [Substring] {
        var rest = token
        var bracketed: [Substring] = []
        while let first = rest.first, openings.contains(first) {
            var closing: [Character] = []
            while let open = rest.first, let close = pairs[open] {
                closing.append(close)
                rest = rest.dropFirst()
            }
            let candidate = rest.prefix { !closings.contains($0) }
            rest = rest.dropFirst(candidate.count)
            guard rest.starts(with: closing.reversed()) else { break }
            rest = rest.dropFirst(closing.count).drop(while: punctuation.contains)
            if let last = candidate.lastIndex(where: { !punctuation.contains($0) }) {
                bracketed.append(candidate[...last])
            }
            if rest.isEmpty { return bracketed }
        }
        let left = token.drop(while: openings.contains)
        let end = left.lastIndex { !closings.contains($0) && !punctuation.contains($0) }
        return end.map { [left[...$0]] } ?? []
    }
}

public enum WorkingFileContent: Equatable, Sendable {
    case text(String, truncated: Bool)
    case image(Data)
    case binary(size: Int64?)

    init(raw: HubHTTPResponse) {
        if raw.mediaType == "application/octet-stream" {
            let size = Int64(raw.body.count)
            self = .binary(size: raw.truncated ? raw.documentSize.flatMap { $0 >= size ? $0 : nil } : size)
        } else {
            self = .text(String(decoding: raw.body, as: UTF8.self), truncated: raw.truncated)
        }
    }
}

public enum WorkingFileIntegrity: Equatable, Sendable {
    case verified
    case unverified
}

public struct WorkingFilePreview: Equatable, Sendable {
    public let content: WorkingFileContent
    public let integrity: WorkingFileIntegrity

    public init(content: WorkingFileContent, integrity: WorkingFileIntegrity) {
        self.content = content
        self.integrity = integrity
    }
}

public enum WorkingFileError: Error, Equatable, Sendable {
    case sessionChanged
    case refused(Int)
    case exportNeedsHostUpdate(String)
    case exportUpdateTargetUnknown(hub: String, host: String)
    case contentMismatch
    case contentUnverified
}

extension HubSession {
    func download(_ file: WorkingFile, to destination: URL) async throws -> HubHTTPResponse {
        let response = try await download(
            path: "/doc/file",
            query: [("session", file.ref), ("path", file.path), ("format", "download"), ("name", file.name)],
            to: destination)
        guard response.status == 200 else { return response }
        do {
            try file.verifyDownloadedFile(at: destination)
        } catch {
            try? FileManager.default.removeItem(at: destination)
            throw error
        }
        return response
    }

    func preview(_ file: WorkingFile) async throws -> WorkingFilePreview {
        let query = [("session", file.ref), ("path", file.path)]
        if file.previewAsImage {
            let image = try await get(path: "/doc/image", query: query, responseLimit: AttachmentLimits.maxImageBytes)
            if image.status == 200 {
                let integrity = try file.verify(image)
                return WorkingFilePreview(content: .image(image.body), integrity: integrity)
            }
        }
        let raw = try await get(path: "/doc/file", query: query + [("format", "raw")], responseLimit: 512 * 1024)
        guard raw.status == 200 else { throw WorkingFileError.refused(raw.status) }
        let integrity = try file.verify(raw)
        return WorkingFilePreview(content: WorkingFileContent(raw: raw), integrity: integrity)
    }
}
