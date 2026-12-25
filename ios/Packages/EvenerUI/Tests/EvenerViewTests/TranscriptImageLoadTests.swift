import Foundation
import Testing
@testable import EvenerCore
@testable import EvenerUI

/// The load of an image that two messages show: one for both thumbnails.
@MainActor
struct TranscriptImageLoadTests {
    /// A hub that keeps the first read waiting and answers every later one.
    @MainActor
    private final class Hub {
        private(set) var reads = 0

        func read(_ image: ItemImage) async throws -> Data {
            reads += 1
            guard reads == 1 else { return TranscriptImageLoadTests.picture }
            try? await Task.sleep(for: .seconds(3600))
            throw TranscriptImageError.unreachable
        }
    }

    /// One pixel.
    private static let picture = Data(base64Encoded:
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")!

    private let hub = Hub()
    private let load = TranscriptImageShelf().load(for: ItemImage(src: "/s/test/images/shared"))

    /// A thumbnail that came on screen, already reading or waiting.
    private func thumbnail() async -> Task<Void, Never> {
        var appeared = false
        let task = Task {
            appeared = true
            await load.run(reading: hub.read)
        }
        while !appeared { await Task.yield() }
        return task
    }

    @Test func theImageArrivesAfterTheThumbnailReadingItLeft() async {
        let first = await thumbnail()
        let second = await thumbnail()
        #expect(hub.reads == 1)
        first.cancel()
        await second.value
        #expect(hub.reads == 2)
        #expect(load.data == Self.picture)
        guard case .loaded = load.phase else {
            Issue.record("the image is not on screen")
            return
        }
    }

    @Test func anImageNoThumbnailShowsIsNotRead() async {
        let first = await thumbnail()
        let second = await thumbnail()
        second.cancel()
        first.cancel()
        await first.value
        await second.value
        #expect(hub.reads == 1)
        // A thumbnail that comes on screen later starts anew.
        await thumbnail().value
        #expect(load.data == Self.picture)
    }
}
