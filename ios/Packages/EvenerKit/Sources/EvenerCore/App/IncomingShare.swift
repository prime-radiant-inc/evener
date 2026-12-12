import Foundation

public struct IncomingShare: Identifiable, Decodable, Hashable, Sendable {
    public struct File: Decodable, Hashable, Sendable {
        public let name: String
        public let mediaType: String
        public let relPath: String
        public let size: Int
    }
    public let id: UUID
    public let text: String
    public let createdAt: Date
    public let files: [File]?
}

public enum ShareDeliveryError: Error { case verificationPending }

public struct ShareDestination: Codable, Hashable, Sendable {
    public let hub: UUID
    /// A nil ref is the hub's new-session draft.
    public let ref: String?

    public init(hub: UUID, ref: String?) {
        self.hub = hub
        self.ref = ref
    }

    @MainActor public func hubWasForgotten(in hubs: HubsStore) -> Bool {
        hubs.phase == .ready && !hubs.hubs.contains { $0.id == hub }
    }
}

/// Only published UUID directories are visible. An extension keeps its producers' temporary
/// files private until it has copied every input and written the manifest.
public struct ShareInbox: Sendable {
    public let directory: URL

    public init(directory: URL) { self.directory = directory }

    private func folder(_ id: UUID) -> URL { directory.appending(path: id.uuidString, directoryHint: .isDirectory) }

    public func pending() throws -> [IncomingShare] {
        let folders: [URL]
        do {
            folders = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil, options: .skipsHiddenFiles)
        } catch CocoaError.fileReadNoSuchFile { return [] }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        var shares: [IncomingShare] = []
        var unreadable: (any Error)?
        for url in folders {
            guard let id = UUID(uuidString: url.lastPathComponent) else { continue }
            do {
                let manifest = folder(id).appending(path: "share-\(id.uuidString).json")
                let share = try decoder.decode(IncomingShare.self, from: Data(contentsOf: manifest))
                guard share.id == id else { throw CocoaError(.fileReadCorruptFile) }
                shares.append(share)
            } catch { unreadable = error }
        }
        if shares.isEmpty, let unreadable { throw unreadable }
        return shares.sorted { ($0.createdAt, $0.id.uuidString) < ($1.createdAt, $1.id.uuidString) }
    }

    public func bytes(of file: IncomingShare.File, in share: IncomingShare) throws -> Data {
        let parts = file.relPath.split(separator: "/", omittingEmptySubsequences: false)
        guard parts.count == 3, parts[0] == "share-files", parts[1] == share.id.uuidString,
              !parts[2].isEmpty, parts[2] != ".", parts[2] != "..", file.size >= 0,
              file.size <= AttachmentLimits.maxImageSourceBytes else { throw CocoaError(.fileReadCorruptFile) }
        let url = folder(share.id).appending(path: file.relPath)
        let values = try url.resourceValues(forKeys: [.isRegularFileKey, .fileSizeKey])
        guard values.isRegularFile == true, values.fileSize == file.size else { throw CocoaError(.fileReadCorruptFile) }
        let data = try Data(contentsOf: url, options: .mappedIfSafe)
        guard data.count == file.size else { throw CocoaError(.fileReadCorruptFile) }
        return data
    }

    public func destination(for id: UUID) throws -> ShareDestination? {
        let url = folder(id).appending(path: "destination.json")
        do { return try JSONDecoder().decode(ShareDestination.self, from: Data(contentsOf: url)) }
        catch CocoaError.fileReadNoSuchFile { return nil }
    }

    public func bind(_ destination: ShareDestination, to id: UUID) throws {
        try JSONEncoder().encode(destination).write(to: folder(id).appending(path: "destination.json"), options: .atomic)
    }

    public func unbind(_ id: UUID) throws {
        try FileManager.default.removeItem(at: folder(id).appending(path: "destination.json"))
    }

    /// Only an explicitly forgotten pairing releases its delivery receipt.
    /// A locked Keychain or a different selection must leave the original retry intact.
    @MainActor public func releaseForgottenDestination(_ expected: ShareDestination, for id: UUID,
                                                        in hubs: HubsStore) throws -> ShareDestination? {
        let current = try destination(for: id)
        guard current == expected, expected.hubWasForgotten(in: hubs) else { return current }
        try unbind(id)
        return nil
    }

    public func finish(_ id: UUID) throws {
        let delivered = directory.appending(path: ".delivered-" + id.uuidString)
        try FileManager.default.moveItem(at: folder(id), to: delivered)
        try? FileManager.default.removeItem(at: delivered)
    }
}

extension ComposerDraft {
    /// The numbered markers are assigned against the destination, including work already there.
    mutating func appendShare(text shared: String, attachments incoming: [ComposerAttachment]) throws {
        let sizes = (attachments + incoming).map { ($0.kind, $0.data.count) }
        if let rejection = AttachmentLimits.capsRejection(sizes) { throw ComposerSubmitError.attachments(rejection) }
        var parts = shared.isEmpty ? [] : [shared]
        var inserted: [ComposerAttachmentAnchor] = []
        for var item in incoming {
            item.marker = nextMarker
            nextMarker += 1
            attachments.append(item)
            let offset = parts.reduce(0) { $0 + $1.utf16.count + 1 }
            inserted.append(ComposerAttachmentAnchor(marker: item.marker, offset: offset))
            parts.append(item.markerText)
        }
        guard !parts.isEmpty else { throw CocoaError(.fileReadCorruptFile) }
        let addition = parts.joined(separator: "\n")
        let combined = ComposerInput.mergeDraftText(text, adding: addition)
        let offset = combined.utf16.count - addition.utf16.count
        replaceText(combined)
        if !inserted.isEmpty {
            stagedAnchors = attachmentAnchors + inserted.map {
                ComposerAttachmentAnchor(marker: $0.marker, offset: $0.offset + offset)
            }
        }
    }
}
