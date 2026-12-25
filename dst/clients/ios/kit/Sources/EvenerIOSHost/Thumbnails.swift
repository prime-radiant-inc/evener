import EvenerCore
import Foundation

// The pictures in the transcript. The app's own loader, `TranscriptImageLoad`
// with its shelf, comes out of the SwiftUI file it stands in (assemble.py).
// Here is what it needs of UIKit and of the clock, and what SwiftUI does with
// it: a thumbnail that appears runs its load, and one that goes cancels it.

/// `UIImage` as far as the loader looks: whether some bytes are a picture.
/// The pixels are not modelled.
struct UIImage: Sendable {
    let size = CGSize(width: 1, height: 1)
    let scale: CGFloat = 1

    /// PNG, GIF and JPEG, by how they begin.
    init?(data: Data) {
        let beginnings: [[UInt8]] = [[0x89, 0x50, 0x4e, 0x47], [0x47, 0x49, 0x46], [0xff, 0xd8]]
        guard data.count >= 24, beginnings.contains(where: { data.starts(with: $0) }) else { return nil }
    }

    func byPreparingThumbnail(ofSize size: CGSize) async -> UIImage? { self }
}

/// The phone on whose screen a view's task runs.
enum ViewTask {
    @TaskLocal static var device: Device?
}

extension Task where Success == Never, Failure == Never {
    /// Stands in front of the standard library's: a view waits on its
    /// phone's clock.
    static func sleep(for duration: Duration) async throws {
        guard let device = ViewTask.device else { preconditionFailure("this task belongs to no phone") }
        try await device.sleep(for: duration)
    }
}

/// The thumbnails of one transcript, as `ImageStrip` draws them.
@MainActor
final class Thumbnails {
    /// What SwiftUI tells one thumbnail from another by.
    private struct Identity: Equatable {
        let block: String
        let image: String
    }

    private let shelf = TranscriptImageShelf()
    private var running: [(thumbnail: Identity, load: Task<Void, Never>)] = []
    /// The blocks with thumbnails on screen, and the images in them.
    private var blocks: [TranscriptBlock] = []
    private var route: String?
    private var onScreen: Set<String> = []
    /// Every image a thumbnail was on screen for.
    private var asked: Set<String> = []
    private var digests: [String: String] = [:]

    /// Follows what is on screen. Returns whether a thumbnail came or went.
    func update(_ visible: ArraySlice<TranscriptBlock>, of scope: SessionScope, on device: Device) -> Bool {
        let blocks = visible.filter(Self.hasImages)
        let route = scope.thread.model?.imageSessionRoute
        guard blocks != self.blocks || route != self.route else { return false }
        self.blocks = blocks
        self.route = route
        let before = running
        running = []
        onScreen = []
        for block in blocks {
            for image in Self.images(in: block, route: route) {
                let thumbnail = Identity(block: block.id, image: image.id)
                onScreen.insert(image.image.src)
                asked.insert(image.image.src)
                if let known = before.first(where: { $0.thumbnail == thumbnail }) {
                    running.append(known)
                    continue
                }
                let load = shelf.load(for: image.image)
                running.append((thumbnail, ViewTask.$device.withValue(device) {
                    Task { await load.run(reading: { try await scope.imageData(for: $0) }) }
                }))
            }
        }
        for gone in before where !running.contains(where: { $0.thumbnail == gone.thumbnail }) { gone.load.cancel() }
        return true
    }

    func close() {
        for thumbnail in running { thumbnail.load.cancel() }
        running = []
    }

    /// What the person sees of an image: the name of the bytes that came for
    /// it, or that it is on its way or broken. One that was never on screen
    /// is what its address promises.
    func shown(_ image: ItemImage) -> String {
        guard asked.contains(image.src) else { return promised(image.src) }
        let load = shelf.load(for: image)
        switch load.phase {
        case .loaded:
            if let name = digests[image.src] { return name }
            let name = digest(load.data ?? Data())
            digests[image.src] = name
            return name
        case .loading: return onScreen.contains(image.src) ? "loading:" + promised(image.src) : promised(image.src)
        case .unavailable: return "broken:" + promised(image.src)
        }
    }

    // MARK: Where the app's views draw images

    private static func hasImages(_ block: TranscriptBlock) -> Bool {
        if case .pending(let row) = block.content { return row.attachmentItems.contains { $0.type == "image" } }
        return !images(in: block, route: nil).isEmpty
    }

    /// `TranscriptBlockView` draws them under a message that is on its way
    /// and for a row's attachments, `StepLine` in an open call.
    private static func images(in block: TranscriptBlock, route: String?) -> [AttachmentImage] {
        switch block.content {
        case .pending(let row): return row.images(sessionRoute: route)
        case .row(let row, let isOpen), .step(let row, let isOpen):
            switch row.content {
            case .attachments(let attachments): return attachments.images
            case .activity(let activity) where isOpen && activity.family != .reasoning: return activity.images
            default: return []
            }
        default: return []
        }
    }
}

/// The digest an image's source holds: of its own bytes, or the one at the end
/// of the hub's address for it. Any other source stands for itself.
func promised(_ source: String) -> String {
    if source.hasPrefix("data:"), let comma = source.firstIndex(of: ","),
       let data = Data(base64Encoded: String(source[source.index(after: comma)...])) {
        return digest(data)
    }
    let last = source.split(separator: "?").first?.split(separator: "/").last.map(String.init) ?? source
    return last.utf8.count == 64 ? String(last.prefix(16)) : source
}
