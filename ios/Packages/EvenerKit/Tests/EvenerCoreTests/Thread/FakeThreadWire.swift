import AppWire
import AppWireTypes
import Foundation
import Observation
@testable import EvenerCore

/// A scripted hub for thread sync: records every call, answers from a
/// responder per method, and holds a call the responder does not answer until
/// the test resolves or rejects it.
///
/// An answer is applied in its own turn, as `ThreadWire` promises: at once
/// for a responder's answer, and inside `resolve` for a held call, before
/// the test's next line can feed a notification.
@MainActor
@Observable
final class FakeThreadWire: ThreadWire {
    struct Call {
        let index: Int
        let method: String
        let params: JSONValue

        func decoded<P: Decodable>(_ type: P.Type) throws -> P {
            try params.decode(P.self)
        }
    }

    enum Answer {
        case value(JSONValue)
        case failure(any Error)
        /// Held until `resolve` or `reject`.
        case hold
    }

    var isConnectionReady = true
    var offersHistoryOutlines = false
    private(set) var calls: [Call] = []
    @ObservationIgnored var responders: [String: @MainActor (Call) -> Answer] = [:]
    /// Each held call's way out: applies a resolved answer, then resumes the
    /// caller.
    @ObservationIgnored private var held: [Int: @MainActor (Result<JSONValue, any Error>) -> Void] = [:]
    private(set) var heldCalls: Set<Int> = []

    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        try await request(method, params, apply: { _ in })
    }

    func request<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        let call = Call(index: calls.count, method: method.name, params: try JSONValue(encoding: params))
        calls.append(call)
        switch responders[method.name]?(call) ?? .hold {
        case .value(let answer):
            let result = try answer.decode(R.self)
            apply(result)
            return result
        case .failure(let error):
            throw error
        case .hold:
            heldCalls.insert(call.index)
            return try await withCheckedThrowingContinuation { continuation in
                held[call.index] = { outcome in
                    let result = outcome.flatMap { value in Result { try value.decode(R.self) } }
                    if case .success(let value) = result { apply(value) }
                    continuation.resume(with: result)
                }
            }
        }
    }

    func calls(to method: String) -> [Call] {
        calls.filter { $0.method == method }
    }

    /// Answers `method` with what `answer` returns, holding the call when it
    /// returns nil.
    func respond<P, R: Encodable>(to method: WireMethod<P, R>, with answer: @escaping @MainActor (Call) -> R?) {
        responders[method.name] = { call in
            guard let value = answer(call) else { return .hold }
            return (try? JSONValue(encoding: value)).map(Answer.value) ?? .failure(FakeWireError.unencodable)
        }
    }

    func fail<P, R>(_ method: WireMethod<P, R>, with error: any Error) {
        responders[method.name] = { _ in .failure(error) }
    }

    func resolve(_ index: Int, with value: some Encodable) throws {
        let answer = try JSONValue(encoding: value)
        guard let finish = held.removeValue(forKey: index) else { throw FakeWireError.notHeld(index) }
        heldCalls.remove(index)
        finish(.success(answer))
    }

    func reject(_ index: Int, with error: any Error) throws {
        guard let finish = held.removeValue(forKey: index) else { throw FakeWireError.notHeld(index) }
        heldCalls.remove(index)
        finish(.failure(error))
    }

    /// Returns once `index` is a held call.
    func waitUntilHeld(_ index: Int) async {
        await eventually { self.heldCalls.contains(index) }
    }
}

enum FakeWireError: Error, Equatable {
    case notHeld(Int)
    case unencodable
    case scripted
}

/// The history read every scripted hub answers by default: the thread a
/// subscription test reads.
func subscriptionThread(
    id: String = "wire-root",
    sessionId: String = "root-session",
    status: String = "idle",
    askPending: Bool = false,
    awaitingAnswer: Bool = false,
    escalations: [String] = []
) -> ThreadHistoryReadResponse {
    ThreadHistoryReadResponse(
        thread: WireThread(
            id: id,
            sessionId: sessionId,
            status: ThreadStatus(type: status),
            evener: EvenerThread(
                ref: "ref_a",
                askPending: askPending,
                awaitingAnswer: awaitingAnswer,
                pendingEscalations: escalations.map {
                    SandboxEscalationRequested(threadId: id, ref: "ref_a", escalationId: $0, tool: "read_file")
                }
            )
        )
    )
}
