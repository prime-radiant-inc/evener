@testable import AppWire
import AppWireTypes
import Foundation
import Synchronization
@testable import EvenerCore

/// A connection that answers each method from a handler the test installs,
/// records every call, and lets the test say when it is connected.
@MainActor
final class FakeHubConnection: MutationConnection {
    typealias Handler = @MainActor (_ params: JSONValue) async throws -> JSONValue

    struct Call {
        let method: String
        let params: JSONValue
    }

    var isConnected = true
    var generation = 1
    var features = FeatureSet()
    private(set) var calls: [Call] = []
    var handlers: [String: Handler] = [:]
    private var generationListener: AsyncStream<Int>.Continuation?
    private var notificationListener: AsyncStream<ConnectionEvent>.Continuation?

    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        let encoded = try JSONValue(encoding: params)
        calls.append(Call(method: method.name, params: encoded))
        guard let handler = handlers[method.name] else { throw HubConnectionError.timedOut }
        return try await handler(encoded).decode(R.self)
    }

    func on<P: Decodable, R: Encodable>(_ method: WireMethod<P, R>, _ answer: @escaping @MainActor (P) async throws -> R) {
        handlers[method.name] = { params in
            try JSONValue(encoding: try await answer(params.decode(P.self)))
        }
    }

    func resumeForSend(_ ref: String, whileRequested: @MainActor () -> Bool) async throws -> WireThread {
        guard whileRequested() else { throw CancellationError() }
        return try await request(.threadResume, ThreadResumeParams(ref: ref)).thread
    }

    func generations() -> AsyncStream<Int> {
        let (stream, continuation) = AsyncStream.makeStream(of: Int.self)
        generationListener = continuation
        return stream
    }

    func notifications() async -> AsyncStream<ConnectionEvent> {
        let (stream, continuation) = AsyncStream.makeStream(of: ConnectionEvent.self)
        notificationListener = continuation
        return stream
    }

    /// Whether someone hears what `push` sends.
    var isFollowed: Bool { notificationListener != nil }

    /// Sends `params` the way the hub pushes `notification`.
    func push<P: Encodable>(_ notification: WireNotification<P>, _ params: P) throws {
        let body = String(decoding: try JSONEncoder().encode(params), as: UTF8.self)
        guard let frame = WireFrame(Data(#"{"method":"\#(notification.name)","params":\#(body)}"#.utf8)) else {
            throw HubConnectionError.timedOut
        }
        notificationListener?.yield(
            .notification(HubNotification(method: notification.name, generation: generation, frame: frame)))
    }

    func calls(to method: WireMethod<some Any, some Any>) -> [JSONValue] {
        calls.filter { $0.method == method.name }.map(\.params)
    }

    func params<P: Decodable>(of method: WireMethod<P, some Any>) throws -> [P] {
        try calls(to: method).map { try $0.decode(P.self) }
    }
}

/// A suspended answer the test releases by hand.
@MainActor
final class Gate {
    private var waiters: [CheckedContinuation<Void, Never>] = []
    private(set) var arrivals = 0

    func wait() async {
        arrivals += 1
        await withCheckedContinuation { waiters.append($0) }
    }

    func open() {
        let pending = waiters
        waiters.removeAll()
        for waiter in pending { waiter.resume() }
    }
}

let testTarget = MutationTarget(ref: "local:s1", threadId: "thread-1", instanceId: "instance-1")

func historyRead(
    ref: String = "local:s1",
    status: String = ThreadStatusValue.idle,
    authoritative: Bool = true,
    queued: [String] = [],
    pending: [String] = [],
    recorded: [String] = [],
    resumeRequired: Bool = false,
    harness: String = "",
    capabilities: ThreadCapabilities = ThreadCapabilities()
) -> ThreadHistoryReadResponse {
    var evener = EvenerThread()
    evener.ref = ref
    evener.instanceId = "instance-1"
    evener.capabilities = capabilities
    evener.mutationStateAuthoritative = authoritative
    evener.resumeRequired = resumeRequired
    evener.harness = harness
    evener.queue = QueueState(clientMutationIds: queued)
    evener.pendingMutations = pending.map { PendingMutation(clientMutationId: $0) }
    var thread = WireThread()
    thread.id = "thread-1"
    thread.status = ThreadStatus(type: status)
    thread.evener = evener
    if !recorded.isEmpty {
        var turn = Turn()
        turn.id = "turn-1"
        turn.items = recorded.map { id in
            var item = ThreadItem()
            item.id = "item-\(id)"
            item.type = ThreadItemTypeValue.userMessage
            item.clientMutationId = id
            return item
        }
        thread.turns = [turn]
    }
    var response = ThreadHistoryReadResponse()
    response.thread = thread
    return response
}

func receipt(
    _ clientMutationId: String,
    projection: MutationProjectionState = .pending,
    disposition: MutationDisposition = .applied,
    queueEntryIds: [String] = [],
    consumed: [String] = []
) -> MutationReceipt {
    MutationReceipt(
        clientMutationId: clientMutationId,
        disposition: disposition,
        threadId: "thread-1",
        turnId: "turn-1",
        queueEntryIds: queueEntryIds,
        projectionState: projection,
        consumedClientMutationIds: consumed
    )
}

/// A hub error carrying mutation data.
func mutationError(
    _ clientMutationId: String?,
    outcome: MutationOutcome,
    retry: RetryDisposition = RetryDisposition(rawValue: ""),
    code: Int = -32000,
    message: String = "refused",
    cause: String = ""
) -> WireCallError {
    let data = ErrorData(
        clientMutationId: clientMutationId ?? "", mutationOutcome: outcome, retryDisposition: retry, cause: cause
    )
    return WireCallError(code: code, message: message, data: try? JSONValue(encoding: data))
}

/// A manual clock that counts the sleeps begun on it, so a test can tell a
/// loop that kept going from one that stopped.
final class CountingClock: SessionClock {
    let clock = ManualClock()
    private let started = Mutex(0)

    var sleepsBegun: Int { started.withLock { $0 } }

    func now() -> Duration { clock.now() }
    func wallTime() -> Date { clock.wallTime() }

    func sleep(until deadline: Duration) async throws {
        started.withLock { $0 += 1 }
        try await clock.sleep(until: deadline)
    }
}

/// Lets queued main-actor work run until `condition` holds, or gives up after
/// a bounded number of turns.
@MainActor
func settled(_ condition: () -> Bool) async -> Bool {
    for _ in 0..<500 {
        if condition() { return true }
        await Task.yield()
    }
    return condition()
}
