import Foundation
import Testing
@testable import HubPairing

/// One entry of the literal origin corpus the Go hub and the TypeScript
/// client share, testdata/hubendpoint/origins.json.
struct OriginCorpusCase: Decodable, CustomTestStringConvertible, Sendable {
    struct Failure: Decodable, Sendable {
        let code: String
    }
    let name: String
    let raw: String
    let origin: String?
    let rpcURL: String?
    let hostname: String?
    let port: UInt16?
    let error: Failure?

    enum CodingKeys: String, CodingKey {
        case name, raw, origin, hostname, port, error
        case rpcURL = "rpc_url"
    }

    var testDescription: String { name }

    /// Read from the repository rather than copied, so the corpus cannot drift
    /// from the one the hub and the TypeScript client test against.
    static let all: [OriginCorpusCase] = {
        let url = repositoryRoot.appending(path: "testdata/hubendpoint/origins.json")
        // A missing corpus must fail loudly, not run zero cases.
        let data = try! Data(contentsOf: url)
        return try! JSONDecoder().decode([OriginCorpusCase].self, from: data)
    }()
}

let repositoryRoot = URL(fileURLWithPath: #filePath)
    .deletingLastPathComponent() // HubPairingTests
    .deletingLastPathComponent() // Tests
    .deletingLastPathComponent() // EvenerKit
    .deletingLastPathComponent() // Packages
    .deletingLastPathComponent() // ios
    .deletingLastPathComponent()

@Suite struct HubOriginTests {
    @Test func theSharedCorpusIsPresent() {
        #expect(OriginCorpusCase.all.count > 30)
    }

    @Test(arguments: OriginCorpusCase.all)
    func followsTheSharedCorpus(_ entry: OriginCorpusCase) throws {
        if let failure = entry.error {
            #expect(throws: HubOriginError(rawValue: failure.code)!) {
                try HubOrigin(entry.raw)
            }
            return
        }
        let origin = try HubOrigin(entry.raw)
        #expect(origin.serialized == entry.origin)
        #expect(origin.webSocketURL.absoluteString == entry.rpcURL)
        #expect(origin.host == entry.hostname)
        #expect(origin.port == entry.port)
        // The canonical form is a fixed point.
        #expect(try HubOrigin(origin.serialized) == origin)
    }

    @Test(arguments: [
        "http://hub.example:9180/prefix/",
        "http://hub.example/%2e",
        "http://[::1",
        "http://[::1]x",
        "http://[hub]",
        "http://[]",
        "http://:9180",
        "http://a:b:c",
        "http://hub%zz.test",
        "http://hub%2f.test",
        "http://hub%25.test",
        "http://hub<.test",
        "http://hub^.test",
        "http://＜.test",
        "http://ü%2fx.test",
        "http://ü%3fx.test",
        "http://ü%40x.test",
        "http://hub|.test",
        "http://a\u{200D}b.test",
        "http://１２７.０.０.１.",
        "http://0x7f.0.0.1",
        "http://08.1.2.3",
        "http://1.2.3.256",
        "http://hub.0x",
        "http://[::ffff:0:0]",
        "http://[::]",
        "http://[fe80::1%eth0]",
        "http://\u{00A0}hub.test",
        "http://hub.test\u{2028}",
        // Fullwidth delimiters map to ASCII ones under UTS 46.
        "http://ü：9180",
        "http://ｈｕｂ：9180",
        "http://ü／x",
        "http://ü＠x",
        "http://ü？x",
        "http://ü＃x",
        "http://ü＼x",
        // A WHATWG parser refuses a leading zero in embedded IPv4; inet_pton
        // does not.
        "http://[::1.2.3.04]",
        "http://[::01.2.3.4]",
        "http://[::ffff:1.02.3.4]",
    ])
    func refusesWhatTheReferencesRefuse(_ raw: String) {
        #expect(throws: HubOriginError.self) { try HubOrigin(raw) }
    }

    /// The Go and TypeScript parsers find delimiters by code point, so a
    /// combining mark after one does not hide it.
    @Test(arguments: [
        ("http://hub.test?\u{301}", HubOriginError.query),
        ("http://hub.test#\u{301}", .fragment),
        ("http://hub.test/\u{301}", .path),
        ("http://a@\u{301}b", .userinfo),
        ("http://hub.test:\u{301}9", .port),
        ("http://hub\\\u{301}x", .path),
        ("http://[\u{301}::1]:x", .port),
        ("http://[::1]\u{301}:80", .host),
        ("http://[fe80::1%\u{301}eth0]", .scopedHost),
    ])
    func findsDelimitersByCodePoint(_ raw: String, _ code: HubOriginError) {
        #expect(throws: code) { try HubOrigin(raw) }
    }

    @Test(arguments: [
        ("http://hub_name.test", "http://hub_name.test"),
        ("http://[::ffff:192.0.2.1]", "http://[::ffff:c000:201]"),
        ("http://[2001:db8:0:0:1:0:0:1]", "http://[2001:db8::1:0:0:1]"),
        ("http://[2001:db8:0:1:1:1:1:1]", "http://[2001:db8:0:1:1:1:1:1]"),
        ("http://[0:0:0:0:0:0:0:1]", "http://[::1]"),
        ("http://[1:0:0:0:0:0:0:0]", "http://[1::]"),
        ("http://[::1.2.3.4]", "http://[::102:304]"),
        ("HTTP://Hub.Test:0080", "http://hub.test"),
        ("http://例え.テスト:1", "http://xn--r8jz45g.xn--zckzah:1"),
        ("http://ＥＸＡＭＰＬＥ.test", "http://example.test"),
        ("http://faß.de", "http://xn--fa-hia.de"),
        ("http://a..b", "http://a..b"),
        ("http://hub%41.test", "http://huba.test"),
        ("http://ü.ex%41mple", "http://xn--tda.example"),
        ("http://XN--BCHER-KVA.example", "http://xn--bcher-kva.example"),
        ("http://hub!.test", "http://hub!.test"),
        ("http://-hub.test", "http://-hub.test"),
    ])
    func canonicalizesAsTheBrowserDoes(_ raw: String, _ expected: String) throws {
        #expect(try HubOrigin(raw).serialized == expected)
    }

    @Test func buildsHubURLsFromTheOrigin() throws {
        let origin = try HubOrigin("https://[fd7a:115c:a1e0::1]:9180")
        #expect(origin.url(path: "/api/health").absoluteString == "https://[fd7a:115c:a1e0::1]:9180/api/health")
        #expect(try HubOrigin("http://example.test.").url(path: "/api/device-pairing").absoluteString
            == "http://example.test./api/device-pairing")
    }

    @Test func escapesPathsSoTheHubReadsTheSamePath() throws {
        let origin = try HubOrigin("https://hub.test")
        let path = "/s/my session/images/a?b#c%20d+e"
        let url = origin.url(path: path)
        #expect(url.absoluteString == "https://hub.test/s/my%20session/images/a%3Fb%23c%2520d%2Be")
        #expect(url.path(percentEncoded: false) == path)
        #expect(url.query == nil)
        #expect(url.fragment == nil)
    }

    @Test func escapesQueryValuesTheWayGoReadsThem() throws {
        let origin = try HubOrigin("http://127.0.0.1:9180")
        let values = ["a b", "a+b", "x&y=z", "100%", "ü/é", "line\nbreak", "#frag", "?", ""]
        let url = origin.url(path: "/doc/file", query: values.enumerated().map { ("k\($0.offset)", $0.element) })
        let pairs = goParseQuery(try #require(url.query(percentEncoded: true)))
        #expect(pairs.map(\.value) == values)
        #expect(pairs.map(\.name) == values.indices.map { "k\($0)" })
        #expect(url.path(percentEncoded: false) == "/doc/file")
        #expect(origin.url(path: "/doc/image", query: [("path", "a+b c")]).query(percentEncoded: true) == "path=a%2Bb%20c")
    }

    @Test func neverTrapsOnAnyCharacter() throws {
        let origin = try HubOrigin("https://[fd7a:115c:a1e0::1]:9180")
        var scalars = (0...0x7F).compactMap(Unicode.Scalar.init)
        scalars += ["\u{A0}", "\u{FEFF}", "\u{202E}", "ü", "你", "🙂", "\u{10FFFF}"]
        for scalar in scalars {
            let text = "a\(Character(scalar))b"
            let url = origin.url(path: "/" + text, query: [(text, text)])
            #expect(url.path(percentEncoded: false) == "/" + text, "path for U+\(String(scalar.value, radix: 16))")
            let query = try #require(url.query(percentEncoded: true))
            let pair = try #require(goParseQuery(query).first)
            #expect(pair.name == text && pair.value == text, "query for U+\(String(scalar.value, radix: 16))")
            #expect(url.host() == "fd7a:115c:a1e0::1")
            #expect(url.port == 9180)
        }
    }

    @Test func aPathWithoutALeadingSlashStaysOnTheHub() throws {
        let origin = try HubOrigin("https://hub.test")
        #expect(origin.url(path: "").absoluteString == "https://hub.test/")
        #expect(origin.url(path: "@evil.test/x").host() == "hub.test")
        #expect(origin.url(path: "//evil.test/x").host() == "hub.test")
    }

    @Test func recognizesLocalNetworkOrigins() throws {
        let local = [
            "http://localhost:9180",
            "http://127.0.0.1:9180",
            "http://10.0.2.2:9180",
            "http://172.16.0.1",
            "http://192.168.1.20:9180",
            "http://169.254.10.1",
            "http://100.64.1.2:9180",
            "http://100.127.255.254",
            "http://magic-kingdom:9180",
            "http://printer.local",
            "http://hub.tailnet.ts.net",
            "http://hub.tailnet.ts.net.:9180",
            "http://printer.local.:9180",
            "http://localhost.:9180",
            "http://home.arpa:9180",
            "http://studio.home.arpa:9180",
            "http://studio.home.arpa.:9180",
            "http://192.168.1.20.:9180",
            "http://[::1]:9180",
            "http://[fd7a:115c:a1e0::1]:9180",
            "http://[fe80::1]:9180",
            "http://[::ffff:127.0.0.1]:9180",
        ]
        for raw in local {
            #expect(try HubOrigin(raw).isLocal, "expected local: \(raw)")
        }
        let remote = [
            "http://hub.example",
            "https://hub.example",
            "http://8.8.8.8",
            "http://100.128.0.1",
            "http://172.32.0.1",
            "http://[2606:4700:4700::1111]",
            "http://[::ffff:8.8.8.8]",
            "http://myhost.:9180",
        ]
        for raw in remote {
            #expect(try !HubOrigin(raw).isLocal, "expected remote: \(raw)")
        }
    }

    @Test func permitsACredentialOnlyOnHTTPSOrALocalOrigin() throws {
        #expect(try HubOrigin("https://hub.example").permitsCleartext)
        #expect(try HubOrigin("http://192.168.1.20:9180").permitsCleartext)
        #expect(try !HubOrigin("http://hub.example").permitsCleartext)
    }

    @Test func errorsNeverEchoTheInput() {
        for raw in ["https://agent:secret-value@example.test", "http://hub.test?token=secret-value"] {
            do {
                _ = try HubOrigin(raw)
                Issue.record("accepted \(raw)")
            } catch {
                #expect(!String(describing: error).contains("secret-value"))
                #expect(!error.localizedDescription.contains("secret-value"))
            }
        }
    }
}

/// Reads a query the way Go's url.ParseQuery does: pairs split on "&", name
/// and value on the first "=", "+" read as a space, then percent-decoding.
private func goParseQuery(_ query: String) -> [(name: String, value: String)] {
    func unescape(_ text: Substring) -> String {
        let spaced = text.replacingOccurrences(of: "+", with: " ")
        return spaced.removingPercentEncoding ?? "<invalid escape: \(text)>"
    }
    return query.split(separator: "&", omittingEmptySubsequences: true).map { pair in
        let parts = pair.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
        return (unescape(parts[0]), parts.count > 1 ? unescape(parts[1]) : "")
    }
}
