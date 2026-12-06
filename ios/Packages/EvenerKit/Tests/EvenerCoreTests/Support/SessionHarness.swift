import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import Observation
import Synchronization
import Testing

/// One frame the client sent, decoded for assertions.
struct SentFrame {
    let object: [String: JSONValue]

    init?(_ text: String) {
        guard case .object(let members)? = try? JSONDecoder().decode(JSONValue.self, from: Data(text.utf8)) else {
            return nil
        }
        object = members
    }

    var id: Int64? { object["id"]?.intValue }
    var method: String? { object["method"]?.stringValue }

    func params<P: Decodable>(as type: P.Type) throws -> P {
        try JSONDecoder().decode(P.self, from: JSONEncoder().encode(object["params"] ?? .null))
    }
}

/// An initialize answer at this app's protocol version.
func initializeAnswer(features: String = "{}", navigation: String? = nil) -> String {
    let navigationMember = navigation.map { #","navigation":\#($0)"# } ?? ""
    return #"{"serverInfo":{"name":"hub","version":"1"},"protocolVersion":"\#(WireProtocol.version)","sourceId":"src","features":\#(features)\#(navigationMember)}"#
}

/// A scripted hub that answers every initialize with `answer`, and other
/// methods from `results` by method name.
func scriptedHub(initialize answer: String = initializeAnswer(), results: [String: String] = [:]) -> ScriptedHub {
    ScriptedHub(autoReply: { sent in
        guard let frame = SentFrame(sent), let id = frame.id, let method = frame.method else { return [] }
        if method == "initialize" { return [#"{"id":\#(id),"result":\#(answer)}"#] }
        if let result = results[method] { return [#"{"id":\#(id),"result":\#(result)}"#] }
        return []
    })
}

/// Records every HTTP request and answers each with an empty 200.
final class RecordingHTTPClient: HubHTTPClient {
    private let sent = Mutex<[HubHTTPRequest]>([])

    var requests: [HubHTTPRequest] { sent.withLock { $0 } }

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        sent.withLock { $0.append(request) }
        return HubHTTPResponse(status: 200, body: Data())
    }
}

func savedHub(_ address: String = "https://hub.test:9180", token: String = "secret-token") throws -> SavedHub {
    try SavedHub(name: "Test hub", credential: HubCredential(address: address, token: token))
}

/// Returns once `condition` holds, re-checking whenever an observable value
/// it read changes.
///
/// A wait can never hang a run: when `condition` still fails after `limit`
/// of real time, this records an issue at the caller's line, naming
/// `waitingFor` when given, and returns. It also returns, recording nothing,
/// when its task is cancelled, which is how a test's time limit ends it. The
/// default bound sits under the suites' one-minute limit, so a wait that
/// fails is reported as itself rather than as a time-out.
///
/// The condition is only looked at again when something it read through
/// Observation changes. One that came to hold with no such change is
/// reported at the bound too: it reads state this wait cannot see change,
/// and a test must not pass by sitting out the bound.
@MainActor
func eventually(
    _ waitingFor: String? = nil,
    within limit: Duration = .seconds(30),
    fileID: String = #fileID,
    filePath: String = #filePath,
    line: Int = #line,
    column: Int = #column,
    _ condition: @escaping @MainActor () -> Bool
) async {
    if condition() { return }
    let waker = Waker()
    // Ends the wait at the bound, however long nothing observable changes.
    let bound = Task.detached {
        try? await Task.sleep(for: limit)
        waker.expire()
    }
    defer { bound.cancel() }
    while !condition() {
        let round = waker.nextRound()
        await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                waker.arm(continuation, for: round)
                withObservationTracking {
                    _ = condition()
                } onChange: {
                    waker.wake(round)
                }
            }
        } onCancel: {
            waker.wake(round)
        }
        if Task.isCancelled { return }
        if waker.isExpired {
            let outcome =
                condition()
                ? "the condition came to hold without any observed change, so the wait saw it only at its bound of \(limit)"
                : "the condition did not hold within \(limit)"
            Issue.record(
                "\(waitingFor.map { "\($0): " } ?? "")\(outcome)",
                sourceLocation: SourceLocation(fileID: fileID, filePath: filePath, line: line, column: column)
            )
            return
        }
    }
}

/// One `eventually` call's wake-ups. Each round of waiting resumes exactly
/// once, by whichever comes first of an observed change, the task's
/// cancellation, and the bound expiring, and whether that comes before or
/// after the round's continuation is armed.
private final class Waker: Sendable {
    private struct State {
        var round = 0
        var woken = false
        var expired = false
        var continuation: CheckedContinuation<Void, Never>?
    }

    private let state = Mutex(State())

    var isExpired: Bool {
        state.withLock { $0.expired }
    }

    func nextRound() -> Int {
        state.withLock { state in
            state.round += 1
            state.woken = state.expired
            return state.round
        }
    }

    func arm(_ continuation: CheckedContinuation<Void, Never>, for round: Int) {
        let alreadyWoken = state.withLock { state -> Bool in
            if state.round != round || state.woken { return true }
            state.continuation = continuation
            return false
        }
        if alreadyWoken { continuation.resume() }
    }

    /// Wakes `round`; a wake-up for an earlier round is stale and ignored.
    func wake(_ round: Int) {
        let waiting = state.withLock { state -> CheckedContinuation<Void, Never>? in
            guard state.round == round else { return nil }
            state.woken = true
            defer { state.continuation = nil }
            return state.continuation
        }
        waiting?.resume()
    }

    func expire() {
        let waiting = state.withLock { state -> CheckedContinuation<Void, Never>? in
            state.expired = true
            state.woken = true
            defer { state.continuation = nil }
            return state.continuation
        }
        waiting?.resume()
    }
}
