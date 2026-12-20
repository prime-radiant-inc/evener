import Foundation
import Testing
@testable import EvenerCore

@MainActor
struct SessionLinkDestinationTests {
    private func model() -> ThreadModel {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        return model
    }

    private func destination(_ address: String) throws -> SessionLinkDestination? {
        SessionLinkDestination(try #require(URL(string: address)), model: model())
    }

    @Test func aPlaceInTheSessionOpensInsideEvener() throws {
        #expect(try destination("task:3") == .entity(.task(3)))
    }

    @Test func aWebAddressLeavesEvener() throws {
        #expect(try destination("https://example.com/page") == .outside)
        #expect(try destination("http://example.com") == .outside)
    }

    @Test func theWorkingDirectoryItselfOpensNothing() throws {
        #expect(try destination("file:///project") == nil)
        #expect(try destination("file:///project/") == nil)
    }

    @Test func aFileInsideTheWorkingDirectoryOpensInsideEvener() throws {
        let file = try #require(WorkingFile(path: "/project/Sources/Foo.swift", model: model()))
        #expect(try destination("file:///project/Sources/Foo.swift") == .file(file))
    }

    @Test func aRelativeAddressResolvesAgainstTheWorkingDirectory() throws {
        let file = try #require(WorkingFile(path: "/project/Sources/Foo.swift", model: model()))
        #expect(try destination("Sources/Foo.swift") == .file(file))
        #expect(try destination("Sources/Foo.swift") == destination("file:///project/Sources/Foo.swift"))
    }

    @Test func aFileOutsideTheSessionOpensNothing() throws {
        #expect(try destination("file:///etc/passwd") == nil)
    }

    @Test func withoutAThreadOnlyAnEntityOrAnOutsideAddressOpens() throws {
        #expect(SessionLinkDestination(try #require(URL(string: "file:///project/a.swift")), model: nil) == nil)
        #expect(SessionLinkDestination(try #require(URL(string: "https://example.com")), model: nil) == .outside)
        #expect(SessionLinkDestination(try #require(URL(string: "task:3")), model: nil) == .entity(.task(3)))
    }
}
