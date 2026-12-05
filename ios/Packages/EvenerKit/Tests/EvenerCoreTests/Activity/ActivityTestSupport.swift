import AppWire
import AppWireTypes
import Foundation
import Observation
@testable import EvenerCore

/// A hub whose answers are closures the test sets per method, and whose
/// events the test emits. Every call is recorded in order.
@MainActor
@Observable
final class FakeActivityHub: ActivityHub {
    struct Call {
        let method: String
        let params: any Sendable
    }

    var isConnected = true
    var generation = 1
    private(set) var calls: [Call] = []
    @ObservationIgnored private var handlers: [String: (any Sendable) async throws -> any Sendable] = [:]
    @ObservationIgnored private var listeners: [AsyncStream<ActivityHubEvent>.Continuation] = []

    /// Answers `method` with `handler` from now on.
    func on<P, R>(_ method: WireMethod<P, R>, _ handler: @escaping (P) async throws -> R) {
        handlers[method.name] = { params in try await handler(params as! P) }
    }

    func call<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        calls.append(Call(method: method.name, params: params))
        guard let handler = handlers[method.name] else { throw HubConnectionError.notConnected }
        return try await handler(params) as! R
    }

    func activityEvents() -> AsyncStream<ActivityHubEvent> {
        let (stream, continuation) = AsyncStream.makeStream(of: ActivityHubEvent.self)
        listeners.append(continuation)
        return stream
    }

    func emit(_ event: ActivityHubEvent) {
        for listener in listeners { listener.yield(event) }
    }

    func emit(_ notification: ActivityNotification) {
        emit(.notification(notification))
    }

    func count<P, R>(_ method: WireMethod<P, R>) -> Int {
        calls.filter { $0.method == method.name }.count
    }

    /// The params of every call to `method`, in order.
    func sent<P, R>(_ method: WireMethod<P, R>) -> [P] {
        calls.filter { $0.method == method.name }.map { $0.params as! P }
    }
}

/// A shared subscription stand-in: leases report `metadata`, count their
/// subscribing reads, and release once.
@MainActor
@Observable
final class FakeSubscriptions: ThreadSubscriptions {
    var metadata: ThreadSubscriptionMetadata?
    /// What a lease's ensure throws, when set.
    @ObservationIgnored var ensureError: (any Error)?
    /// Runs on every lease read, before it answers; a test can update
    /// `metadata` or throw here.
    @ObservationIgnored var onRead: () async throws -> Void = {}
    private(set) var ensures = 0
    private(set) var reads: [ThreadReadParams] = []
    private(set) var acquired = 0
    private(set) var released = 0

    func acquire(_ ref: String) -> any ThreadSubscriptionLease {
        acquired += 1
        return Lease(owner: self)
    }

    @MainActor
    final class Lease: ThreadSubscriptionLease {
        private weak var owner: FakeSubscriptions?
        private var isReleased = false

        init(owner: FakeSubscriptions) {
            self.owner = owner
        }

        func ensure() async throws {
            guard let owner else { return }
            owner.ensures += 1
            if let error = owner.ensureError { throw error }
        }

        func read(_ params: ThreadReadParams) async throws -> ThreadHistoryReadResponse {
            guard let owner else { return ThreadHistoryReadResponse() }
            owner.reads.append(params)
            try await owner.onRead()
            return ThreadHistoryReadResponse()
        }

        var metadata: ThreadSubscriptionMetadata? {
            isReleased ? nil : owner?.metadata
        }

        func release() {
            guard !isReleased else { return }
            isReleased = true
            owner?.released += 1
        }
    }
}

/// Keeps observations alive for a whole test: dropping one releases its demand.
@MainActor
final class HeldDemand {
    private var observations: [ActivityObservation] = []

    func keep(_ observation: ActivityObservation) {
        observations.append(observation)
    }
}

/// A reply the test holds back until it decides what it is.
@MainActor
@Observable
final class Held<Value: Sendable> {
    @ObservationIgnored private var waiters: [CheckedContinuation<Result<Value, any Error>, Never>] = []
    @ObservationIgnored private var outcome: Result<Value, any Error>?
    private(set) var entered = 0

    func value() async throws -> Value {
        entered += 1
        if let outcome { return try outcome.get() }
        let result = await withCheckedContinuation { waiters.append($0) }
        return try result.get()
    }

    func resolve(_ value: Value) {
        finish(.success(value))
    }

    func fail(_ error: any Error) {
        finish(.failure(error))
    }

    private func finish(_ result: Result<Value, any Error>) {
        outcome = result
        let pending = waiters
        waiters = []
        for waiter in pending { waiter.resume(returning: result) }
    }
}

let activityRef = "remote:session"

func activityContext(
    epoch: String = "epoch-1",
    sessionId: String = "session",
    ref: String = activityRef,
    ancestryKnown: Bool = true
) -> SessionActivityContext {
    SessionActivityContext(
        ref: ref, sessionId: sessionId, rootRef: activityRef, ancestryKnown: ancestryKnown, epoch: epoch,
        availability: "live"
    )
}

func activitySummary(
    scope: SessionActivityScope = .session,
    context: SessionActivityContext = activityContext(),
    jobs: SessionActivityCounts = SessionActivityCounts(known: true, total: 201, active: 2, failed: 1, completed: 198),
    issues: [SessionActivityIssue] = []
) -> SessionActivitySummary {
    SessionActivitySummary(
        issues: issues,
        context: context,
        scope: scope,
        delegates: SessionActivityCounts(known: false),
        jobs: jobs,
        watches: SessionActivityCounts(known: true)
    )
}

func activityJob(_ jobId: String = "shell-1", status: String = "running", ownerRef: String = activityRef) -> JobActivityJob {
    JobActivityJob(
        jobId: jobId, ownerSessionId: "session", ownerRef: ownerRef, type: "shell", status: status,
        terminal: status != "running", background: true, description: jobId, startedAt: "2026-09-30T12:00:00Z"
    )
}

func activityDelegate(
    _ delegateId: String = "delegate-1",
    childRef: String? = nil,
    ownerRef: String = activityRef,
    revision: UInt = 1,
    terminal: Bool = true
) -> SessionDelegate {
    SessionDelegate(
        runGeneration: 1, projectionRevision: revision, delegateId: delegateId, ownerRef: ownerRef,
        rootRef: activityRef, childRef: childRef ?? "remote:\(delegateId)", description: "work", task: "inspect",
        type: "delegate", lifecycle: "idle", phase: "done", status: terminal ? "completed" : "running",
        terminal: terminal, resumable: true
    )
}

func jobsPage(
    _ jobs: [JobActivityJob] = [activityJob()],
    next: String? = nil,
    epoch: String = "epoch-1",
    issues: [SessionActivityIssue] = [],
    complete: Bool? = nil,
    context: SessionActivityContext? = nil
) -> SessionJobsResponse {
    SessionJobsResponse(
        context: context ?? activityContext(epoch: epoch),
        scope: .session,
        page: SessionActivityPage(nextCursor: next ?? "", complete: complete ?? (next == nil), issues: issues),
        jobs: jobs
    )
}

func delegatesPage(
    _ delegates: [SessionDelegate] = [activityDelegate()],
    next: String? = nil,
    scope: SessionActivityScope = .session,
    epoch: String = "epoch-1",
    complete: Bool? = nil
) -> SessionDelegatesResponse {
    SessionDelegatesResponse(
        context: activityContext(epoch: epoch),
        scope: scope,
        page: SessionActivityPage(nextCursor: next ?? "", complete: complete ?? (next == nil)),
        delegates: delegates
    )
}

func watchesPage(_ watches: [SessionWatch] = [], scope: SessionActivityScope = .session) -> SessionWatchesResponse {
    SessionWatchesResponse(
        context: activityContext(), scope: scope, page: SessionActivityPage(complete: true), watches: watches
    )
}

/// A hub answering every activity read the way a healthy session does.
@MainActor
func activityHub() -> FakeActivityHub {
    let hub = FakeActivityHub()
    hub.on(.evenerThreadActivityRead) { params in activitySummary(scope: params.scope) }
    hub.on(.evenerThreadDelegatesList) { params in delegatesPage(scope: params.scope) }
    hub.on(.evenerThreadJobsList) { _ in jobsPage() }
    hub.on(.evenerThreadWatchesList) { params in watchesPage(scope: params.scope) }
    return hub
}

func wireError(_ info: ErrorInfo, code: Int = -32602, extra: [String: JSONValue] = [:]) -> WireCallError {
    var data = extra
    data["evenerErrorInfo"] = .string(info.rawValue)
    return WireCallError(code: code, message: "refused", data: .object(data))
}

struct TransientError: Error {}

func activityChanged(
    _ resources: [SessionActivityResource],
    sessionId: String = "session",
    ref: String = activityRef
) -> ActivityNotification {
    .activityChanged(SessionActivityChangedParams(threadId: "session", ref: ref, sessionId: sessionId, resources: resources))
}

func runtimeMetadata(
    threadId: String = "wire-root",
    sessionId: String = "session",
    escalations: [String] = []
) -> ThreadSubscriptionMetadata {
    ThreadSubscriptionMetadata(
        threadId: threadId, sessionId: sessionId, status: ThreadStatus(type: "idle"), askPending: false,
        approvalPending: escalations.isEmpty ? nil : true, pendingEscalationIds: escalations
    )
}
