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
            return value == "/" ? "/" : Self.normalize(value.replacing(/\/+$/, with: ""))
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
            pathname = pathname.replacing(/:\d+(?::\d+)?$/, with: "")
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

    /// Inline code can name a bare filename, whose extension must start with a
    /// letter (or be `7z`), so a model name like `vendor/model-4.1-flash` or
    /// `z-ai/glm-4.6v` is not a file. Ordinary prose must name a
    /// directory and filename. Explicit Markdown links retain their own destination.
    public static func linkingPaths(in source: AttributedString, model: ThreadModel) -> AttributedString {
        let text = String(source.characters)
        guard !model.cwd.isEmpty, text.contains("/") || text.contains(".") else { return source }
        var result = source
        // Stretches that differ only in how they are drawn, such as a Find
        // mark over part of a path, read as one.
        let runs = source.runs[\.link, \.inlinePresentationIntent].map { (link: $0.0, intent: $0.1, range: $0.2) }
        for token in text.matches(of: /[^\s"'“”‘’]+/) {
            for candidate in proseCandidates(token.output) {
                guard !candidate.isEmpty, let start = AttributedString.Index(candidate.startIndex, within: source),
                      let run = runs.first(where: { $0.range.contains(start) }), run.link == nil else { continue }
                let code = run.intent?.contains(.code) == true
                let located: Substring
                if code {
                    guard let range = Range(run.range, in: text),
                          token.range.lowerBound <= range.lowerBound, range.upperBound <= token.range.upperBound,
                          text[token.range.lowerBound..<range.lowerBound].allSatisfy({ openings.contains($0) }),
                          text[range.upperBound..<token.range.upperBound].allSatisfy({ closings.contains($0) || punctuation.contains($0) })
                    else { continue }
                    located = text[range]
                } else {
                    located = candidate
                }
                let end = located.firstMatch(of: /:\d+(?::\d+)?$/)?.range.lowerBound ?? located.endIndex
                let path = located[..<end]
                let surface = code ? located : path
                guard !path.contains("@"), !path.contains(where: { openings.contains($0) || closings.contains($0) }),
                      path.firstMatch(of: /^[a-zA-Z][a-zA-Z0-9+.\-]*:/) == nil,
                      path.firstMatch(of: /^(?:\.\/)?(?:(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,}|[vV]?\d+(?:\.\d+)+)\//) == nil,
                      code ? path.firstMatch(of: /[^\/]+\.(?:[A-Za-z][A-Za-z0-9+]*|7z)$/) != nil
                           : path.contains("/") && path.firstMatch(of: /[^\/]+\.[^.\/]+$/) != nil,
                      let file = WorkingFile(path: String(path), model: model),
                      let range = Range(surface.startIndex..<surface.endIndex, in: source),
                      run.range.upperBound >= range.upperBound else { continue }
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
