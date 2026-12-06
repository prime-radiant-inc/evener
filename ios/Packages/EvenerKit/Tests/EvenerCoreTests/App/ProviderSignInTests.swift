import AppWire
import AppWireTypes
import Foundation
import Synchronization
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ProviderSignInTests {
    @Test(arguments: [false, true]) func pendingDeviceCodeWithoutATTLWaitsForTheHubToSettleIt(expired: Bool) async throws {
        let polls = Mutex(0)
        let handshake = initializeAnswer()
        let hub = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id else { return [] }
            let result: String
            switch frame.method {
            case "initialize": result = handshake
            case "evener/auth/device/start": result = #"{"flowId":"one","intervalSeconds":3}"#
            case "evener/auth/device/poll":
                let count = polls.withLock { $0 += 1; return $0 }
                if count == 1 { result = #"{"state":"pending"}"# }
                else if expired { result = #"{"state":"expired"}"# }
                else { result = #"{"state":"authorized","status":{"activeSource":"oauth"}}"# }
            default: return []
            }
            return [#"{"id":\#(id),"result":\#(result)}"#]
        })
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        let settings = HostSettings(session: session, host: LaunchHost.local)
        let signIn = ProviderSignIn()
        let clock = ManualClock()
        try await signIn.start(on: settings, provider: "model-host")
        let polling = Task { try await signIn.poll(on: settings, provider: "model-host", clock: clock) }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(30))
        await clock.waitForSleeper()
        #expect(signIn.device?.flowId == "one")
        #expect(polls.withLock { $0 } == 1)
        clock.advance(by: .seconds(3))
        try await polling.value
        if expired {
            #expect(signIn.step == .expired)
        } else if case .authorized(let status) = signIn.step {
            #expect(status?.activeSource == "oauth")
        } else {
            Issue.record("The hub authorized the flow")
        }
        await session.close()
    }

    @Test(arguments: [false, true]) func discardedOAuthFlowStartsAFreshSignIn(pasted: Bool) async throws {
        let hub = scriptedHub(results: [
            "evener/auth/device/start": pasted ? #"{"fallback":true}"# : #"{"flowId":"one","intervalSeconds":1}"#,
            "evener/auth/device/poll": #"{"state":"restart"}"#,
            "evener/auth/login/start": #"{"flowId":"redirect","url":"https://provider.test/authorize"}"#,
            "evener/auth/login/complete": #"{"restart":true}"#
        ])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        let settings = HostSettings(session: session, host: LaunchHost.local)
        let signIn = ProviderSignIn()
        try await signIn.start(on: settings, provider: "model-host")
        if pasted {
            try await signIn.finish(on: settings, provider: "model-host", redirectURL: "http://localhost/?code=discarded")
            #expect(signIn.redirect != nil)
        } else {
            let clock = ManualClock()
            let polling = Task { try await signIn.poll(on: settings, provider: "model-host", clock: clock) }
            await clock.waitForSleeper()
            clock.advance(by: .seconds(1))
            try await polling.value
            #expect(signIn.device != nil)
        }
        let socket = try #require(hub.acceptedConnections.first)
        let frames = socket.sentFrames.compactMap(SentFrame.init)
        let starts = frames.filter { $0.method == "evener/auth/device/start" }
        #expect(try starts.map { try $0.params(as: AuthDeviceStartParams.self).provider } == ["model-host", "model-host"])
        #expect(frames.filter { $0.method == "evener/auth/login/complete" }.count == (pasted ? 1 : 0))
        await session.close()
    }
}
