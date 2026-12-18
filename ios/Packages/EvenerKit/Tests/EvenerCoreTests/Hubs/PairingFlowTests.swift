import Foundation
import Security
import Testing
@testable import EvenerCore
@testable import HubPairing

private let fixtures = PairingFixtures.shared
private let invitation = fixtures.invitation

private func origin(_ text: String) -> HubOrigin {
    try! HubOrigin(text)
}

/// The JSON fields of a claim request's body.
private func claimFields(_ request: HubHTTPRequest) throws -> [String: String] {
    let body = try #require(request.body)
    return try #require(try JSONSerialization.jsonObject(with: body) as? [String: String])
}

private extension PairingFlow.Step {
    var wait: PairingFlow.InvitationWait? {
        if case .invitation(let wait) = self { wait } else { nil }
    }

    var address: PairingFlow.AddressStatus? {
        if case .address(let status) = self { status } else { nil }
    }

    /// Pairing has come to an end, one way or the other.
    var isOver: Bool {
        switch self {
        case .paired, .failed: true
        case .start, .address, .saving, .invitation: false
        }
    }
}

/// A flow with everything it touches scripted: the hub's HTTP routes, the
/// clock, the Keychain, and the device key an invitation is claimed with.
@MainActor
private struct World {
    let hub = ScriptedPairingHub()
    let clock = PairingTestClock()
    let credentials = FailingCredentialStore()
    let hubs: HubsStore
    let flow: PairingFlow

    /// The app has run before and saved `saved`.
    init(saved: [SavedHub] = []) async throws {
        let settings = InMemoryKeyValueStore()
        await HubsStore(credentials: credentials, settings: settings).load()
        for hub in saved { try await credentials.save(hub) }
        hubs = HubsStore(credentials: credentials, settings: settings)
        await hubs.load()
        flow = PairingFlow(
            hubs: hubs,
            pairing: DevicePairing(http: hub, clientLabel: "Evener for iPhone", clock: clock),
            probe: HubHealthProbe(http: hub),
            clock: clock,
            claim: invitation.claim)
    }

    /// Waits until the flow's current work has ended.
    func idle() async {
        await flow.work?.value
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct PairingFlowTests {
    // MARK: Pairing links

    @Test func aPairingLinkSavesItsHubAtOnce() async throws {
        let world = try await World()

        #expect(world.flow.submit("  http://100.64.1.2:9180/auth/s3cret\n"))
        await eventually { world.flow.step.isOver }

        let hub = try #require(world.hubs.activeHub)
        #expect(world.flow.step == .paired(hub, alreadySaved: false))
        #expect(hub.origin == origin("http://100.64.1.2:9180"))
        #expect(hub.token == "s3cret")
        #expect(try await world.credentials.hubs() == [hub])
        // The link carries the credential, so nothing is asked of the hub.
        #expect(world.hub.sent.isEmpty)
    }

    @Test func aLinkToASavedHubSwitchesToItInsteadOfSavingItAgain() async throws {
        let studio = try SavedHub(name: "Studio", credential: HubCredential(address: "https://studio.example", token: "old"))
        let laptop = try SavedHub(name: "Laptop", credential: HubCredential(address: "https://laptop.example", token: "t"))
        let world = try await World(saved: [laptop, studio])
        world.hubs.activate(laptop.id)

        world.flow.submit("https://studio.example/auth/new")
        await eventually { world.flow.step.isOver }

        let active = try #require(world.hubs.activeHub)
        #expect(world.flow.step == .paired(active, alreadySaved: true))
        #expect(active.id == studio.id)
        #expect(active.name == "Studio")
        #expect(active.token == "new")
        #expect(world.hubs.hubs.count == 2)
    }

    @Test func aKeychainThatRefusesIsReportedWithItsStatus() async throws {
        let world = try await World()
        await world.credentials.fail(with: .keychain(errSecInteractionNotAllowed))

        world.flow.submit("https://studio.example/auth/s3cret")
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.notSaved(origin("https://studio.example"), .keychain(errSecInteractionNotAllowed))))
        #expect(world.hubs.hubs.isEmpty)
    }

    // MARK: Text that is none of the three

    @Test(arguments: [
        "",
        "hello",
        "password123",
        "studio.example:9180",
        "https://example.com/some/page",
        "ftp://studio.example",
        "EVENER-INVITE1:zz",
        "WIFI:S:attic;T:WPA;P:hunter2;;",
    ])
    func textThatIsNotACodeALinkOrAnAddressIsRefusedUnsent(_ text: String) async throws {
        let world = try await World()

        #expect(!world.flow.submit(text))

        #expect(world.flow.step == .failed(.unrecognized))
        await world.idle()
        // Scanned and pasted text may be anything, a password included, so
        // nothing of it reaches the network unless it names a hub outright.
        #expect(world.hub.sent.isEmpty)
        #expect(world.hubs.hubs.isEmpty)
    }

    // MARK: Invitations

    @Test func anInvitationShowsItsCodeWaitsForApprovalThenSavesTheHub() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply), .ok(invitation.pendingReply), .ok(invitation.approvedReply))

        #expect(world.flow.submit(invitation.text))

        // The code is this device's own, shown before the hub has answered.
        let shown = try #require(world.flow.step.wait)
        #expect(shown.code.text == invitation.comparison)
        #expect(shown.origin == origin(invitation.origin))
        #expect(shown.tailnet)
        #expect(!shown.registered)
        #expect(shown.trouble == nil)

        await eventually { world.flow.step.wait?.registered == true }
        #expect(world.flow.step.wait?.code == shown.code)
        #expect(world.hubs.hubs.isEmpty)

        await world.clock.pass(.seconds(1))
        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.isOver }

        let hub = try #require(world.hubs.activeHub)
        #expect(world.flow.step == .paired(hub, alreadySaved: false))
        #expect(hub.origin == origin(invitation.origin))
        #expect(hub.token == invitation.token)
        #expect(world.hub.claimsSent.count == 3)
        // Polling ended with the approval.
        await world.idle()
        #expect(world.clock.sleeperCount == 0)
    }

    @Test func everyClaimNamesTheInvitationAndKeepsOneKey() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply), .ok(invitation.approvedReply))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.wait?.registered == true }
        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.isOver }

        let bodies = try world.hub.claimsSent.map(claimFields)
        #expect(bodies.count == 2)
        #expect(bodies[0] == bodies[1])
        #expect(bodies[0]["invitation"] == invitation.invitation)
        #expect(world.hub.claimsSent.allSatisfy { $0.url.absoluteString == "\(invitation.origin)/api/device-pairing" })
    }

    @Test func cancellingAnInvitationStopsThePolling() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply))
        world.flow.submit(invitation.text)
        await eventually { world.flow.step.wait?.registered == true }
        await world.clock.sleeper()
        let polling = world.flow.work

        world.flow.cancel()

        #expect(world.flow.step == .start)
        // The wait for the next poll ends with the cancel, not after it.
        try #require(world.clock.sleeperCount == 0)
        await polling?.value
        world.clock.advance(by: .seconds(60))
        #expect(world.clock.sleeperCount == 0)
        #expect(world.hub.claimsSent.count == 1)
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func anInvitationThatExpiresEndsTheWait() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply), .ok(fixtures.expiredReply))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.wait?.registered == true }
        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.expired(origin(invitation.origin))))
        await world.idle()
        #expect(world.clock.sleeperCount == 0)
        #expect(world.hub.claimsSent.count == 2)
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func anInvitationApprovedForAnotherDeviceIsDenied() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.rejectedReply))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.denied(origin(invitation.origin))))
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func anInvitationWithNoRoomLeftIsReported() async throws {
        let world = try await World()
        world.hub.claims(.status(429))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.invitationFull(origin(invitation.origin))))
    }

    @Test func aHubThatReportsAnotherDevicesCodeIsRefused() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply.replacingOccurrences(of: invitation.comparison, with: invitation.rivalComparison)))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.codeMismatch(origin(invitation.origin))))
        await world.idle()
        #expect(world.hub.claimsSent.count == 1)
    }

    @Test func anApprovalSealedForAnotherDeviceSavesNothing() async throws {
        let world = try await World()
        world.hub.claims(.ok(#"{"state":"approved","comparison":"\#(invitation.comparison)","envelope":"\#(invitation.envelopeForRival)"}"#))

        world.flow.submit(invitation.text)
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.envelope(origin(invitation.origin), .authenticationFailed)))
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func aHubThatCannotBeReachedKeepsBeingAskedAndTheTroubleIsShown() async throws {
        let world = try await World()
        world.hub.claims(.unreachable, .ok(invitation.pendingReply), .status(503), .ok(invitation.approvedReply))

        world.flow.submit(invitation.text)

        // Never reached: the hub does not hold the claim, so no computer shows the code.
        await eventually { world.flow.step.wait?.trouble != nil }
        #expect(world.flow.step.wait?.trouble == .unreachable)
        #expect(world.flow.step.wait?.registered == false)

        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.wait?.registered == true }
        #expect(world.flow.step.wait?.trouble == nil)

        // Lost again: the claim is still registered.
        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.wait?.trouble != nil }
        #expect(world.flow.step.wait?.registered == true)

        await world.clock.pass(.seconds(1))
        await eventually { world.flow.step.isOver }
        #expect(world.hubs.activeHub?.token == invitation.token)
    }

    @Test func newInputReplacesAWaitingInvitation() async throws {
        let world = try await World()
        world.hub.claims(.ok(invitation.pendingReply))
        world.flow.submit(invitation.text)
        await eventually { world.flow.step.wait?.registered == true }
        await world.clock.sleeper()
        let polling = world.flow.work

        world.flow.submit("https://studio.example/auth/s3cret")
        try #require(world.clock.sleeperCount == 0)
        await eventually { world.flow.step.isOver }

        #expect(world.hubs.activeHub?.origin == origin("https://studio.example"))
        await polling?.value
        world.clock.advance(by: .seconds(60))
        #expect(world.hub.claimsSent.count == 1)
    }

    @Test func aFlowNobodyKeepsStopsPolling() async throws {
        let hub = ScriptedPairingHub()
        let clock = PairingTestClock()
        hub.claims(.ok(invitation.pendingReply))
        var flow: PairingFlow? = PairingFlow(
            hubs: HubsStore(credentials: InMemoryHubCredentialStore(), settings: InMemoryKeyValueStore()),
            pairing: DevicePairing(http: hub, clientLabel: "Evener for iPhone", clock: clock),
            probe: HubHealthProbe(http: hub),
            clock: clock,
            claim: invitation.claim)
        flow?.submit(invitation.text)
        await clock.sleeper()
        let polling = flow?.work

        // A screen that goes away without cancelling takes the polling with
        // it: the polling does not keep the flow, and ends at its next turn.
        weak var kept = flow
        flow = nil
        try #require(kept == nil)
        clock.advance(by: .seconds(1))
        await polling?.value

        #expect(clock.sleeperCount == 0)
        #expect(hub.claimsSent.count == 2)
    }

    @Test func aFlowNobodyKeepsStopsCheckingAnAddress() async throws {
        let hub = ScriptedPairingHub()
        let clock = PairingTestClock()
        var flow: PairingFlow? = PairingFlow(
            hubs: HubsStore(credentials: InMemoryHubCredentialStore(), settings: InMemoryKeyValueStore()),
            pairing: DevicePairing(http: hub, clientLabel: "Evener for iPhone", clock: clock),
            probe: HubHealthProbe(http: hub),
            clock: clock)
        flow?.submit("https://studio.example")
        await clock.sleeper()
        let checking = flow?.work

        weak var kept = flow
        flow = nil
        try #require(kept == nil)
        clock.advance(by: PairingFlow.retryInterval)
        await checking?.value

        #expect(clock.sleeperCount == 0)
        #expect(hub.probed.count == 1)
    }

    @Test func aFlowBuiltForTheAppClaimsWithAKeyOfItsOwn() async throws {
        let settings = InMemoryKeyValueStore()
        let hubs = HubsStore(credentials: InMemoryHubCredentialStore(), settings: settings)
        let hub = ScriptedPairingHub()
        // The recorded reply carries the code of the recorded key. A fresh
        // key computes a different one, so the reply is refused.
        hub.claims(.ok(invitation.pendingReply))
        let flow = PairingFlow(hubs: hubs, http: hub)

        flow.submit(invitation.text)
        let shown = try #require(flow.step.wait)
        await eventually { flow.step.isOver }

        #expect(shown.code.text != invitation.comparison)
        #expect(flow.step == .failed(.codeMismatch(origin(invitation.origin))))
        let body = try claimFields(try #require(hub.claimsSent.first))
        #expect(body["invitation"] == invitation.invitation)
        #expect(body["publicKey"]?.count == 64)
    }

    // MARK: A bare address

    @Test func aPastedAddressIsProbedThenTakesATokenAndSavesTheHub() async throws {
        let world = try await World()
        world.hub.health(at: "http://192.168.1.20:9180", .ok(fixtures.healthReply))

        #expect(world.flow.submit("http://192.168.1.20:9180/"))

        #expect(world.flow.address == "http://192.168.1.20:9180/")
        #expect(world.flow.step == .address(.testing))
        await eventually { world.flow.step.address != .testing }
        guard case .address(.hub(let found, let health)) = world.flow.step else {
            Issue.record("expected a hub, got \(world.flow.step)")
            return
        }
        #expect(found == origin("http://192.168.1.20:9180"))
        #expect(health.version == "dev")
        #expect(world.hubs.hubs.isEmpty)

        world.flow.token = "s3cret"
        world.flow.connect()
        await eventually { world.flow.step.isOver }

        let hub = try #require(world.hubs.activeHub)
        #expect(world.flow.step == .paired(hub, alreadySaved: false))
        #expect(hub.origin == found)
        #expect(hub.token == "s3cret")
        // The address was already known to be a hub, so it is not asked again.
        #expect(world.hub.probed == ["http://192.168.1.20:9180"])
    }

    @Test func aTypedAddressAndTokenConnectInOneStep() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        #expect(world.flow.step == .address(.untested))

        world.flow.address = "https://studio.example"
        world.flow.token = "  s3cret "
        world.flow.connect()
        await eventually { world.flow.step.isOver }

        let hub = try #require(world.hubs.activeHub)
        #expect(world.flow.step == .paired(hub, alreadySaved: false))
        #expect(hub.token == "s3cret")
    }

    @Test func aHubWithoutATokenIsSavedWithNone() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "https://studio.example"

        world.flow.connect()
        await eventually { world.flow.step.isOver }

        #expect(world.hubs.activeHub?.token == "")
    }

    @Test func anAddressTypedWithoutASchemeIsTriedAsHTTPSThenHTTP() async throws {
        let world = try await World()
        world.hub.health(at: "http://192.168.1.20:9180", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = " 192.168.1.20:9180/ "

        world.flow.connect()
        await eventually { world.flow.step.isOver }

        #expect(world.hub.probed == ["https://192.168.1.20:9180", "http://192.168.1.20:9180"])
        #expect(world.hubs.activeHub?.origin == origin("http://192.168.1.20:9180"))
    }

    @Test func aPublicAddressTypedWithoutASchemeIsOnlyTriedOverHTTPS() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .unreachable)
        world.flow.enterAddress()
        world.flow.address = "studio.example"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }

        #expect(world.hub.probed == ["https://studio.example"])
        #expect(world.flow.step.address == .unreachable)
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func aPublicPlainHTTPHubIsRefusedBeforeAnyProbeAndKeepsTheForm() async throws {
        let world = try await World()
        world.hub.health(at: "http://studio.example:9180", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "http://studio.example:9180"
        world.flow.token = "s3cret"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }

        #expect(world.flow.step == .address(.insecure(origin("http://studio.example:9180"))))
        #expect(world.hub.probed.isEmpty)
        #expect(world.flow.address == "http://studio.example:9180")
        #expect(world.flow.token == "s3cret")
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func aPublicPlainHTTPPairingLinkIsNotSaved() async throws {
        let world = try await World()

        world.flow.submit("http://studio.example/auth/s3cret")
        await eventually { world.flow.step.isOver }

        #expect(world.flow.step == .failed(.insecure(origin("http://studio.example"))))
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func aPublicHTTPInvitationIsRefusedBeforeAnyClaim() async throws {
        let world = try await World()
        let invitation = try PairingInvitation(
            identifier: String(repeating: "ab", count: 24),
            address: "http://studio.example:9180",
            tailnet: false)

        world.flow.submit(invitation.qrText)
        await world.idle()

        #expect(world.flow.step == .failed(.insecure(origin("http://studio.example:9180"))))
        #expect(world.hub.sent.isEmpty)
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func repairingABlockedHubOverHTTPSKeepsItsIdentity() async throws {
        let blocked = try SavedHub(
            id: UUID(),
            name: "Studio",
            credential: HubCredential(address: "http://studio.example:9180", token: "old"))
        let world = try await World(saved: [blocked])
        world.hub.health(at: "https://studio.example:9180", .ok(fixtures.healthReply))

        world.flow.repair(blocked)
        world.flow.enterAddress()
        world.flow.address = "https://studio.example:9180"
        world.flow.token = "new"
        world.flow.connect()
        await eventually { world.flow.step.isOver }

        let hub = try #require(world.hubs.activeHub)
        #expect(hub.id == blocked.id)
        #expect(hub.origin == origin("https://studio.example:9180"))
        #expect(hub.token == "new")
        #expect(world.hubs.hubs.count == 1)
    }

    @Test func repairingWithADifferentHubLeavesTheBlockedEntry() async throws {
        let blocked = try SavedHub(
            id: UUID(),
            name: "Studio",
            credential: HubCredential(address: "http://studio.example:9180", token: "old"))
        let world = try await World(saved: [blocked])
        world.hub.health(at: "https://elsewhere.example:9180", .ok(fixtures.healthReply))

        world.flow.repair(blocked)
        world.flow.enterAddress()
        world.flow.address = "https://elsewhere.example:9180"
        world.flow.token = "new"
        world.flow.connect()
        await eventually { world.flow.step.isOver }

        #expect(world.hubs.hubs.contains { $0.id == blocked.id })
        #expect(world.hubs.hubs.count == 2)
        #expect(world.hubs.activeHub?.id != blocked.id)
    }

    @Test func anAddressThatAnswersOverHTTPSIsNotTriedOverHTTP() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok(fixtures.healthReply))
        world.hub.health(at: "http://studio.example", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "studio.example"

        world.flow.connect()
        await eventually { world.flow.step.isOver }

        #expect(world.hub.probed == ["https://studio.example"])
        #expect(world.hubs.activeHub?.origin == origin("https://studio.example"))
    }

    @Test func typingAnAddressAsksNothingOfTheNetworkUntilItIsSubmitted() async throws {
        let world = try await World()
        world.flow.enterAddress()

        world.flow.address = "studio"
        world.flow.address = "studio.example"

        #expect(world.flow.step == .address(.untested))
        await world.idle()
        #expect(world.clock.sleeperCount == 0)
        #expect(world.hub.sent.isEmpty)
    }

    @Test(arguments: [
        ("", HubOriginError.empty),
        ("   ", .empty),
        ("not an address", .control),
        ("studio.example:port", .port),
        ("https://studio.example/hub", .path),
        ("ftp://studio.example", .scheme),
    ])
    func textThatCannotBeAnAddressIsRefusedWithTheReason(_ text: String, _ reason: HubOriginError) async throws {
        let world = try await World()
        world.flow.enterAddress()
        world.flow.address = text

        world.flow.connect()
        await world.idle()

        #expect(world.flow.step == .address(.notAnAddress(reason)))
        #expect(world.hub.sent.isEmpty)
    }

    @Test func somethingThatAnswersButIsNotAHubIsReported() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok("<html>It works!</html>"))
        world.flow.enterAddress()
        world.flow.address = "https://studio.example"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }

        #expect(world.flow.step == .address(.notAHub))
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func anAddressWhereOneSchemeAnswersWithoutAHubIsNotAHub() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .status(404))
        world.flow.enterAddress()
        world.flow.address = "studio.example"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }

        #expect(world.flow.step == .address(.notAHub))
        #expect(world.hub.probed == ["https://studio.example"])
    }

    @Test func anAddressThatDoesNotAnswerIsAskedAgainWithoutNewInput() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .unreachable, .unreachable, .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "https://studio.example"
        world.flow.token = "s3cret"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }
        #expect(world.flow.step == .address(.unreachable))

        // The failure stays on screen while the address is asked again.
        await world.clock.pass(PairingFlow.retryInterval)
        await world.clock.pass(PairingFlow.retryInterval)
        await eventually { world.flow.step.address != .unreachable }

        #expect(world.flow.step.address?.hub == origin("https://studio.example"))
        #expect(world.hub.probed.count == 3)
        // Finding the hub later does not connect on its own: the person asks again.
        await world.idle()
        #expect(world.hubs.hubs.isEmpty)

        world.flow.connect()
        await eventually { world.flow.step.isOver }
        #expect(world.hubs.activeHub?.token == "s3cret")
        #expect(world.hub.probed.count == 3)
    }

    @Test func afterAFailedCheckChangingTheAddressChecksItAgain() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .status(404))
        world.hub.health(at: "https://studio.example:9180", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "https://studio.example"
        world.flow.connect()
        await eventually { world.flow.step.address != .testing }
        #expect(world.flow.step == .address(.notAHub))

        // Each keystroke restarts the pause, so only the finished address is asked.
        world.flow.address = "https://studio.example:91"
        #expect(world.flow.step == .address(.testing))
        await world.clock.sleeper()
        world.flow.address = "https://studio.example:9180"
        await world.clock.pass(PairingFlow.typingPause)
        await eventually { world.flow.step.address != .testing }

        #expect(world.flow.step.address?.hub == origin("https://studio.example:9180"))
        #expect(world.hub.probed == ["https://studio.example", "https://studio.example:9180"])
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func changingACheckedAddressForgetsWhatWasFound() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok(fixtures.healthReply))
        world.flow.submit("https://studio.example")
        await eventually { world.flow.step.address != .testing }
        #expect(world.flow.step.address?.hub == origin("https://studio.example"))

        world.flow.address = "https://studio.example.net"

        #expect(world.flow.step == .address(.testing))
        await world.clock.pass(PairingFlow.typingPause)
        await eventually { world.flow.step.address != .testing }
        #expect(world.flow.step == .address(.unreachable))
    }

    @Test func clearingTheAddressStopsTheChecking() async throws {
        let world = try await World()
        world.flow.submit("https://studio.example")
        await eventually { world.flow.step.address != .testing }
        #expect(world.flow.step == .address(.unreachable))
        await world.clock.sleeper()
        let checking = world.flow.work

        world.flow.address = ""

        #expect(world.flow.step == .address(.untested))
        try #require(world.clock.sleeperCount == 0)
        await checking?.value
        world.clock.advance(by: .seconds(60))
        #expect(world.clock.sleeperCount == 0)
        #expect(world.hub.probed.count == 1)
    }

    @Test func cancellingAddressEntryStopsTheCheckingAndForgetsWhatWasTyped() async throws {
        let world = try await World()
        world.flow.submit("https://studio.example")
        world.flow.token = "s3cret"
        await eventually { world.flow.step.address != .testing }
        await world.clock.sleeper()
        let checking = world.flow.work

        world.flow.cancel()

        #expect(world.flow.step == .start)
        #expect(world.flow.address == "")
        #expect(world.flow.token == "")
        try #require(world.clock.sleeperCount == 0)
        await checking?.value
        world.clock.advance(by: .seconds(60))
        #expect(world.clock.sleeperCount == 0)
        #expect(world.hub.probed.count == 1)
    }

    @Test func aTokenOfMoreThanOneLineIsRefused() async throws {
        let world = try await World()
        world.hub.health(at: "https://studio.example", .ok(fixtures.healthReply))
        world.flow.enterAddress()
        world.flow.address = "https://studio.example"
        world.flow.token = "first\nsecond"

        world.flow.connect()
        await eventually { world.flow.step.address != .testing }

        #expect(world.flow.step == .address(.tokenRefused))
        await world.idle()
        #expect(world.hubs.hubs.isEmpty)
    }

    @Test func addressEntryOpensFromAFailure() async throws {
        let world = try await World()
        world.flow.submit("hello")
        #expect(world.flow.step == .failed(.unrecognized))

        world.flow.enterAddress()

        #expect(world.flow.step == .address(.untested))
        #expect(world.flow.address == "")
    }
}

private extension PairingFlow.AddressStatus {
    var hub: HubOrigin? {
        if case .hub(let origin, _) = self { origin } else { nil }
    }
}
