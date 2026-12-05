import AppWireTypes
import EvenerCore
import HubPairing
import Testing
import UIKit
import UniformTypeIdentifiers
@testable import EvenerUI

@MainActor
struct ShareHandoffTests {
    @Test func filesShareSurvivesTheProvidingAppAndIsPlacedInTheSavedDraft() async throws {
        let group = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: group, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: group) }
        let bytes = Data([0, 13, 10, 128, 255])
        let source = group.appending(path: "trace.bin")
        try bytes.write(to: source)
        let provider = NSItemProvider()
        provider.suggestedName = source.lastPathComponent
        provider.registerFileRepresentation(forTypeIdentifier: UTType.data.identifier, fileOptions: [], visibility: .all) { completion in
            completion(source, false, nil)
            return nil
        }
        provider.registerDataRepresentation(forTypeIdentifier: UTType.fileURL.identifier, visibility: .all) { completion in
            completion(source.dataRepresentation, nil)
            return nil
        }
        let item = NSExtensionItem()
        item.attachments = [provider]
        try await ShareRequest(items: [item]).publish(to: group)
        try FileManager.default.removeItem(at: source)

        let server = DemoHub()
        let draftDirectory = group.appending(path: "drafts")
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [server.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]),
            persistence: FilePersistence(directory: draftDirectory), http: server.http,
            client: ClientInfo(name: "share-test", version: "1"))
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: server.dialer, http: server.http)
        }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let hub = try #require(app.hub)
        let original = UUID().uuidString
        hub.launch.setPrompt(original)
        let shares = SharedItems(group: group)
        app.router.present(.settings)
        shares.offer(in: app)
        let share = try #require(shares.pending.first)
        #expect(app.router.sheet == .settings)

        app.router.dismissSheet()
        shares.offerPending(in: app)
        #expect(app.router.sheet == .sharedItems)
        app.router.dismissSheet()
        shares.offerPending(in: app)
        shares.offer(in: app)
        #expect(app.router.sheet == nil)
        #expect(try shares.inbox?.pending().map(\.id) == [share.id])

        app.router.present(.sharedItems)
        let backup = group.appending(path: "draft-backup")
        try FileManager.default.moveItem(at: draftDirectory, to: backup)
        try Data().write(to: draftDirectory)
        await #expect(throws: (any Error).self) {
            try await shares.place(share, ref: nil, on: hub, in: app)
        }
        let inbox = try #require(shares.inbox)
        #expect(try inbox.pending().map(\.id) == [share.id])
        let file = try #require(share.files?.first)
        #expect(try inbox.bytes(of: file, in: share) == bytes)
        #expect(hub.launch.prompt == original)
        #expect(hub.launch.stagedAttachments.isEmpty)
        try FileManager.default.removeItem(at: draftDirectory)
        try FileManager.default.moveItem(at: backup, to: draftDirectory)
        try await shares.place(share, ref: nil, on: hub, in: app)

        let reopened = LaunchStore(session: hub.session, persistence: FilePersistence(directory: draftDirectory))
        #expect(reopened.prompt.hasPrefix(original))
        #expect(reopened.stagedAttachments.map(\.name) == [source.lastPathComponent])
        #expect(reopened.stagedAttachments.map(\.data) == [bytes])
        #expect(app.router.sheet == .newSession)
        let reopenedInbox = try #require(SharedItems(group: group).inbox)
        #expect(try reopenedInbox.pending().isEmpty)
    }

    @Test func publishingMoreSharesRetainsEveryPendingItem() async throws {
        let group = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: group, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: group) }
        let inbox = try #require(SharedItems(group: group).inbox)

        for index in 0..<12 {
            let item = NSExtensionItem()
            item.attachments = [NSItemProvider(object: "item \(index)" as NSString)]
            try await ShareRequest(items: [item]).publish(to: group)
        }
        await #expect(throws: ShareFailure.empty) {
            try await ShareRequest(items: []).publish(to: group)
        }

        let shares = try inbox.pending()
        #expect(Set(shares.map(\.text)) == Set((0..<12).map { "item \($0)" }))
        let folders = try FileManager.default.contentsOfDirectory(atPath: inbox.directory.path)
        #expect(Set(folders) == Set(shares.map { $0.id.uuidString }))
    }
}
