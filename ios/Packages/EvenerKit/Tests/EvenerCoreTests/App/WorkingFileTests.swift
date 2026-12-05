import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

@MainActor
struct WorkingFileTests {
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

    @Test func theWorkingFileReadsAndExportsThroughItsOwningHub() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        try await settled("the thread's roots load") { scope.thread.model != nil }
        let model = try #require(scope.thread.model)
        let file = try #require(WorkingFile(path: "internal/dispatch/retry.go", model: model))
        let content = try await scope.preview(file)
        guard case .text(let source, false) = content else { Issue.record("Expected a complete text preview"); return }
        let destination = FileManager.default.temporaryDirectory.appending(component: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: destination) }
        try await scope.export(file, to: destination)
        #expect(try Data(contentsOf: destination) == Data(source.utf8))
        let other = hub.open(DemoHub.ref(of: .long))
        await #expect(throws: WorkingFileError.sessionChanged) { try await other.scope.preview(file) }
    }
}
