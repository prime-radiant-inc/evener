import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct WorkspaceFileTests {
    @Test func aHostDirectoryIsPagedFromTheSameHostAndKeepsOnlyItsChildren() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let settings = HostSettings(session: hub.session, host: "builder")
        let first = Task { try await settings.directoryEntries(in: "/work", limit: 2) }
        let request = try await hub.request("evener/host/request", forwarded: "evener/paths/complete")
        #expect(request.host == "builder")
        #expect(try request.params(as: PathsCompleteParams.self) == PathsCompleteParams(prefix: "/work/", limit: 3, includeFiles: true))
        hub.reply(request, #"{"data":["/work/A.swift","/work/Build/","/work/Z.md"]}"#)
        let page = try await first.value
        #expect(page.entries.map(\.name) == ["A.swift", "Build"])
        #expect(page.entries.map(\.isDirectory) == [false, true])
        #expect(page.hasMore && page.directory == "/work")

        let more = Task { try await settings.directoryEntries(in: "/work", limit: 10) }
        let next = try await hub.request("evener/host/request", forwarded: "evener/paths/complete")
        hub.reply(next, #"{"data":["/work/A.swift","/work/Build/","/work/Z.md","/worker/other","/work/../outside","/work/nested/deep","/work/Z.md"]}"#)
        let all = try await more.value
        #expect(all.entries.map(\.path) == ["/work/A.swift", "/work/Build", "/work/Z.md"])
        #expect(!all.hasMore)
        await hub.shutDown()
    }

    @Test func folderSelectionRequestsOnlyFoldersAndHonorsAForwardingFailure() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let settings = HostSettings(session: hub.session, host: "builder")
        let page = Task { try await settings.directoryEntries(in: "/", includeFiles: false) }
        let first = try await hub.request("evener/host/request", forwarded: "evener/paths/complete")
        #expect(try first.params(as: PathsCompleteParams.self) == PathsCompleteParams(prefix: "/", limit: 101, includeFiles: false))
        hub.reply(first, #"{"data":["/src"]}"#)
        #expect(try await page.value.entries.first?.isDirectory == true)
        let next = Task { try await settings.directoryEntries(in: "/src", includeFiles: false) }
        hub.fail(try await hub.request("evener/host/request", forwarded: "evener/paths/complete"), code: -32601)
        await #expect(throws: WireCallError.self) { try await next.value }
        #expect(!hub.sent.contains { $0.method == "evener/paths/complete" })
        await hub.shutDown()
    }

    @Test func showingHiddenFilesMergesDotNamesAndPagesPastTheVisibleFileMatchesForADot() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let host = HostSettings(session: hub.session, host: LaunchHost.local)
        for limit in [2, 6] {
            let result = Task { try await host.directoryEntries(in: "/work", limit: limit, showHidden: true) }
            let first = try await hub.request("evener/paths/complete")
            let second = try await hub.request("evener/paths/complete")
            for request in [first, second] {
                let params = try request.params(as: PathsCompleteParams.self)
                let candidates = params.prefix == "/work/." ? ["/work/.env.example", "/work/.github/", "/work/a.md", "/work/b.md"] : ["/work/a.md", "/work/b.md"]
                hub.reply(request, String(decoding: try JSONEncoder().encode(PathsCompleteResponse(data: Array(candidates.prefix(params.limit)))), as: UTF8.self))
            }
            let page = try await result.value
            #expect(page.entries.map(\.name) == Array([".env.example", ".github", "a.md", "b.md"].prefix(limit)))
            #expect(page.hasMore == (limit == 2))
            #expect(page.entries.first { $0.name == ".github" }?.isDirectory == true)
        }
        await hub.shutDown()
    }

    @Test func theHostHomeCanShowDotfilesAndMissingFoldersAreNotReportedEmpty() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let settings = HostSettings(session: hub.session, host: LaunchHost.local)
        let home = Task { try await settings.directoryEntries(matching: ".") }
        let validation = try await hub.request("evener/path/validate")
        #expect(try validation.params(as: PathValidateParams.self) == PathValidateParams(path: "~", kind: "dir"))
        hub.reply(validation, #"{"path":"/Users/a","valid":true}"#)
        let listing = try await hub.request("evener/paths/complete")
        #expect(try listing.params(as: PathsCompleteParams.self).prefix == "/Users/a/.")
        hub.reply(listing, #"{"data":["/Users/a/.config/"]}"#)
        let page = try await home.value
        #expect(page.directory == "/Users/a" && page.entries.first?.path == "/Users/a/.config")

        let gone = Task { try await settings.directoryEntries(in: "/gone") }
        hub.reply(try await hub.request("evener/paths/complete"), #"{"data":[]}"#)
        hub.reply(try await hub.request("evener/path/validate"), #"{"path":"/gone","valid":false}"#)
        await #expect(throws: WorkspaceFileError.directoryUnavailable) { try await gone.value }
        await hub.shutDown()
    }

    @Test func theSessionBindsRankedMatchesAndDirectoryRowsToItsOwnHostAndWorkingDirectory() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.cwd = "/project"
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
            "evener/host/request": #"{"data":["/project/src/A.swift","/project/src/More/"]}"#,
            "evener/files/search": #"{"items":[{"path":"docs/test.md","kind":"file"},{"path":"tests","kind":"dir"},{"path":"/other","kind":"file"},{"path":"../outside","kind":"file"},{"path":"future","kind":"unknown"}],"truncated":true}"#,
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the session owns a workspace") { scope.thread.model?.cwd == "/project" }
        let rows = try await scope.workspaceFiles(in: "src")
        #expect(rows.entries.map(\.relativePath) == ["src/A.swift", "src/More"])
        #expect(rows.entries.first?.file?.path == "/project/src/A.swift" && rows.entries.first?.file?.ref == ref)
        #expect(rows.entries.last?.isDirectory == true && rows.entries.last?.file == nil)
        let hidden = try await scope.workspaceFiles(in: "src", showHidden: true)
        #expect(hidden.entries == rows.entries)
        let results = try await scope.workspaceFiles(matching: "test")
        #expect(results.entries.map(\.relativePath) == ["docs/test.md", "tests"])
        #expect(results.searchLimited && !results.hasMore)
        await #expect(throws: WorkspaceFileError.invalidPath) { try await scope.workspaceFiles(in: "../outside") }
        let frames = try #require(wire.socket).sentFrames.compactMap(SentFrame.init)
        let listings = try frames.filter { $0.method == "evener/host/request" }.map { try $0.params(as: HostRequestParams.self) }
            .filter { $0.method == "evener/paths/complete" }
        #expect(listings.map(\.host) == ["builder", "builder", "builder"])
        #expect(try listings.map { try $0.params.decode(PathsCompleteParams.self).prefix }.sorted() == ["/project/src/", "/project/src/", "/project/src/."])
        let searches = try frames.filter { $0.method == "evener/files/search" }.map { try $0.params(as: FilesSearchParams.self) }
        #expect(searches == [FilesSearchParams(ref: ref, query: "test", limit: 50)])
        #expect(!frames.contains { $0.method == "evener/paths/complete" })
        await wire.close()
    }

    @Test func aDirectoryReplyCannotPopulateASessionThatChangedWorkspaceDuringTheRead() async throws {
        let wire = try BoardHarness()
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        var history = Kit.read([])
        history.thread.cwd = "/first"
        let handle = hub.open(history.thread.evener.ref)
        defer { handle.release() }
        let scope = handle.scope
        wire.reply(await wire.next("evener/thread/history/read"), history)
        try await settled("the original session directory loads") { scope.thread.model?.cwd == "/first" }
        let listing = Task { try await scope.workspaceFiles() }
        let request = await wire.next("evener/paths/complete")
        let refresh = Task { try await scope.thread.readLatestWindow() }
        history.thread.cwd = "/second"
        let nextRead = try #require(await wire.next("evener/thread/history/read"))
        history.requestGeneration = try nextRead.params(as: ThreadReadParams.self).requestGeneration
        wire.reply(nextRead, history)
        _ = try await refresh.value
        #expect(scope.thread.model?.cwd == "/second")
        wire.reply(request, PathsCompleteResponse(data: ["/first/data.txt"]))
        await #expect(throws: WorkingFileError.sessionChanged) { try await listing.value }
        await wire.close()
    }
}
