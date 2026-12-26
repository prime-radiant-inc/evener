import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

@MainActor
struct WorkingFileTests {
    @Test func onlyPotentialFileLinksNeedAScan() {
        #expect(!WorkingFile.mayContainPath(AttributedString("A sentence. Another sentence.")))
        #expect(!WorkingFile.mayContainPath(AttributedString("Use and/or here")))
        #expect(WorkingFile.mayContainPath(AttributedString("See (src/main.go:7).")))
        var code = AttributedString("README.md")
        code.inlinePresentationIntent = .code
        #expect(WorkingFile.mayContainPath(code))
    }

    @Test func fileLinksInLongRepliesPreserveProseAndExplicitDestinations() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project/"
        let sentence = "The request finished and the next step is ready. See example.com/docs/a.md. "
        var source = AttributedString(String(repeating: sentence, count: 100))
        source += AttributedString("“docs/設計.md:42:3” [src/main.go][logs/server.log.1] ")
        let external = try #require(URL(string: "https://example.com/a"))
        var explicit = AttributedString("src/not-local.go")
        explicit.link = external
        source += explicit
        let result = WorkingFile.linkingPaths(in: source, model: model)
        #expect(result.characters.elementsEqual(source.characters))
        #expect(result.runs.compactMap(\.link) == [
            URL(filePath: "/project/docs/設計.md"), URL(filePath: "/project/src/main.go"),
            URL(filePath: "/project/logs/server.log.1"), external
        ])
    }

    @Test func foldingKeepsTheFileAndItsSourceOnTheSameNavigationPath() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/workspace"
        let first = try #require(WorkingFile(path: "one.swift", model: model))
        let second = try #require(WorkingFile(path: "two.swift", model: model))
        let router = AppRouter()
        router.open(model.ref)
        let origin = ConversationPush.evidence(ref: model.ref, rowKey: "recorded-edit")
        router.push(origin)
        router.push(.document(first))
        router.allowsSideDocument = true
        #expect(router.sideDocument == first && router.conversationStack == [origin])
        router.push(.document(second))
        #expect(router.path == [origin, .document(second)])
        router.allowsSideDocument = false
        #expect(router.sideDocument == nil && router.conversationStack == [origin, .document(second)])
        router.conversationStack.removeLast()
        #expect(router.path == [origin])
        router.allowsSideDocument = true
        router.push(.document(first))
        router.open("local:another")
        #expect(router.sideDocument == nil && router.path.isEmpty)
    }

    @Test func aBinaryPreviewReportsTheWholeSizeOnlyWhenKnown() {
        var response = HubHTTPResponse(status: 200, body: Data([0, 1, 2]), mediaType: "application/octet-stream")
        #expect(WorkingFileContent(raw: response) == .binary(size: 3))
        response.truncated = true
        #expect(WorkingFileContent(raw: response) == .binary(size: nil))
        response.documentSize = 300_000
        #expect(WorkingFileContent(raw: response) == .binary(size: 300_000))
    }

    @Test func aProjectedFileVerifiesTheFetchedBytesAndRevisionAgainstItsHash() throws {
        let sha = "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
        let item = InputItem(
            type: "file", name: "x.txt", path: "/scratch/uploads/x.txt", metadata: ["size": "1", "sha": sha])
        var model = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        model.scratchDir = "/scratch"
        let file = try #require(WorkingFile(pendingFile: item, model: model))
        try file.verify(Data("x".utf8))
        #expect(try file.verify(HubHTTPResponse(status: 200, body: Data("x".utf8), mediaType: "text/plain")) == .verified)
        #expect(
            try file.verify(HubHTTPResponse(status: 200, body: Data("x".utf8), mediaType: "text/plain", revision: sha))
                == .verified)
        #expect(throws: WorkingFileError.contentMismatch) { try file.verify(Data("changed".utf8)) }
        #expect(throws: WorkingFileError.contentMismatch) {
            try file.verify(HubHTTPResponse(status: 200, body: Data("changed".utf8), mediaType: "text/plain"))
        }
        #expect(
            try file.verify(
                HubHTTPResponse(status: 200, body: Data("x".utf8), mediaType: "text/plain", truncated: true))
                == .unverified)
    }

    @Test func aLargeTruncatedPreviewWithoutRevisionIsUnverified() throws {
        let sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470"
        let item = InputItem(
            type: "file", name: "big.pdf", path: "/scratch/uploads/big.pdf",
            metadata: ["size": "17825792", "sha": sha])
        var model = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        model.scratchDir = "/scratch"
        let file = try #require(WorkingFile(pendingFile: item, model: model))
        let preview = HubHTTPResponse(
            status: 200, body: Data(repeating: 0x25, count: 512 * 1024), mediaType: "application/octet-stream",
            truncated: true)
        #expect(try file.verify(preview) == .unverified)
        #expect(WorkingFileContent(raw: preview) == .binary(size: nil))
        #expect(throws: WorkingFileError.contentMismatch) {
            try file.verify(
                HubHTTPResponse(
                    status: 200, body: Data("prefix".utf8), mediaType: "application/octet-stream", truncated: true,
                    revision: String(repeating: "0", count: 64)))
        }
    }

    @Test func aPathIsSpelledFromTheWorkingDirectoryOnlyWhenInsideIt() {
        func spelled(_ path: String, _ directory: String?) -> String {
            WorkingFile.pathFromWorkingDirectory(path, workingDirectory: directory)
        }
        #expect(spelled("/project/docs/a.md", "/project") == "docs/a.md")
        #expect(spelled("/project/docs/a.md", "/project/") == "docs/a.md")
        #expect(spelled("/project/docs/a.md", "/project//") == "docs/a.md")
        #expect(spelled("/project/docs/a.md", "/project/docs") == "a.md")
        #expect(spelled("/project/docs/a.md", "/project/./docs") == "a.md")
        #expect(spelled("/tmp/session/notes.md", "/project") == "/tmp/session/notes.md")
        #expect(spelled("/project", "/project") == "/project")
        #expect(spelled("/project/", "/project") == "/project/")
        #expect(spelled("docs/a.md", "/project") == "docs/a.md")
        for unhelpful in [nil, "", "/", "/proj", "relative/dir", "/project/../project"] {
            #expect(spelled("/project/docs/a.md", unhelpful) == "/project/docs/a.md")
        }
        #expect(spelled("relative/dir/a.md", "relative/dir") == "relative/dir/a.md")
    }

    @Test func aWorkingFileIsShownFromTheWorkingDirectory() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        let file = try #require(WorkingFile(path: "docs/retry-budget.md", model: model))
        for directory in [nil, "", "/", "/project", "/project/", "/project/docs", "/proj"] {
            #expect(file.shownPath(workingDirectory: directory)
                == WorkingFile.pathFromWorkingDirectory(file.path, workingDirectory: directory))
        }
    }

    @Test func pathsBindToTheSessionAndItsAdvertisedRoots() throws {
        var model = ThreadModel(ref: "remote-box:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        model.scratchDir = "/tmp/session"
        let path = try #require(WorkingFile(path: "./Sources/Foo.swift", model: model))
        #expect(path.ref == model.ref)
        #expect(path.path == "/project/Sources/Foo.swift")
        #expect(WorkingFile(path: "/tmp/session/image.png", model: model)?.previewAsImage == true)
        for rejected in ["/project-extra/Foo.swift", "../private", "/tmp/session/../other", "//server/path"] {
            #expect(WorkingFile(path: rejected, model: model) == nil)
        }
        let attachment = AttachedFile(name: "record.csv", path: "/staged/sha")
        #expect(WorkingFile(attachment: attachment, inherited: false, model: model)?.name == attachment.name)
        #expect(WorkingFile(attachment: attachment, inherited: true, model: model) == nil)
        let prose = AttributedString("Read (Sources/Foo.swift:12), then visit example.com/docs/index.html")
        let linked = WorkingFile.linkingPaths(in: prose, model: model)
        let urls = linked.runs.compactMap(\.link)
        #expect(urls == [URL(filePath: path.path)])
        #expect(WorkingFile(url: try #require(URL(string: "Sources/Foo.swift:19")), model: model) == path)
        #expect(WorkingFile(url: try #require(URL(string: "file:///project/a%2Fb")), model: model)?.path == "/project/a/b")
        #expect(WorkingFile(url: try #require(URL(string: "./a%2Fb")), model: model) == nil)
    }

    @Test func markdownLinksBindDecodedFilenamesAndProseKeepsTokenBoundaries() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/work/a"
        model.artifactsDir = "/out"
        func destination(_ href: String) throws -> String? {
            WorkingFile(url: try #require(URL(string: href)), model: model)?.path
        }
        #expect(try destination("./src/log%3A12?version=2") == "/work/a/src/log:12")
        #expect(try destination("file://localhost/out/a%20report.md") == "/out/a report.md")
        #expect(try destination("./src/log:12:4#section") == "/work/a/src/log")
        #expect(try destination("./src/%2e%2e/secret") == nil)
        var rendered = AttributedString("See “docs/設計.md:12”, [src/a.go][src/b.go] and docs/100%25#draft?.md. Ignore v1.2/docs/a.md and https://host/")
        var suffix = AttributedString("docs/not-a-file.md")
        suffix.inlinePresentationIntent = .stronglyEmphasized
        rendered += suffix
        rendered += AttributedString(" or ")
        var command = AttributedString("cat docs/not-a-file.md")
        command.inlinePresentationIntent = .code
        rendered += command
        let enhanced = WorkingFile.linkingPaths(in: rendered, model: model)
        #expect(enhanced.runs.compactMap(\.link).map { $0.path(percentEncoded: false) } == [
            "/work/a/docs/設計.md", "/work/a/src/a.go", "/work/a/src/b.go", "/work/a/docs/100%25#draft?.md"
        ])
    }

    /// Find marks part of a path with a ground before links are resolved.
    @Test func aPathMarkedInPartIsStillLinkedWholeAndKeepsItsMark() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        func linked(_ path: String, marking part: String, code: Bool) throws {
            var span = AttributedString(path)
            if code { span.inlinePresentationIntent = .code }
            var text = AttributedString("See ") + span + AttributedString(" now")
            let marked = try #require(text.range(of: part))
            text[marked][SearchMatchAttribute.self] = true
            let result = WorkingFile.linkingPaths(in: text, model: model)
            let whole = try #require(result.range(of: path))
            #expect(result[whole].runs.allSatisfy { $0.link == URL(filePath: "/project/" + path) })
            #expect(result.runs.filter { $0.link != nil }.map { String(result[$0.range].characters) }.joined() == path)
            #expect(result.runs.filter { $0[SearchMatchAttribute.self] == true }.map { String(result[$0.range].characters) } == [part])
        }
        for code in [true, false] {
            try linked("src/config.go", marking: "config", code: code)
            try linked("docs/config.md", marking: "config", code: code)
            try linked("docs/config.md", marking: "docs", code: code)
            try linked("docs/config.md", marking: ".md", code: code)
        }
    }

    @Test func aCodeSpanLinksOnlyWhenItNamesAFileWithAnExtension() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        func codeSpan(_ name: String) -> AttributedString {
            var span = AttributedString(name)
            span.inlinePresentationIntent = .code
            return AttributedString("See ") + span + AttributedString(".")
        }
        for file in ["docs/retry-budget.md", "README.md","cmd/main.go", "dist/archive.7z", "src/main.c++"] {
            #expect(WorkingFile.linkingPaths(in: codeSpan(file), model: model).runs.contains { $0.link != nil })
        }
        let prose = WorkingFile.linkingPaths(in: AttributedString("Tail logs/server.log.1 for it."), model: model)
        #expect(prose.runs.contains { $0.link != nil })
        for notFile in ["lunaroute/deepseek-4.1-flash", "anthropic/claude-3.5-sonnet", "z-ai/glm-4.6v","cmd/evener-hub", "ios/Makefile"] {
            #expect(WorkingFile.linkingPaths(in: codeSpan(notFile), model: model).runs.allSatisfy { $0.link == nil })
        }
    }

    @Test func theWorkingFileReadsAndExportsThroughItsOwningHub() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        try await settled("the thread's roots load") { scope.thread.model != nil }
        let model = try #require(scope.thread.model)
        let file = try #require(WorkingFile(path: "internal/dispatch/retry.go", model: model))
        let preview = try await scope.preview(file)
        guard case .text(let source, false) = preview.content else {
            Issue.record("Expected a complete text preview")
            return
        }
        let destination = FileManager.default.temporaryDirectory.appending(component: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: destination) }
        try await scope.export(file, to: destination)
        #expect(try Data(contentsOf: destination) == Data(source.utf8))
        let other = hub.open(DemoHub.ref(of: .long))
        await #expect(throws: WorkingFileError.sessionChanged) { try await other.scope.preview(file) }
    }

    @Test func theDemosReadImageOpensFromItsWorkingFileLink() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let session = DemoWorld.sessionID(title: "Profile launch time on older devices", in: DemoProjects.tidewater)
        harness.app.router.open("\(DemoValue.localSource):\(session)")
        let scope = try #require(hub.conversation)
        try await settled("the thread's roots load") { scope.thread.model != nil }
        let model = try #require(scope.thread.model)
        let file = try #require(WorkingFile(path: "Tidewater/Docs/launch-trace.png", model: model))
        let preview = try await scope.preview(file)
        guard case .image(let data) = preview.content else {
            Issue.record("Expected an image")
            return
        }
        #expect(!data.isEmpty)
    }

    @Test(arguments: [
        ("worker-east", 501, "remote session not supported\n", WorkingFileError.exportNeedsHostUpdate("Test hub")),
        ("worker-east", 501, "remote document unavailable\n", .exportNeedsHostUpdate("worker-east")),
        ("worker-east", 501, "", .exportUpdateTargetUnknown(hub: "Test hub", host: "worker-east")),
        ("worker-east", 501, "Unsupported by gateway", .exportUpdateTargetUnknown(hub: "Test hub", host: "worker-east")),
        ("local", 501, "", .exportNeedsHostUpdate("Test hub")),
        ("worker-east", 403, "remote document unavailable\n", .refused(403)),
        ("worker-east", 404, "", .refused(404)),
        ("worker-east", 503, "remote document unavailable\n", .refused(503))
    ])
    func exportRefusalKeepsThePreviewAndIdentifiesTheUpdateTarget(
        _ host: String, _ status: Int, _ body: String, _ expected: WorkingFileError
    ) async throws {
        let ref = "\(host):task"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.cwd = "/project"
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ], http: PreviewOnlyHTTP(exportStatus: status, exportBody: body))
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the remote working directory is known") { scope.thread.model?.cwd == "/project" }
        let model = try #require(scope.thread.model)
        let file = try #require(WorkingFile(path: "readme.txt", model: model))
        let content = try await scope.preview(file)
        #expect(content.content == .text("preview", truncated: false))
        let destination = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: destination) }
        await #expect(throws: expected) { try await scope.export(file, to: destination) }
        #expect(!FileManager.default.fileExists(atPath: destination.path))
        #expect(try await scope.preview(file) == content)
        await wire.close()
    }

    @Test func exportRefusalNamesTheHubAsItIsCalledNow() async throws {
        let ref = "local:task"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.cwd = "/project"
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ], http: PreviewOnlyHTTP(exportStatus: 501, exportBody: ""))
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the working directory is known") { scope.thread.model?.cwd == "/project" }
        let model = try #require(scope.thread.model)
        let file = try #require(WorkingFile(path: "readme.txt", model: model))
        hub.hub = try SavedHub(id: hub.hub.id, name: "Attic", credential: hub.hub.credential)

        await #expect(throws: WorkingFileError.exportNeedsHostUpdate("Attic")) {
            try await scope.export(file, to: FileManager.default.temporaryDirectory.appending(path: UUID().uuidString))
        }
        await wire.close()
    }

    @Test func exportVerifiesTheDownloadedBytesAgainstItsExpectedSha() async throws {
        let ref = "local:task"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.cwd = "/project"
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ], http: PreviewOnlyHTTP(exportStatus: 200, exportBody: "preview"))
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the remote working directory is known") { scope.thread.model?.cwd == "/project" }
        let model = try #require(scope.thread.model)
        let item = InputItem(
            type: "file", name: "note.txt", path: "/project/note.txt",
            metadata: ["size": "7", "sha": "0000000000000000000000000000000000000000000000000000000000000000"])
        let file = try #require(WorkingFile(pendingFile: item, model: model))
        let destination = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: destination) }
        await #expect(throws: WorkingFileError.contentMismatch) {
            try await scope.export(file, to: destination)
        }
        #expect(!FileManager.default.fileExists(atPath: destination.path))
        await wire.close()
    }
}

private struct PreviewOnlyHTTP: HubHTTPClient {
    let exportStatus: Int
    let exportBody: String

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        let query = URLComponents(url: request.url, resolvingAgainstBaseURL: false)?.queryItems
        if query?.contains(URLQueryItem(name: "format", value: "download")) == true {
            return HubHTTPResponse(status: exportStatus, body: Data(exportBody.utf8))
        }
        return HubHTTPResponse(status: 200, body: Data("preview".utf8), mediaType: "text/plain")
    }
}
