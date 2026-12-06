import Foundation
import Testing
@testable import HubPairing

@Suite struct HubHealthProbeTests {
    private let origin = try! HubOrigin("http://100.64.1.2:9180")

    @Test func readsTheHubsVersionWithoutCredentials() async throws {
        let http = ScriptedHTTPClient([.reply(200, PairingVectors.shared.healthReply)])
        let health = try await HubHealthProbe(http: http).probe(origin)
        #expect(health.version == "dev")
        #expect(health.bootID == "synthetic-boot")
        #expect(health.mobileAPIVersion == 1)
        #expect(health.backendGitSHA == "")

        let sent = try #require(http.sent.first)
        #expect(sent.request.method == .get)
        #expect(sent.request.url.absoluteString == "http://100.64.1.2:9180/api/health")
        #expect(sent.request.headers.isEmpty)
        #expect(sent.request.body == nil)
    }

    @Test func readsAReleaseBuildsCommit() async throws {
        let body = #"{"version":"1.4.0","boot_id":"b","mobile_api_version":1,"backend_git_sha":"abc123","future_field":[1]}"#
        let health = try await HubHealthProbe(http: ScriptedHTTPClient([.reply(200, body)])).probe(origin)
        #expect(health.version == "1.4.0")
        #expect(health.backendGitSHA == "abc123")
    }

    @Test func reportsAnAddressThatDoesNotAnswer() async {
        for failure in [HubHTTPError.unreachable, .responseTooLarge] {
            let probe = HubHealthProbe(http: ScriptedHTTPClient([.failure(failure)]))
            await #expect(throws: failure == .unreachable ? HubHealthProbeError.unreachable : .notAHub) {
                try await probe.probe(origin)
            }
        }
    }

    @Test(arguments: [
        (200, "<html>hello</html>"),
        (200, "{}"),
        (200, #"{"version":""}"#),
        (200, #"{"version":7}"#),
        (401, ""),
        (404, #"{"version":"1.0"}"#),
        (503, ""),
    ])
    func reportsSomethingThatIsNotAHub(_ status: Int, _ body: String) async {
        let probe = HubHealthProbe(http: ScriptedHTTPClient([.reply(status, body)]))
        await #expect(throws: HubHealthProbeError.notAHub) { try await probe.probe(origin) }
    }
}
