import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ClientPairingTests {
    @Test func dismissingDuringCreationRevokesTheLateInvitation() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let pairing = ClientPairing(session: harness.session)
        let origin = harness.session.hub.origin.serialized
        let creating = Task { await pairing.create(origin: origin, tailnet: false) }
        let request = await harness.next(WireMethod.evenerDevicePairingCreate.name)
        pairing.close()
        let issued = DevicePairingInvitation(invitation: String(repeating: "04", count: 24), origin: origin)
        harness.reply(request, issued)
        let cancel = await harness.next(WireMethod.evenerDevicePairingCancel.name)
        #expect(try cancel?.params(as: DevicePairingParams.self).invitation == issued.invitation)
        harness.reply(cancel, DevicePairingStatus(state: "expired"))
        await creating.value
        #expect(pairing.payload == nil)
        #expect(pairing.issued == nil)
        await harness.close()
    }

    @Test func hubOwnsExpiryEvenWhenPhoneClockIsAheadAndDeviceIsApproved() async throws {
        let saved = try savedHub()
        let secret = String(repeating: "01", count: 24)
        let payload = try PairingInvitation(identifier: secret, address: saved.origin.serialized, tailnet: false)
        let receiver = PairingClaim(invitation: payload)
        let key = receiver.publicKey.map { String(format: "%02x", $0) }.joined()
        let claim = DevicePairingClaim(publicKey: key, client: "Receiver", comparison: receiver.comparison.text)
        let pending = DevicePairingStatus(state: "pending", claims: [claim])
        let approved = DevicePairingStatus(state: "approved", claims: [claim], approvedKey: key)
        let issue = DevicePairingInvitation(invitation: secret, origin: saved.origin.serialized, expiresAt: 1)
        let reads = Mutex(0)
        let handshake = initializeAnswer()
        let wire = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id else { return [] }
            let encoder = JSONEncoder()
            let body: Data?
            switch frame.method {
            case "initialize": body = Data(handshake.utf8)
            case "evener/devicePairing/create": body = try? encoder.encode(issue)
            case "evener/devicePairing/read":
                let read = reads.withLock { $0 += 1; return $0 }
                body = try? encoder.encode(read < 3 ? pending : DevicePairingStatus(state: "expired"))
            case "evener/devicePairing/approve": body = try? encoder.encode(approved)
            default: return []
            }
            guard let body else { return [] }
            return [#"{"id":\#(id),"result":\#(String(decoding: body, as: UTF8.self))}"#]
        })
        let session = try HubSession(hub: saved, client: ClientInfo(name: "test", version: "1"),
                                 dial: wire.dialer, http: RecordingHTTPClient())
        await session.start()
        let pairing = ClientPairing(session: session)
        await pairing.create(origin: saved.origin.serialized, tailnet: false)
        await pairing.refresh()
        #expect(pairing.status == pending)
        await pairing.approve(claim)
        #expect(pairing.status == approved)
        await pairing.refresh()
        #expect(pairing.status == approved)
        await pairing.refresh()
        #expect(pairing.status.state == "expired")
        #expect(reads.withLock { $0 } == 3)
        await session.close()
    }

    /// Answers one lookup's two requests with links numbered from `first`.
    private func answerLinks(_ harness: BoardHarness, from first: Int) async {
        for number in first..<first + 2 {
            harness.reply(await harness.next(WireMethod.evenerMobilePairing.name),
                          MobilePairingResponse(authUrl: "https://hub.test:9180/auth/secret-\(number)"))
        }
    }

    @Test func theCodeAndTheSharedLinkAreSeparateSignInsReplacedBeforeTheyStopWorking() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let pairing = ClientPairing(session: harness.session)
        let origin = harness.session.hub.origin.serialized
        let discovering = Task { await pairing.discover(origin: origin) }
        await answerLinks(harness, from: 1)
        _ = await discovering.value
        let scanned = try #require(pairing.directLink), shared = try #require(pairing.sharedLink)
        #expect(scanned != shared)

        let deadline = harness.clock.now() + .seconds(9 * 60)
        let renewing = Task { await pairing.keepLinksWorking(origin: origin) }
        await eventuallyAsleep(harness.clock, until: deadline)
        harness.clock.advance(by: .seconds(9 * 60))
        await answerLinks(harness, from: 3)
        await eventually { pairing.directLink != scanned && pairing.sharedLink != shared }

        // A restarted hub has forgotten the links it gave out.
        let beforeRestart = pairing.directLink
        await harness.drop()
        try await harness.connect()
        await answerLinks(harness, from: 5)
        await eventually { pairing.directLink != beforeRestart }
        #expect(pairing.directLink != pairing.sharedLink)
        renewing.cancel()
        await harness.close()
        await renewing.value
    }

    private func eventuallyAsleep(_ clock: ManualClock, until deadline: Duration) async {
        while !clock.hasSleeper(until: deadline), !Task.isCancelled { await Task.yield() }
    }

    @Test(arguments: ["/auth/current?next=/", "/", "https://unrelated.test/auth/other"])
    func directFallbackUsesOnlyThePairedHubsManifest(startURL: String) async throws {
        let wire = scriptedHub(results: ["evener/mobile/pairing": #"{"authUrl":""}"#])
        let saved = try savedHub(token: "stale-token")
        let http = ScriptedPairingHub()
        http.claims(.ok(#"{"start_url":"\#(startURL)"}"#), .status(401))
        let session = try HubSession(hub: saved, client: ClientInfo(name: "test", version: "1"),
                                 dial: wire.dialer, http: http)
        await session.start()
        let pairing = ClientPairing(session: session)
        let found = await pairing.discover(origin: saved.origin.serialized)
        if startURL.hasPrefix("/auth/") {
            #expect(found == saved.origin)
            let credential = try HubCredential(pairingLink: #require(pairing.directLink))
            #expect(credential.token == "current")
        } else {
            #expect(found == nil)
            #expect(pairing.directLink == nil)
        }
        #expect(http.sent.map(\.url.path) == ["/manifest.webmanifest"])
        #expect(http.sent.first?.headers["Authorization"] == "Bearer " + saved.token)
        _ = await pairing.discover(origin: saved.origin.serialized)
        #expect(pairing.directLink == nil)
        await session.close()
    }
}
