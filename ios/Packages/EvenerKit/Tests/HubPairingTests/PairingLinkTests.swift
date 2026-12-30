import Foundation
import Testing
@testable import HubPairing

/// Cases from mobile-native/src/connection.test.ts, which tests the reference
/// parser, parsePairingURL, plus the browser path rules that parser relies on.
@Suite struct PairingLinkTests {
    @Test func readsAnEscapedToken() throws {
        let link = try HubCredential(pairingLink: "https://hub.example:9443/auth/a%26b%23c%25ile")
        #expect(link.origin == (try HubOrigin("https://hub.example:9443")))
        #expect(link.token == "a&b#c%ile")
    }

    @Test(arguments: [
        ("http://Hub.Example:80/auth/t0k3n", "http://hub.example", "t0k3n"),
        ("http://[::ffff:127.0.0.1]:9180/auth/x", "http://[::ffff:7f00:1]:9180", "x"),
        ("https://hub.example/auth/a%2Fb", "https://hub.example", "a/b"),
        ("https://hub.example/auth/a|b;c[d]~!$&()*+,=:@e", "https://hub.example", "a|b;c[d]~!$&()*+,=:@e"),
        ("https://hub.example/auth/%C3%A9", "https://hub.example", "é"),
    ])
    func readsTheOriginAndToken(_ text: String, _ origin: String, _ token: String) throws {
        let link = try HubCredential(pairingLink: text)
        #expect(link.origin.serialized == origin)
        #expect(link.token == token)
    }

    @Test(arguments: [
        "",
        "https://user:pass@hub.example/auth/token",
        "ftp://hub.example/auth/token",
        "HTTPS://hub.example/auth/token",
        "https://hub.example/auth/token?",
        "https://hub.example/auth/token#",
        "https://hub.example/auth/token/extra",
        "https://hub.example/auth/code/c0de",
        "https://hub.example/a/../auth/token",
        "https://hub.example/auth/%ZZ",
        "https://hub.example/auth/%C3",
        "https://hub.example/auth/.",
        "https://hub.example/auth/..",
        "https://hub.example/auth/%2e%2e",
        "https://hub.example/x/%2E/auth/token",
        "http://hub\\@evil/auth/token",
        "http://hub\\evil/auth/token",
        "https://hub.example/auth/to\nken",
        "https://hub.example/auth/to\u{7F}ken",
        "https://hub.example/auth/%00",
        "https://hub.example/auth/",
        "https://hub.example/auth",
        "https://hub.example/login/token",
        "https://hub.example/auth/a b",
        "https://hub.example/auth/a^b",
        "https://hub.example/auth/a`b",
        "https://hub.example/auth/a{b}",
        "https://hub.example/auth/a\"b",
        "https://hub.example/auth/a<b>",
        "https://hub.example/auth/é",
        "https://hub.example",
        "https://0.0.0.0/auth/token",
        "https://127.1/auth/token",
        " https://hub.example/auth/token",
    ])
    func refusesWhatTheReferenceRefuses(_ text: String) {
        #expect(throws: PairingLinkError.self) { try HubCredential(pairingLink: text) }
    }

    @Test func readsASingleUseSignInLinkAndHidesItsCode() throws {
        let link = try SignInLink(pairingLink: "http://Hub.Example:9180/auth/code/a%2Fb")
        #expect(link.origin.serialized == "http://hub.example:9180")
        #expect(link.code == "a/b")
        #expect(link.exchangeURL.absoluteString == "http://hub.example:9180/auth/code/a%2Fb")
        #expect(!String(describing: link).contains("a/b"))
        #expect(!String(reflecting: link).contains("a/b"))
    }

    @Test(arguments: [
        "https://hub.example/auth/token",
        "https://hub.example/auth/code/",
        "https://hub.example/auth/code/a/b",
        "https://hub.example/auth/code/c0de?next=/",
    ])
    func refusesInvalidSignInLinks(_ text: String) {
        #expect(throws: PairingLinkError.self) { try SignInLink(pairingLink: text) }
    }
}
