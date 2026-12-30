import Foundation
import Testing
@testable import HubPairing

/// What a scanned QR code or pasted text means, as mobile-native's AddHub
/// decides it: an invitation when it has the invitation prefix, otherwise a
/// direct pairing link.
@Suite struct PairingCodeTests {
    private let invitationText = "EVENER-INVITE1:" + (Data("EVI1".utf8) + [1, 0x23, 0xDC, 13, 4]
        + Data(repeating: 1, count: 24) + Data("magic-kingdom/rpc".utf8)).hex

    @Test func readsAnInvitation() throws {
        guard case .invitation(let invitation) = PairingCode(scanned: "\n\(invitationText) ") else {
            Issue.record("not read as an invitation")
            return
        }
        #expect(invitation.origin.serialized == "http://magic-kingdom:9180")
        #expect(invitation.tailnet)
    }

    @Test func readsADirectLink() {
        #expect(PairingCode(scanned: "  http://magic-kingdom:9180/auth/abc\n")
            == .credential(try! HubCredential(pairingLink: "http://magic-kingdom:9180/auth/abc")))
    }

    @Test func readsASingleUseSignInLink() {
        #expect(PairingCode(scanned: "  http://magic-kingdom:9180/auth/code/ONEUSE\n")
            == .signInLink(try! SignInLink(pairingLink: "http://magic-kingdom:9180/auth/code/ONEUSE")))
    }

    @Test func aDamagedInvitationIsNotReadAsALink() {
        #expect(PairingCode(scanned: String(invitationText.dropLast(2))) == nil)
    }

    @Test(arguments: ["", "hello", "https://hub.example", "EVENER-INVITE2:00"])
    func otherTextIsNotAPairingCode(_ text: String) {
        #expect(PairingCode(scanned: text) == nil)
    }
}
