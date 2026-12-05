import Foundation
import Testing
@testable import EvenerCore

@Suite struct BackoffTests {
    // The schedule mobile-native's reconnectDelay and the reference client's
    // history paging both follow: at once, then 1, 2, 4, 8, 16 s, then 30 s.
    @Test func doublesFromTheBaseUpToTheCap() {
        let delays = (0...9).map { RetryBackoff.delay(afterFailures: $0) }
        #expect(delays == [0, 1, 2, 4, 8, 16, 30, 30, 30, 30].map { Duration.seconds($0) })
    }

    @Test func negativeCountsWaitNotAtAll() {
        #expect(RetryBackoff.delay(afterFailures: -3) == .zero)
    }

    @Test func hugeCountsStayAtTheCapWithoutOverflow() {
        #expect(RetryBackoff.delay(afterFailures: Int.max) == .seconds(30))
        #expect(RetryBackoff.delay(afterFailures: 200, base: .milliseconds(250), cap: .seconds(5)) == .seconds(5))
    }

    @Test func takesItsOwnBaseAndCap() {
        let delays = (1...5).map { RetryBackoff.delay(afterFailures: $0, base: .milliseconds(500), cap: .seconds(3)) }
        #expect(delays == [.milliseconds(500), .seconds(1), .seconds(2), .seconds(3), .seconds(3)])
    }
}

@Suite struct ClientMutationIDTests {
    @Test func isALowercaseUUID() throws {
        let id = ClientMutationID.make()
        #expect(id == id.lowercased())
        let parsed = try #require(UUID(uuidString: id))
        #expect(parsed.uuidString.lowercased() == id)
    }

    @Test func isFreshEachTime() {
        #expect(Set((0..<100).map { _ in ClientMutationID.make() }).count == 100)
    }
}

private struct Draft: Codable, Equatable {
    var text: String
    var attachments: [String]
}

@Suite struct PersistenceTests {
    @Test func inMemoryRoundTripsAndRemoves() throws {
        let store = InMemoryPersistence()
        try roundTrip(store)
    }

    @Test func fileBackedRoundTripsAndRemoves() throws {
        try withScratchDirectory { directory in
            try roundTrip(FilePersistence(directory: directory))
        }
    }

    @Test func fileBackedSurvivesAReloadFromDisk() throws {
        try withScratchDirectory { directory in
            let draft = Draft(text: "half a thought", attachments: ["a.png"])
            try FilePersistence(directory: directory).save(draft, forKey: "draft/hub-1/local:abc")
            let reopened = FilePersistence(directory: directory)
            #expect(try reopened.load(Draft.self, forKey: "draft/hub-1/local:abc") == draft)
        }
    }

    @Test func fileBackedKeepsKeysApartAndOnlyWritesInsideItsDirectory() throws {
        try withScratchDirectory { directory in
            let store = FilePersistence(directory: directory.appending(path: "records"))
            let keys = ["a", "A", "../escape", "/", "", "with space", "ü", String(repeating: "k", count: 4000)]
            for (index, key) in keys.enumerated() {
                try store.save(Draft(text: "\(index)", attachments: []), forKey: key)
            }
            for (index, key) in keys.enumerated() {
                #expect(try store.load(Draft.self, forKey: key)?.text == "\(index)")
            }
            let top = try FileManager.default.contentsOfDirectory(atPath: directory.path(percentEncoded: false))
            #expect(top == ["records"])
        }
    }

    @Test func fileBackedReplacesAtomicallyAndLeavesNoTemporaryFiles() throws {
        try withScratchDirectory { directory in
            let store = FilePersistence(directory: directory)
            try store.save(Draft(text: "one", attachments: []), forKey: "k")
            try store.save(Draft(text: "two", attachments: []), forKey: "k")
            #expect(try store.load(Draft.self, forKey: "k")?.text == "two")
            #expect(try FileManager.default.contentsOfDirectory(atPath: directory.path(percentEncoded: false)).count == 1)
        }
    }

    @Test func aRecordThatNoLongerDecodesThrows() throws {
        let store = InMemoryPersistence()
        try store.save(["unexpected": 1], forKey: "k")
        #expect(throws: DecodingError.self) { try store.load(Draft.self, forKey: "k") }
    }

    private func roundTrip(_ store: some Persistence) throws {
        #expect(try store.load(Draft.self, forKey: "missing") == nil)
        let draft = Draft(text: "hello", attachments: ["x"])
        try store.save(draft, forKey: "k")
        #expect(try store.load(Draft.self, forKey: "k") == draft)
        try store.remove(forKey: "k")
        #expect(try store.load(Draft.self, forKey: "k") == nil)
        try store.remove(forKey: "k")
    }
}

/// Runs `body` with a fresh directory under ios/build/ in this worktree,
/// which is git-ignored, and removes it afterward.
func withScratchDirectory(_ body: (URL) throws -> Void) throws {
    let directory = RepositoryFiles.scratchRoot.appending(path: UUID().uuidString, directoryHint: .isDirectory)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    defer { try? FileManager.default.removeItem(at: directory) }
    try body(directory)
}
