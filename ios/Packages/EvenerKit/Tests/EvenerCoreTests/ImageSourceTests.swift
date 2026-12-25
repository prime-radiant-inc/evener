import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

@Suite struct ItemImageSourceTests {
    private let sha = String(repeating: "ab", count: 32)
    private let bytes = Data([0x89, 0x50, 0x4E, 0x47])

    private func inputSrc(_ image: InputItem, route: String? = "sess_1") -> String? {
        ItemImage.inputImages([image], imageSessionRoute: route)?.first?.src
    }

    @Test func inputPrefersTheURL() {
        let image = InputItem(
            url: "/s/sess_1/images/\(sha)", mediaType: "image/png", data: bytes, name: "n.png", path: "/p/n.png",
            metadata: ["sha": sha])
        #expect(inputSrc(image) == "/s/sess_1/images/\(sha)")
    }

    @Test func inputThenTheInlineBytes() {
        let image = InputItem(mediaType: "image/png", data: bytes, name: "n.png", path: "/p/n.png", metadata: ["sha": sha])
        #expect(inputSrc(image) == "data:image/png;base64,\(bytes.base64EncodedString())")
    }

    @Test func inputBytesNeedAMediaType() {
        let image = InputItem(data: bytes, name: "n.png", metadata: ["sha": sha])
        #expect(inputSrc(image) == "/s/sess_1/images/\(sha)")
    }

    @Test func inputThenTheShaRouteWhenTheSessionIsKnown() {
        let image = InputItem(name: "n.png", path: "/p/n.png", metadata: ["sha": sha])
        #expect(inputSrc(image) == "/s/sess_1/images/\(sha)")
        #expect(inputSrc(image, route: nil) == "/p/n.png")
        #expect(inputSrc(image, route: "") == "/p/n.png")
    }

    @Test func theShaMustBe64LowercaseHexDigits() {
        for bad in [sha.uppercased(), String(sha.dropLast()), sha + "0", String(repeating: "g", count: 64), ""] {
            let image = InputItem(name: "n.png", path: "/p/n.png", metadata: ["sha": bad])
            #expect(inputSrc(image) == "/p/n.png")
        }
    }

    @Test func inputThenThePathThenTheNameThenNothing() {
        #expect(inputSrc(InputItem(name: "n.png", path: "/p/n.png")) == "/p/n.png")
        #expect(inputSrc(InputItem(name: "n.png")) == "n.png")
        #expect(inputSrc(InputItem(type: "input_audio", mediaType: "audio/wav")) == "")
    }

    @Test func inputKeepsTheNameAndPathBesideTheSource() {
        let image = ItemImage.inputImages([InputItem(url: "https://x/y.png", name: "y.png", path: "/p/y.png")], imageSessionRoute: nil)
        #expect(image == [ItemImage(src: "https://x/y.png", name: "y.png", path: "/p/y.png")])
    }

    @Test func anEmptyInputListSaysNothing() {
        #expect(ItemImage.inputImages([], imageSessionRoute: "sess_1") == nil)
    }

    @Test func outputPrefersURLThenPathThenNameThenSource() {
        func src(_ image: OutputImage) -> String? { ItemImage.outputImages([image])?.first?.src }
        #expect(src(OutputImage(source: "tool", name: "n", url: "/u", path: "/p")) == "/u")
        #expect(src(OutputImage(source: "tool", name: "n", path: "/p")) == "/p")
        #expect(src(OutputImage(source: "tool", name: "n")) == "n")
        #expect(src(OutputImage(source: "tool")) == "tool")
        #expect(ItemImage.outputImages([OutputImage(source: "read_file", name: "n", path: "/p")])
            == [ItemImage(src: "/p", name: "n", path: "/p", source: "read_file")])
    }

    @Test func outputDistinguishesNoneFromRemoved() {
        #expect(ItemImage.outputImages(nil) == nil)
        #expect(ItemImage.outputImages([]) == [])
        let none = ItemModel(wire: ThreadItem(type: "commandExecution", id: "a"))
        #expect(none.outputImages == nil)
        let removed = ItemModel(wire: ThreadItem(type: "commandExecution", id: "a", outputImages: []))
        #expect(removed.outputImages == [])
    }

    @Test func theSessionRouteIsEscapedAndNeverHoldsASlash() {
        #expect(ItemImage.sessionRoute(forSessionId: "sess_01JX") == "sess_01JX")
        #expect(ItemImage.sessionRoute(forSessionId: "a b+c") == "a%20b%2Bc")
        #expect(ItemImage.sessionRoute(forSessionId: "") == nil)
        #expect(ItemImage.sessionRoute(forSessionId: "a/b") == nil)
    }

    @Test func theImageSessionIsTheTrimmedSessionIdElseTheThreadId() {
        #expect(imageSessionId(of: WireThread(id: "thr", sessionId: " sess ")) == "sess")
        #expect(imageSessionId(of: WireThread(id: " thr ", sessionId: "  ")) == "thr")
        // Go's strings.TrimSpace, which the hub uses, trims line breaks too.
        #expect(imageSessionId(of: WireThread(id: "thr", sessionId: "\tsess\r\n")) == "sess")
        #expect(imageSessionId(of: WireThread(id: "\nthr\n", sessionId: "\n")) == "thr")
        var model = ThreadModel(ref: "local:stable", threadId: "thr", lastFrameAt: Date())
        #expect(model.imageSessionRoute == "thr")
        model.imageSessionId = ""
        #expect(model.imageSessionRoute == nil)
    }
}

@Suite struct TranscriptImageSourceTests {
    private let origin = try! HubOrigin("https://hub.test:9180")

    @Test func aBase64ImageDataURIIsInline() {
        let bytes = Data([1, 2, 3, 250])
        let encoded = bytes.base64EncodedString()
        #expect(TranscriptImageSource(src: "data:image/png;base64,\(encoded)", hubOrigin: origin) == .inline(bytes))
        #expect(TranscriptImageSource(src: "DATA:Image/SVG+XML;BASE64,\(encoded)", hubOrigin: origin) == .inline(bytes))
    }

    @Test func otherDataURIsAreUnavailable() {
        for src in ["data:text/html;base64,PGI+", "data:image/png,raw", "data:image/;base64,AAAA", "data:image/png;base64,***"] {
            #expect(TranscriptImageSource(src: src, hubOrigin: origin) == .unavailable, "\(src)")
        }
    }

    @Test func emptyIsUnavailable() {
        #expect(TranscriptImageSource(src: "", hubOrigin: origin) == .unavailable)
    }

    @Test func aHubRelativeSourceResolvesAgainstTheOrigin() {
        let sha = String(repeating: "0", count: 64)
        #expect(TranscriptImageSource(src: "/s/sess/images/\(sha)", hubOrigin: origin)
            == .remote(URL(string: "https://hub.test:9180/s/sess/images/\(sha)")!))
        guard case .remote(let url) = TranscriptImageSource(src: "/Users/me/shot 1.png", hubOrigin: origin) else {
            Issue.record("a path with a space did not resolve")
            return
        }
        #expect(url.host() == "hub.test")
        #expect(url.path(percentEncoded: false) == "/Users/me/shot 1.png")
        guard case .remote(let named) = TranscriptImageSource(src: "shot.png", hubOrigin: origin) else {
            Issue.record("a bare name did not resolve")
            return
        }
        #expect(named.absoluteString == "https://hub.test:9180/shot.png")
    }

    @Test func anAbsoluteHTTPSourceStaysWhereItPoints() {
        #expect(TranscriptImageSource(src: "http://cdn.test/a.png", hubOrigin: origin)
            == .remote(URL(string: "http://cdn.test/a.png")!))
    }

    @Test func otherSchemesAndUserInfoAreUnavailable() {
        for src in ["file:///etc/passwd", "ftp://hub.test/a.png", "javascript:alert(1)", "https://u:p@hub.test:9180/a.png", "https://u@cdn.test/a.png"] {
            #expect(TranscriptImageSource(src: src, hubOrigin: origin) == .unavailable, "\(src)")
        }
    }
}

/// What a read of an image says when it gets none: that this answer stands,
/// or that a later read may bring the image.
@MainActor
struct HubImageReadTests {
    private struct Answering: HubHTTPClient {
        let status: Int

        func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
            HubHTTPResponse(status: status, body: Data([1]))
        }
    }

    private func read(answering status: Int) async throws -> Data {
        let wire = try BoardHarness(http: Answering(status: status))
        let storage = InMemoryPersistence()
        let hub = HubScope(
            hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
            settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        return try await hub.imageData(src: "/s/worker:task/images/\(String(repeating: "ab", count: 32))")
    }

    /// A hub answers 503 while the session's machine is away, and a proxy 502
    /// or 504 while the hub is.
    @Test(arguments: [500, 502, 503, 504])
    func aServerThatCannotAnswerNowIsAskedAgain(_ status: Int) async throws {
        await #expect(throws: TranscriptImageError.unreachable) { try await read(answering: status) }
    }

    @Test(arguments: [400, 403, 404])
    func aRefusalStands(_ status: Int) async throws {
        await #expect(throws: TranscriptImageError.refused(status: status)) { try await read(answering: status) }
        #expect(try await read(answering: 200) == Data([1]))
    }
}
