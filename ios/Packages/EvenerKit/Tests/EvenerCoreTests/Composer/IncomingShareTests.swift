import Foundation
import HubPairing
import Security
import Testing
@testable import EvenerCore

@MainActor
struct IncomingShareTests {
    let file = ComposerAttachment(marker: 0, kind: .file, mediaType: "text/plain", data: Data([1, 2]), name: "trace.txt")

    @Test func anExistingDraftAcceptsAllItemsExactlyOnceAcrossRelaunch() throws {
        let fixture = WaitingMessageTests()
        let (composer, runtime) = try fixture.makeComposer()
        try composer.setText("keep this")
        let id = UUID()
        try composer.acceptShare(id: id, text: "review this", attachments: [file])
        let (restored, _) = try fixture.makeComposer()
        try restored.acceptShare(id: id, text: "review this", attachments: [file])
        #expect(restored.draft.text == "keep this\n\nreview this\n[file 1]")
        #expect(restored.draft.attachments.map(\.data) == [file.data])
        #expect(runtime.store.targetRefs().isEmpty)
        let saved = restored.draft
        #expect(throws: ComposerSubmitError.attachments(.tooMany)) {
            try restored.acceptShare(id: UUID(), text: "over the limit", attachments: Array(repeating: file, count: 8))
        }
        #expect(restored.draft == saved)
    }

    @Test func newSessionDraftPersistsItsOriginalContentsAndTheWholeShareBeforeAcknowledgment() throws {
        let hub = try LaunchHub()
        let persistence = FailingPersistence()
        let launch = makeStore(hub, persistence: persistence)
        launch.setPrompt("already planned")
        let id = UUID()
        try launch.acceptShare(id: id, text: "new details", attachments: [file])
        let restored = makeStore(hub, persistence: persistence)
        try restored.acceptShare(id: id, text: "new details", attachments: [file])
        #expect(restored.prompt == "already planned\n\nnew details\n[file 1]")
        #expect(restored.stagedAttachments.map(\.name) == ["trace.txt"])
    }

    @Test func aSharedLinkOpensANewSessionWithTheRememberedSetup() async throws {
        let hub = try LaunchHub()
        let persistence = FailingPersistence()
        let setup = LaunchSetup(host: "workstation", cwd: "/work/repo", model: LaunchModelChoice(modelA),
                                effort: "high", accessMode: .readOnly)
        try LaunchMemory(hubID: hub.session.hub.id, persistence: persistence).recordStart(setup)
        let id = UUID()
        let link = "https://example.test/issue/42"
        let launch = makeStore(hub, persistence: persistence)
        persistence.failing = true
        #expect(throws: FailingPersistence.Refused.self) { try launch.acceptShare(id: id, text: link, attachments: []) }
        #expect(launch.prompt.isEmpty)
        persistence.failing = false
        try launch.acceptShare(id: id, text: link, attachments: [])

        let reopened = makeStore(hub, persistence: persistence)
        try reopened.acceptShare(id: id, text: link, attachments: [])
        await hub.connect()
        let opening = Task { await reopened.open() }
        defer { opening.cancel() }
        try await settled("the shared draft takes its remembered host") { reopened.source == setup.host }
        let catalog = try await hub.request("evener/host/request", forwarded: "model/list")
        #expect(catalog.host == setup.host)
        hub.reply(catalog, try modelList([modelA]))
        try await hub.answer("evener/host/request", forwarded: "evener/projects/recent", projectList([setup.cwd]))
        await opening.value
        #expect(reopened.cwd == setup.cwd)
        #expect(reopened.model.map(LaunchModelChoice.init) == setup.model)
        #expect(reopened.reasoning == setup.effort)
        #expect(reopened.accessMode == setup.accessMode)
        #expect(reopened.prompt == link)
        #expect(reopened.startBlockReason == nil)
        await hub.shutDown()
    }

    @Test func aSharePreservesLaunchChoicesMadeBeforeThereIsAProjectOrMessage() async throws {
        let hub = try LaunchHub()
        let persistence = InMemoryPersistence()
        try LaunchMemory(hubID: hub.session.hub.id, persistence: persistence).recordStart(
            LaunchSetup(host: "workstation", cwd: "/other", model: nil, effort: "", accessMode: .readOnly))
        let draft = makeStore(hub, persistence: persistence)
        draft.setAccessMode(.restricted)
        draft.setManagerChoice(.allProjects)
        try draft.acceptShare(id: UUID(), text: "", attachments: [file])
        let reopened = makeStore(hub, persistence: persistence)
        await reopened.open()
        #expect(reopened.source == LaunchHost.local && reopened.cwd.isEmpty)
        #expect(reopened.accessMode == .restricted && reopened.manager && reopened.managerChoice == .allProjects)
        #expect(reopened.stagedAttachments.map(\.data) == [file.data])
    }

    @Test func aFailedDraftWriteAndAnInterruptedAcknowledgmentRemainRecoverable() throws {
        let hub = try LaunchHub()
        let persistence = FailingPersistence()
        let launch = makeStore(hub, persistence: persistence)
        launch.setPrompt("original")
        let first = UUID(), second = UUID()
        persistence.failing = true
        #expect(throws: FailingPersistence.Refused.self) {
            try launch.acceptShare(id: first, text: "first", attachments: [file])
        }
        #expect(launch.prompt == "original" && launch.stagedAttachments.isEmpty)
        persistence.failing = false
        try launch.acceptShare(id: first, text: "first", attachments: [file])
        try launch.acceptShare(id: second, text: "second", attachments: [], pending: [first, second])
        let restored = makeStore(hub, persistence: persistence)
        let saved = restored.prompt
        try restored.acceptShare(id: first, text: "first", attachments: [file])
        #expect(restored.prompt == saved && restored.stagedAttachments.count == 1)
        restored.discard()
        let cleared = makeStore(hub, persistence: persistence)
        try cleared.acceptShare(id: second, text: "second", attachments: [])
        #expect(cleared.prompt.isEmpty && cleared.stagedAttachments.isEmpty)
    }

    @Test func independentlyPublishedSharesRetainTheirFilesAndDestinationsAcrossReopen() throws {
        let root = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let id = UUID(), broken = UUID()
        let item = root.appending(path: id.uuidString)
        let relative = "share-files/\(id.uuidString)/trace.txt"
        let url = item.appending(path: relative)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try file.data.write(to: url)
        let incoming: [String: Any] = ["id": id.uuidString, "text": "", "createdAt": "2026-11-05T12:00:00Z",
            "files": [["name": "trace.txt", "mediaType": "text/plain", "relPath": relative, "size": file.data.count]]]
        try JSONSerialization.data(withJSONObject: incoming).write(to: item.appending(path: "share-\(id.uuidString).json"))
        try FileManager.default.createDirectory(at: root.appending(path: broken.uuidString), withIntermediateDirectories: true)
        let inbox = ShareInbox(directory: root)
        let share = try #require(inbox.pending().first)
        let attachment = try #require(share.files?.first)
        #expect(try inbox.bytes(of: attachment, in: share) == file.data)
        try inbox.bind(ShareDestination(hub: UUID(), ref: nil), to: id)
        try inbox.unbind(id)
        let target = ShareDestination(hub: UUID(), ref: "local:work")
        try inbox.bind(target, to: id)
        #expect(try ShareInbox(directory: root).destination(for: id) == target)
        try inbox.finish(id)
        #expect(throws: (any Error).self) { try inbox.pending() }
        #expect(FileManager.default.fileExists(atPath: root.appending(path: broken.uuidString).path))
    }

    @Test func aBoundShareCanBeRetargetedOnlyAfterItsHubIsKnownToBeForgotten() async throws {
        let root = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let id = UUID()
        try FileManager.default.createDirectory(at: root.appending(path: id.uuidString), withIntermediateDirectories: true)
        let credentials = FailingCredentialStore()
        let settings = InMemoryKeyValueStore()
        let hubs = HubsStore(credentials: credentials, settings: settings)
        let credential = try HubCredential(address: "https://source.test", token: "fixture")
        let original = try await hubs.add(credential).hub
        let target = ShareDestination(hub: original.id, ref: "local:work")
        try ShareInbox(directory: root).bind(target, to: id)

        let reopened = ShareInbox(directory: root)
        let restored = HubsStore(credentials: credentials, settings: settings)
        #expect(try reopened.releaseForgottenDestination(target, for: id, in: restored) == target)
        await credentials.fail(with: .keychain(errSecInteractionNotAllowed))
        await restored.load()
        #expect(restored.phase == .unavailable(.keychain(errSecInteractionNotAllowed)))
        #expect(try reopened.releaseForgottenDestination(target, for: id, in: restored) == target)
        await credentials.fail(with: nil)
        await restored.load()
        #expect(try reopened.releaseForgottenDestination(target, for: id, in: restored) == target)
        try await restored.remove(original.id)
        let repaired = try await restored.add(credential).hub
        #expect(repaired.id != original.id)
        #expect(try reopened.destination(for: id) == target)
        #expect(try reopened.releaseForgottenDestination(target, for: id, in: restored) == nil)
        #expect(try reopened.destination(for: id) == nil)
        let replacement = ShareDestination(hub: repaired.id, ref: nil)
        try reopened.bind(replacement, to: id)
        #expect(try reopened.releaseForgottenDestination(target, for: id, in: restored) == replacement)
    }
}
