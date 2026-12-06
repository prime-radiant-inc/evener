import Foundation
import Testing
@testable import HubPairing

/// Claim requests and polling, answered with the Go hub's own reply bodies.
@Suite struct DevicePairingTests {
    private let vector = PairingVectors.shared.cases[0]

    private func pairing(_ outcomes: [ScriptedHTTPClient.Outcome], clock: TestClock = TestClock(), latency: Duration = .zero)
        -> (DevicePairing, ScriptedHTTPClient)
    {
        let http = ScriptedHTTPClient(outcomes, clock: clock, latency: latency)
        return (DevicePairing(http: http, clientLabel: "Evener for iPhone", clock: clock), http)
    }

    private func statuses(_ pairing: DevicePairing, _ claim: PairingClaim, limit: Int = 20) async -> [PairingStatus] {
        var seen: [PairingStatus] = []
        for await status in pairing.statuses(for: claim) {
            seen.append(status)
            if seen.count == limit { break }
        }
        return seen
    }

    @Test func claimsWithTheDocumentedRequest() async throws {
        let claim = vector.claim(vector.client)
        let (pairing, http) = pairing([.reply(200, vector.pendingReply)])
        #expect(try await pairing.claim(claim) == .pending)

        let sent = try #require(http.sent.first)
        #expect(sent.request.method == .post)
        #expect(sent.request.url.absoluteString == "\(vector.origin)/api/device-pairing")
        #expect(sent.request.headers == ["Content-Type": "application/json"])
        #expect(sent.responseLimit == 4096)
        let body = try #require(sent.request.body)
        #expect(body.count <= 1024)
        let fields = try #require(try JSONSerialization.jsonObject(with: body) as? [String: String])
        #expect(fields == ["invitation": vector.invitation, "publicKey": vector.client.publicKey, "client": "Evener for iPhone"])
    }

    @Test func theLongestLabelStaysWithinTheRequestLimit() async throws {
        let http = ScriptedHTTPClient([.reply(200, vector.pendingReply)])
        let label = String(repeating: "~", count: 48)
        _ = try await DevicePairing(http: http, clientLabel: label).claim(vector.claim(vector.client))
        #expect(try #require(http.sent.first?.request.body).count <= 1024)
    }

    @Test(arguments: PairingVectors.shared.cases)
    func readsEachHubReply(_ vector: PairingVectors.Case) async throws {
        let (pairing, _) = pairing([
            .reply(200, vector.pendingReply), .reply(200, vector.approvedReply), .reply(200, PairingVectors.shared.expiredReply),
        ])
        let claim = vector.claim(vector.client)
        #expect(try await pairing.claim(claim) == .pending)
        #expect(try await pairing.claim(claim) == .approved(envelope: vector.approvedEnvelope))
        #expect(try await pairing.claim(claim) == .expired)
        let (rivalPairing, _) = self.pairing([.reply(200, vector.rejectedReply)])
        #expect(try await rivalPairing.claim(vector.claim(vector.rival)) == .rejected)
    }

    @Test func refusesACodeThatIsNotTheDevicesOwn() async {
        // The rival's reply carries the rival's code.
        let (pairing, _) = pairing([.reply(200, vector.pendingReply.replacingOccurrences(of: vector.comparison, with: vector.rivalComparison))])
        await #expect(throws: PairingRequestError.comparisonMismatch) { try await pairing.claim(vector.claim(vector.client)) }
        let (missing, _) = self.pairing([.reply(200, #"{"state":"pending"}"#)])
        await #expect(throws: PairingRequestError.comparisonMismatch) { try await missing.claim(vector.claim(vector.client)) }
    }

    @Test(arguments: [
        #"{"state":"approved","comparison":"CODE"}"#,
        #"{"state":"approved","comparison":"CODE","envelope":7}"#,
        #"{"state":"granted","comparison":"CODE"}"#,
        #"{"comparison":"CODE"}"#,
        #"["pending"]"#,
        "not json",
    ])
    func refusesAnInvalidReply(_ body: String) async {
        let (pairing, _) = pairing([.reply(200, body.replacingOccurrences(of: "CODE", with: vector.comparison))])
        await #expect(throws: PairingRequestError.invalidResponse) { try await pairing.claim(vector.claim(vector.client)) }
    }

    @Test func mapsHTTPFailures() async {
        let claim = vector.claim(vector.client)
        for (outcome, expected) in [
            (ScriptedHTTPClient.Outcome.reply(429, ""), PairingRequestError.invitationFull),
            (.reply(400, ""), .unreachable),
            (.reply(408, ""), .unreachable),
            (.reply(503, ""), .unreachable),
            (.failure(.unreachable), .unreachable),
            (.failure(.responseTooLarge), .invalidResponse),
        ] {
            let (pairing, _) = pairing([outcome])
            await #expect(throws: expected) { try await pairing.claim(claim) }
        }
    }

    // MARK: - Polling

    @Test func pollsUntilApprovedAndOpensTheEnvelope() async throws {
        let (pairing, http) = pairing([
            .reply(200, vector.pendingReply), .failure(.unreachable), .reply(200, vector.pendingReply), .reply(200, vector.approvedReply),
        ])
        let seen = await statuses(pairing, vector.claim(vector.client))
        #expect(seen == [
            .waiting, .retrying(.unreachable), .waiting,
            .approved(try HubCredential(address: vector.origin, token: vector.token)),
        ])
        // The same key every time, so a lost reply never strands the approval.
        #expect(Set(http.sent.compactMap(\.request.body)).count == 1)
    }

    @Test func neverPollsMoreThanOncePerSecond() async {
        let clock = TestClock()
        let (pairing, http) = pairing(
            Array(repeating: .reply(200, vector.pendingReply), count: 3) + [.failure(.unreachable), .reply(200, vector.approvedReply)],
            clock: clock, latency: .milliseconds(300))
        _ = await statuses(pairing, vector.claim(vector.client))
        let starts = http.sent.compactMap(\.at)
        #expect(starts.count == 5)
        for (earlier, later) in zip(starts, starts.dropFirst()) {
            #expect(earlier.duration(to: later) >= .seconds(1))
        }
        // Latency counts toward the interval rather than adding to it.
        #expect(starts[0].duration(to: starts[1]) == .seconds(1))
    }

    @Test func stopsWhenTheInvitationExpires() async {
        let (pairing, http) = pairing([.reply(200, vector.pendingReply), .reply(200, PairingVectors.shared.expiredReply)])
        #expect(await statuses(pairing, vector.claim(vector.client)) == [.waiting, .expired])
        #expect(http.sent.count == 2)
    }

    @Test func stopsWhenAnotherDeviceIsApproved() async {
        let rivalPending = vector.rejectedReply.replacingOccurrences(of: "rejected", with: "pending")
        let (pairing, http) = pairing([.reply(200, rivalPending), .reply(200, vector.rejectedReply)])
        #expect(await statuses(pairing, vector.claim(vector.rival)) == [.waiting, .rejected])
        #expect(http.sent.count == 2)
    }

    @Test func stopsOnAFullInvitationAndOnAForeignCode() async {
        let (full, _) = pairing([.reply(429, "")])
        #expect(await statuses(full, vector.claim(vector.client)) == [.failed(.invitationFull)])
        let (foreign, _) = pairing([.reply(200, vector.rejectedReply.replacingOccurrences(of: "rejected", with: "pending"))])
        #expect(await statuses(foreign, vector.claim(vector.client)) == [.failed(.comparisonMismatch)])
    }

    @Test func stopsOnAnEnvelopeThatDoesNotOpen() async {
        let tampered = vector.approvedReply.replacingOccurrences(of: vector.approvedEnvelope, with: vector.envelopeForeignHost)
        let (pairing, _) = pairing([.reply(200, tampered)])
        #expect(await statuses(pairing, vector.claim(vector.client)) == [.failed(.envelope(.destinationChanged))])
    }

    @Test func keepsRetryingAGarbledReply() async {
        let (pairing, _) = pairing([.reply(200, "{"), .reply(200, vector.approvedReply)])
        let seen = await statuses(pairing, vector.claim(vector.client))
        #expect(seen.first == .retrying(.invalidResponse))
        #expect(seen.count == 2)
    }

    @Test func cancellingTheListenerStopsARequestInFlight() async {
        let http = HangingHTTPClient()
        let pairing = DevicePairing(http: http, clientLabel: "Evener for iPhone", clock: TestClock())
        let claim = vector.claim(vector.client)
        let listener = Task {
            var seen: [PairingStatus] = []
            for await status in pairing.statuses(for: claim) { seen.append(status) }
            return seen
        }
        await http.firstRequest()
        listener.cancel()
        #expect(await listener.value.isEmpty)
        #expect(http.count == 1)
    }

    @Test func cancellingTheListenerStopsTheWait() async {
        let clock = HangingClock()
        let (http, claim) = (ScriptedHTTPClient([.reply(200, vector.pendingReply)]), vector.claim(vector.client))
        let pairing = DevicePairing(http: http, clientLabel: "Evener for iPhone", clock: clock)
        let listener = Task {
            var seen: [PairingStatus] = []
            for await status in pairing.statuses(for: claim) { seen.append(status) }
            return seen
        }
        await clock.firstSleep()
        listener.cancel()
        #expect(await listener.value == [.waiting])
        #expect(http.sent.count == 1)
    }

    @Test func stopsPollingWhenTheListenerLeaves() async throws {
        let clock = TestClock()
        let (pairing, http) = pairing(Array(repeating: .reply(200, vector.pendingReply), count: 1000), clock: clock)
        let seen = await statuses(pairing, vector.claim(vector.client), limit: 3)
        #expect(seen == [.waiting, .waiting, .waiting])
        // Give a still-running loop the chance to send more.
        for _ in 0..<100 { await Task.yield() }
        #expect(http.sent.count == 3)
    }
}
