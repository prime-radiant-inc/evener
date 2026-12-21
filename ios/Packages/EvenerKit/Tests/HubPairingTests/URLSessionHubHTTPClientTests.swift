import Foundation
import Testing
@testable import HubPairing

private let docPreviewRevision = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

/// Answers by host, so each test picks its scenario through the URL and the
/// stub needs no shared state:
/// - echo.test: 200 with JSON describing the request it received.
/// - status.test: the status in the path (/503), with a body.
/// - chunks.test: 200 with 100 chunks of 1 KiB.
/// - redirect.test: 302 to echo.test.
/// - cookie.test: 200 that sets a cookie.
/// - doc.test: 200 with the strong ETag and truncation headers /doc/file sends for a capped preview.
final class StubHubProtocol: URLProtocol {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        guard let url = request.url, let host = url.host() else { return }
        func respond(_ status: Int, headers: [String: String] = [:], chunks: [Data]) {
            let response = HTTPURLResponse(url: url, statusCode: status, httpVersion: "HTTP/1.1", headerFields: headers)!
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            for chunk in chunks { client?.urlProtocol(self, didLoad: chunk) }
            client?.urlProtocolDidFinishLoading(self)
        }
        switch host {
        case "echo.test":
            var body = request.httpBody ?? Data()
            if let stream = request.httpBodyStream {
                stream.open()
                var buffer = [UInt8](repeating: 0, count: 4096)
                while stream.hasBytesAvailable {
                    let read = stream.read(&buffer, maxLength: buffer.count)
                    if read <= 0 { break }
                    body.append(contentsOf: buffer[..<read])
                }
                stream.close()
            }
            let echo: [String: Any] = [
                "method": request.httpMethod ?? "",
                "headers": request.allHTTPHeaderFields ?? [:],
                "body": String(decoding: body, as: UTF8.self),
            ]
            respond(200, chunks: [try! JSONSerialization.data(withJSONObject: echo)])
        case "status.test":
            respond(Int(url.lastPathComponent)!, chunks: [Data("refused".utf8)])
        case "large-refusal.test":
            respond(501, chunks: [Data(repeating: 0x61, count: 4096)])
        case "chunks.test":
            respond(200, chunks: Array(repeating: Data(repeating: 0x20, count: 1024), count: 100))
        case "redirect.test":
            let target = URL(string: "http://echo.test/")!
            let redirect = HTTPURLResponse(url: url, statusCode: 302, httpVersion: "HTTP/1.1", headerFields: ["Location": target.absoluteString])!
            client?.urlProtocol(self, wasRedirectedTo: URLRequest(url: target), redirectResponse: redirect)
            respond(302, headers: ["Location": target.absoluteString], chunks: [])
        case "cookie.test":
            respond(200, headers: ["Set-Cookie": "evener_hub_auth=leak; Path=/"], chunks: [Data("{}".utf8)])
        case "doc.test":
            respond(
                200,
                headers: [
                    "Content-Type": "text/plain; charset=utf-8",
                    "ETag": "\"\(docPreviewRevision)\"",
                    "X-Doc-Truncated": "true",
                    "X-Doc-Total-Size": "1048576",
                ],
                chunks: [Data(repeating: 0x61, count: 1024)]
            )
        default:
            client?.urlProtocol(self, didFailWithError: URLError(.cannotFindHost))
        }
    }

    override func stopLoading() {}
}

@Suite struct URLSessionHubHTTPClientTests {
    private let client: URLSessionHubHTTPClient = {
        let configuration = URLSessionHubHTTPClient.configuration()
        configuration.protocolClasses = [StubHubProtocol.self]
        return URLSessionHubHTTPClient(configuration: configuration)
    }()

    @Test func sendsTheRequestAsGivenWithNoOriginOrCookies() async throws {
        let request = HubHTTPRequest(
            method: .post, url: URL(string: "http://echo.test/api/device-pairing")!,
            headers: ["Content-Type": "application/json"], body: Data(#"{"a":1}"#.utf8))
        let response = try await client.send(request, responseLimit: 4096)
        #expect(response.status == 200)
        let echo = try #require(try JSONSerialization.jsonObject(with: response.body) as? [String: Any])
        #expect(echo["method"] as? String == "POST")
        #expect(echo["body"] as? String == #"{"a":1}"#)
        let headers = try #require(echo["headers"] as? [String: String])
        #expect(headers["Content-Type"] == "application/json")
        #expect(!headers.keys.contains { ["origin", "cookie", "authorization"].contains($0.lowercased()) })
    }

    @Test func readsNoBodyFromAnUnsuccessfulReply() async throws {
        let response = try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://status.test/429")!), responseLimit: 4096)
        #expect(response.status == 429)
        #expect(response.body.isEmpty)
    }

    @Test(arguments: [
        ("http://status.test/501", 501, Data("refused".utf8)),
        ("http://large-refusal.test/", 501, Data()),
        ("http://status.test/403", 403, Data())
    ])
    func fileDownloadsKeepOnlyShortUnsupportedResponsesAndLeaveTheFileUntouched(
        _ url: String, _ status: Int, _ expected: Data
    ) async throws {
        let destination = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try Data([42]).write(to: destination)
        defer { try? FileManager.default.removeItem(at: destination) }
        let response = try await client.download(.init(method: .get, url: #require(URL(string: url))), to: destination)
        #expect(response.status == status)
        #expect(response.body == expected)
        #expect(try Data(contentsOf: destination) == Data([42]))
    }

    @Test func stopsReadingAnOversizedReply() async {
        await #expect(throws: HubHTTPError.responseTooLarge) {
            try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://chunks.test/")!), responseLimit: 4096)
        }
    }

    @Test func doesNotFollowRedirects() async throws {
        let response = try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://redirect.test/")!), responseLimit: 4096)
        #expect(response.status == 302)
    }

    @Test func keepsNoCookies() async throws {
        _ = try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://cookie.test/")!), responseLimit: 4096)
        let echo = try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://echo.test/")!), responseLimit: 4096)
        let headers = try #require((try JSONSerialization.jsonObject(with: echo.body) as? [String: Any])?["headers"] as? [String: String])
        #expect(!headers.keys.contains { $0.lowercased() == "cookie" })
    }

    @Test func preservesADocPreviewsStrongETagAlongsideItsTruncationHeaders() async throws {
        let url = URL(string: "http://doc.test/doc/file?session=s&path=notes.txt&format=raw")!
        let response = try await client.send(HubHTTPRequest(method: .get, url: url), responseLimit: 4096)
        #expect(response.status == 200)
        #expect(response.truncated)
        #expect(response.documentSize == 1_048_576)
        #expect(response.revision == docPreviewRevision)
    }

    @Test func reportsATransportFailure() async {
        await #expect(throws: HubHTTPError.unreachable) {
            try await client.send(HubHTTPRequest(method: .get, url: URL(string: "http://nowhere.test/")!), responseLimit: 4096)
        }
    }

    @Test func boundsTheWholeRequestInTime() {
        let configuration = URLSessionHubHTTPClient.configuration()
        #expect(configuration.timeoutIntervalForResource == 10)
        #expect(configuration.httpCookieStorage == nil)
        #expect(configuration.urlCache == nil)
        #expect(configuration.httpShouldSetCookies == false)
    }
}
