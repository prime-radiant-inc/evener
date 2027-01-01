import AppWire
import AppWireTypes
import Foundation
import Synchronization
import Testing
@testable import EvenerCore

/// Persistence that counts the saves under each key.
final class CountingPersistence: Persistence {
    private let inner = InMemoryPersistence()
    private let counts = Mutex<[String: Int]>([:])

    func saves(_ key: String) -> Int { counts.withLock { $0[key] ?? 0 } }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        try inner.load(type, forKey: key)
    }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        counts.withLock { $0[key, default: 0] += 1 }
        try inner.save(value, forKey: key)
    }

    func remove(forKey key: String) throws {
        try inner.remove(forKey: key)
    }
}

/// The New session form's own refusals and its draft storage.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct LaunchFormGuardTests {
    let screenshot = ComposerAttachment(
        marker: 1, kind: .image, mediaType: "image/png", data: Data(repeating: 7, count: 64), name: "shot.png")

    // MARK: Folder names

    @Test func refusesABlankFolderNameWithoutAskingTheHub() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await #expect(throws: FolderNameProblem.blank) { try await store.createFolder(named: " \n ") }
        try await hub.settle()
        #expect(hub.sentCount("evener/dirs/create") == 0)
        await hub.shutDown()
    }

    @Test func refusesAFolderNameThatIsAPath() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        await #expect(throws: FolderNameProblem.containsSlash) { try await store.createFolder(named: "a/b") }
        try await hub.settle()
        #expect(hub.sentCount("evener/dirs/create") == 0)
        await hub.shutDown()
    }

    @Test func saysWhatIsWrongWithAFolderNameBeforeItIsSent() {
        #expect(FolderPaths.folderNameProblem("") == .blank)
        #expect(FolderPaths.folderNameProblem("   ") == .blank)
        #expect(FolderPaths.folderNameProblem("x/") == .containsSlash)
        #expect(FolderPaths.folderNameProblem(" scratch ") == nil)
    }

    // MARK: Start gate

    // A chosen model can start only once the host's list confirms it, so
    // while that list has not loaded the gate holds Start as start() does.
    @Test func aChosenModelWithNoListLoadedHoldsStartAsStartDoes() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = InMemoryPersistence()
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(
                source: LaunchHost.local, cwd: "/project", prompt: "go", attachments: [],
                model: LaunchModelChoice(provider: "p", model: "a"), reasoning: "", accessMode: nil),
            unconfirmed: false,
            clientMutationId: nil
        ), forKey: LaunchStore.draftKey(hubID: hub.session.hub.id))
        let store = makeStore(hub, persistence: persistence)
        #expect(store.model != nil)
        #expect(!store.loadingModels && !store.modelsFailed)
        #expect(store.startBlockReason == .waiting)
        #expect(await store.start() == .blocked)

        let loading = Task { await store.loadModels() }
        try await hub.answer("model/list", try modelList([modelA]))
        await loading.value
        #expect(store.startBlockReason == nil)
        await hub.shutDown()
    }

    // MARK: An unreadable draft

    @Test func aDraftThatCannotBeReadTakesNoEdits() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let persistence = FlakyPersistence()
        makeStore(hub, persistence: persistence).setPrompt("saved")
        persistence.failLoads(true)
        let store = makeStore(hub, persistence: persistence)
        #expect(store.storageProblem == .cannotLoad)

        store.setPrompt("typed while unreadable")
        store.setAttachments([InputItem(type: "image", mediaType: "image/png", data: Data([1]))])
        store.setStagedAttachments([screenshot])
        await store.setCwd("/elsewhere", refresh: false)
        store.setAccessMode(.readOnly)
        await store.changeHost("paradise-park")
        await store.applySetup(LaunchSetup(host: "paradise-park", cwd: "/x", model: nil, effort: "", accessMode: nil))
        store.discard()
        #expect(store.prompt == "")
        #expect(store.attachments.isEmpty)
        #expect(store.cwd == "")
        #expect(store.accessMode == nil)
        #expect(store.source == LaunchHost.local)
        #expect(store.storageProblem == .cannotLoad)

        persistence.failLoads(false)
        let retry = Task { await store.retryStorage() }
        try await hub.answer("model/list", try modelList([]))
        await retry.value
        #expect(store.prompt == "saved")
        await hub.shutDown()
    }

    // MARK: Attachment storage

    @Test func pickingAndRemovingFilesSavesTheRemainingFileOffTheMainThread() async throws {
        let hub = try LaunchHub()
        let storage = FlakyPersistence { $0 is SavedLaunchAttachments && Thread.isMainThread }
        let store = makeStore(hub, persistence: storage)
        for byte in [UInt8(1), 2] {
            try await store.prepareAttachment(insertingAt: { $0.endIndex..<$0.endIndex }) {
                ComposerAttachment(marker: 0, kind: .file, mediaType: "text/plain", data: Data([byte]), name: "\(byte).txt")
            }.value
        }
        store.flushDraft()
        #expect(store.storageProblem == nil)
        store.removeAttachment(marker: 1)
        store.retire()
        #expect(store.storageProblem == nil)
        let reopened = makeStore(hub, persistence: storage)
        #expect(reopened.stagedAttachments.map(\.data) == [Data([2])])
        #expect(reopened.promptAttachmentAnchors.map(\.marker) == [2])
        await hub.shutDown()
    }

    @Test func typingNeverRewritesTheAttachments() async throws {
        let hub = try LaunchHub()
        let persistence = CountingPersistence()
        let hubID = hub.session.hub.id
        let store = makeStore(hub, persistence: persistence)
        store.setStagedAttachments([screenshot])
        let attachmentSaves = persistence.saves(LaunchStore.attachmentsKey(hubID: hubID))
        #expect(attachmentSaves == 1)
        store.setPrompt("s")
        store.setPrompt("se")
        store.setPrompt("see the screenshot")
        #expect(persistence.saves(LaunchStore.attachmentsKey(hubID: hubID)) == attachmentSaves)
        #expect(persistence.saves(LaunchStore.draftKey(hubID: hubID)) >= 3)
        // The text record carries no attachment bytes.
        let text = try #require(try persistence.load(JSONValue.self, forKey: LaunchStore.draftKey(hubID: hubID)))
        #expect(!String(decoding: try JSONEncoder().encode(text), as: UTF8.self)
            .contains(screenshot.data.base64EncodedString()))

        let reopened = makeStore(hub, persistence: persistence)
        #expect(reopened.prompt == "see the screenshot")
        #expect(reopened.stagedAttachments == [screenshot])
        #expect(!reopened.unconfirmedCreation)
    }

    // The attachments are saved before the text that names them, so a
    // device that stopped between the two writes holds attachments newer
    // than the text: they are what the person last staged, and the draft is
    // no longer one that may have started.
    @Test func attachmentsNewerThanTheTextAreAnEditOfAnUnconfirmedDraft() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        let hubID = hub.session.hub.id
        try persistence.save(SavedLaunchDraft(
            draft: LaunchDraft(
                source: LaunchHost.local, cwd: "/project", prompt: "go", attachments: [], model: nil, reasoning: "",
                accessMode: nil),
            unconfirmed: true,
            clientMutationId: nil
        ), forKey: LaunchStore.draftKey(hubID: hubID))
        try persistence.save(
            SavedLaunchAttachments(id: "newer", attachments: [screenshot]), forKey: LaunchStore.attachmentsKey(hubID: hubID))
        let store = makeStore(hub, persistence: persistence)
        #expect(store.stagedAttachments == [screenshot])
        #expect(!store.unconfirmedCreation)
        #expect(!store.startMayRepeat)
        #expect(store.problem == nil)
    }

    @Test func discardingRemovesTheAttachmentsToo() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        let store = makeStore(hub, persistence: persistence)
        store.setStagedAttachments([screenshot])
        store.discard()
        #expect(try persistence.load(SavedLaunchAttachments.self, forKey: LaunchStore.attachmentsKey(hubID: hub.session.hub.id)) == nil)
        #expect(makeStore(hub, persistence: persistence).stagedAttachments.isEmpty)
    }

    // MARK: Forgetting a hub

    @Test func forgettingAHubDeletesItsDraftAndLastSetupAndNoOtherHubs() async throws {
        let hub = try LaunchHub()
        let other = try LaunchHub()
        let persistence = InMemoryPersistence()
        let setup = LaunchSetup(host: LaunchHost.local, cwd: "/project", model: nil, effort: "", accessMode: nil)
        for each in [hub, other] {
            let store = makeStore(each, persistence: persistence)
            store.setPrompt("draft")
            store.setStagedAttachments([screenshot])
            try LaunchMemory(hubID: each.session.hub.id, persistence: persistence).recordStart(setup)
        }

        try LaunchStore.forget(hubID: hub.session.hub.id, persistence: persistence)

        let forgotten = makeStore(hub, persistence: persistence)
        #expect(forgotten.prompt == "")
        #expect(forgotten.stagedAttachments.isEmpty)
        #expect(LaunchMemory(hubID: hub.session.hub.id, persistence: persistence).lastSetup == nil)
        let kept = makeStore(other, persistence: persistence)
        #expect(kept.prompt == "draft")
        #expect(kept.stagedAttachments == [screenshot])
        #expect(LaunchMemory(hubID: other.session.hub.id, persistence: persistence).lastSetup == setup)
    }

    // MARK: First message encoding

    @Test func pendingPicksKeepTheirOrderInTheFirstTurnAndHoldStartAcrossSheetReopens() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = LaunchStore(session: hub.session, persistence: InMemoryPersistence())
        await store.setCwd("/project", refresh: false)
        store.setPrompt("compare")
        let (gate, release) = AsyncStream<Void>.makeStream()
        let first = store.prepareAttachment {
            for await _ in gate { break }
            return ComposerAttachment(marker: 0, kind: .image, mediaType: "image/png", data: Data([1]), name: "one")
        }
        let second = store.prepareAttachment {
            ComposerAttachment(marker: 0, kind: .image, mediaType: "image/png", data: Data([2]), name: "two")
        }
        await store.open()
        #expect(store.preparingAttachments == 2)
        #expect(await store.start() == .blocked)
        release.yield(())
        release.finish()
        try await first.value
        try await second.value
        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        let params = try startParams(start)
        #expect(params.input.map(\.type) == ["text", "image", "image"])
        #expect(params.input.dropFirst().map(\.name) == ["one", "two"])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        #expect(hub.sentCount("turn/start") == 0)
        await hub.shutDown()
    }

    @Test func encodesTheFirstMessageAsTheComposerEncodesALaterOne() async throws {
        let hub = try LaunchHub(features: #"{"fileInput":true}"#, auto: [
            "evener/harnesses/list": #"{"data":[{"id":"evener","fileInput":true}]}"#
        ])
        await hub.connect()
        let store = LaunchStore(session: hub.session, persistence: InMemoryPersistence())
        await store.setCwd("/project", refresh: false)
        let file = ComposerAttachment(marker: 2, kind: .file, mediaType: "text/plain", data: Data([1, 2]), name: "notes.txt")
        store.setStagedAttachments([screenshot, file])
        #expect(await store.start() == .blocked)
        try await store.loadHarnesses()
        store.setPrompt("compare [image 1] with [file 2]")

        let starting = Task { await store.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).input
            == ComposerInput.build(text: "compare [image 1] with [file 2]", attachments: [screenshot, file]))
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) == "local:t")
        #expect(store.stagedAttachments.isEmpty)
        await hub.shutDown()
    }

    @Test func attachmentsGivenAsInputItemsAreStagedAsTheComposerStagesThem() async throws {
        let hub = try LaunchHub()
        let store = makeStore(hub)
        let image = InputItem(
            type: InputItemTypeValue.image, mediaType: "image/png", data: Data([1, 2, 3]),
            metadata: [InputItemTypeValue.markerMetadataKey: "4"])
        store.setAttachments([image])
        #expect(store.stagedAttachments
            == [ComposerAttachment(marker: 4, kind: .image, mediaType: "image/png", data: Data([1, 2, 3]))])
        #expect(store.attachments == [image])
    }
}
