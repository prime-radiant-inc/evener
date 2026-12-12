import Foundation
import Testing
@testable import HubPairing

/// The address-and-token path of mobile-native's AddHub, validated as
/// HubProfiles.save validates it.
@Suite struct ManualEntryTests {
    @Test func acceptsATypedAddressAndToken() throws {
        let credential = try HubCredential(address: "  HTTPS://Hub.Example:443/ \n", token: "\t s3cret-token \n")
        #expect(credential.origin.serialized == "https://hub.example")
        #expect(credential.token == "s3cret-token")
    }

    @Test func allowsAHubWithoutAToken() throws {
        #expect(try HubCredential(address: "http://localhost:9180", token: "   ").token == "")
    }

    @Test func reportsWhyTheAddressWasRefused() {
        #expect(throws: ManualEntryError.address(.scheme)) { try HubCredential(address: "hub.example:9180", token: "t") }
        #expect(throws: ManualEntryError.address(.empty)) { try HubCredential(address: " \n ", token: "t") }
        #expect(throws: ManualEntryError.address(.userinfo)) {
            try HubCredential(address: "https://me:secret@hub.example", token: "t")
        }
        #expect(throws: ManualEntryError.address(.path)) { try HubCredential(address: "https://hub.example/auth/t", token: "t") }
    }

    @Test func neverPrintsTheToken() throws {
        let credential = try HubCredential(address: "https://hub.example", token: "s3cret-token")
        for printed in [String(describing: credential), String(reflecting: credential), "\(credential)"] {
            #expect(!printed.contains("s3cret-token"))
            #expect(printed.contains("hub.example"))
        }
        var dumped = ""
        dump(credential, to: &dumped)
        #expect(!dumped.contains("s3cret-token"))
    }

    @Test func refusesAMultilineToken() {
        for token in ["first\nsecond", "first\rsecond", "a\r\nb"] {
            #expect(throws: ManualEntryError.token) { try HubCredential(address: "https://hub.example", token: token) }
        }
    }
}
