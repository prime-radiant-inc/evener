import AppWire
import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/state/mutation/dispatcher.ts, as
// mobile-native's NativeMutationRuntime configures it: no payload hydration
// (the bytes live in the record), no clear or note response hooks, and no
// legacy journal replay of accepted copies (native never replays; the status
// call stands behind its feature flag instead).

/// The calls the mutation layer makes. `HubSession` is the production one.
@MainActor
public protocol MutationTransport: AnyObject {
    /// Sends `method` and returns its decoded result, or throws
    /// `WireCallError` when the hub refuses and another error when no answer
    /// came.
    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R
    /// The features the hub declared in its newest handshake.
    var features: FeatureSet { get }
}

// `request` is the one `HubSession` already has for `ThreadWire`.
extension HubSession: MutationTransport {}

/// Whether a refusal settled the wire for good: the session journaled the
/// rejection, so no attempt of the id can ever apply. Every other refusal
/// (one the hub made before the session journaled anything, or one that
/// names no mutation) leaves an earlier attempt free to land
/// (dispatcher.ts: "unmarked means uncertain").
func isJournaledRejection(_ error: any Error) -> Bool {
    guard let error = error as? WireCallError else { return false }
    return error.errorData?.cause == ErrorCause.journaledRejection
}

/// Sends durable records one at a time per target, first in first out, and
/// writes each outcome back before the next send.
@MainActor
final class MutationDispatcher {
    /// Called when a Clear settled, with the conversation that its receipt
    /// names.
    private let cleared: (_ clear: MutationRecord, _ replacement: MutationTarget?) -> Void
    private let store: MutationOutboxStore
    /// The transport a target may dispatch on now, or nil while it is closed.
    private let transport: (_ targetRef: String) -> (any MutationTransport)?
    /// Called when an outcome nobody can vouch for parks a record: the target
    /// stays closed until an authoritative read settles it.
    private let onBlocked: (_ targetRef: String) -> Void
    /// Called when the hub refused to steer a queued message for good.
    private let onRefusedPromotion: (_ targetRef: String) -> Void
    /// Called when the hub refused a record for good and no attempt of it can
    /// have landed.
    private let onRefused: (_ record: MutationRecord) -> Void

    private var running: [String: Task<Void, Never>] = [:]
    private var requestedRuns: [String: Int] = [:]
    /// The records whose request is out and may still be answered.
    private(set) var attempting: Set<String> = []

    /// The hub caps one status request at 64 ids.
    static let statusBatchSize = 64

    init(
        store: MutationOutboxStore,
        transport: @escaping (_ targetRef: String) -> (any MutationTransport)?,
        cleared: @escaping (_ clear: MutationRecord, _ replacement: MutationTarget?) -> Void,
        onBlocked: @escaping (_ targetRef: String) -> Void,
        onRefusedPromotion: @escaping (_ targetRef: String) -> Void,
        onRefused: @escaping (_ record: MutationRecord) -> Void
    ) {
        self.store = store
        self.cleared = cleared
        self.transport = transport
        self.onBlocked = onBlocked
        self.onRefusedPromotion = onRefusedPromotion
        self.onRefused = onRefused
    }

    /// Dispatches each target's waiting rows; returns when every target's
    /// pass has stopped.
    func dispatch(_ targetRefs: some Sequence<String>) async {
        await withTaskGroup(of: Void.self) { group in
            for targetRef in Set(targetRefs) {
                group.addTask { await self.dispatchTarget(targetRef) }
            }
        }
    }

    private func dispatchTarget(_ targetRef: String) async {
        requestedRuns[targetRef, default: 0] += 1
        if let existing = running[targetRef] {
            await existing.value
            return
        }
        let run = Task { await self.runTarget(targetRef) }
        running[targetRef] = run
        await run.value
    }

    private func runTarget(_ targetRef: String) async {
        defer {
            running[targetRef] = nil
            requestedRuns[targetRef] = nil
        }
        var observed = 0
        repeat {
            observed = requestedRuns[targetRef] ?? 0
            // A transport outcome owns its stop even when a wake arrived
            // during the attempt; only a closed gate or an empty FIFO honors
            // a newer request.
            guard await drainTarget(targetRef) else { return }
        } while observed != (requestedRuns[targetRef] ?? 0)
    }

    /// True lets a newer request run another pass; false keeps the pacing of
    /// a transient or uncertain outcome.
    private func drainTarget(_ targetRef: String) async -> Bool {
        while true {
            guard let transport = transport(targetRef) else { return true }
            guard let record = store.nextDispatchable(targetRef) else { return true }
            // Attempt evidence is durable before anything goes out, so a
            // reload never mistakes a possibly-delivered request for an unsent
            // one. A write that fails sends nothing.
            guard let marked = try? store.markAttempted(record.clientMutationId) else { return false }
            guard marked else { continue }
            guard self.transport(targetRef) === transport else { return true }
            attempting.insert(record.clientMutationId)
            let outcome = await attempt(record, on: transport)
            attempting.remove(record.clientMutationId)
            if outcome == .stop { return false }
        }
    }

    private enum AttemptOutcome {
        case advance
        case stop
    }

    private func attempt(_ record: MutationRecord, on transport: any MutationTransport) async -> AttemptOutcome {
        let receipt: MutationReceipt
        do {
            receipt = try await Self.send(record.payload, on: transport)
        } catch {
            return applyFailure(error, to: record)
        }
        guard isAppliedReceipt(receipt, wireId: record.wireId) else { return .stop }
        do {
            // A drain's receipt names the queued messages it consumed. They
            // settle before the drain's own record does: if that write fails,
            // the drain stays submitting, its resend replays, and the replay's
            // receipt names them again.
            if record.payload.consumesQueueEntries {
                let consumed = validConsumedClientMutationIds(receipt.consumedClientMutationIds)
                if !consumed.isEmpty { try reconcileIdentities(consumed) }
            }
            let replacement = record.payload.isClear && !receipt.threadId.isEmpty
                ? MutationTarget(ref: record.targetRef, threadId: receipt.threadId, instanceId: receipt.instanceId.nonEmpty)
                : nil
            try store.settleReceipt(
                record.clientMutationId,
                projectionState: receipt.projectionState,
                queueEntryIds: receipt.queueEntryIds,
                replacement: replacement
            )
            if record.payload.isClear { cleared(record, replacement) }
        } catch {
            return .stop
        }
        return .advance
    }

    private func applyFailure(_ error: any Error, to record: MutationRecord) -> AttemptOutcome {
        switch MutationFailureDisposition.classify(
            error, wireId: record.wireId, isClear: record.payload.isClear, isStop: record.payload.isStop
        ) {
        case .nothingLeft:
            do { try store.settleApplied(record.clientMutationId) } catch { return .stop }
            return .advance
        case .keepAndStop:
            return .stop
        case .recover(let kind, let reason):
            let uncertain = kind == .rejected && !isJournaledRejection(error)
            guard let moved = try? store.transferToRecovery(
                record.clientMutationId, kind: kind, reason: reason, deliveryUncertain: uncertain
            ) else {
                return .stop
            }
            // A refusal settles its own attempt, so it is final when that was
            // the only one, even where the session journaled nothing.
            if kind == .rejected, !uncertain || moved.unresolvedAttempts == 1 { onRefused(moved) }
            if case .promote = record.payload { onRefusedPromotion(record.targetRef) }
            return .advance
        case .transientRefusal:
            _ = try? store.unmarkAttempted(record.clientMutationId)
            return .stop
        case .blockUnknown:
            _ = try? store.markUnknown(record.clientMutationId)
            onBlocked(record.targetRef)
            return .stop
        }
    }

    static func send(_ payload: MutationPayload, on transport: any MutationTransport) async throws -> MutationReceipt {
        switch payload {
        case .start(let params): try await transport.request(.turnStart, params).receipt
        case .steer(let params): try await transport.request(.turnSteer, params).receipt
        case .queue(let params): try await transport.request(.turnQueue, params).receipt
        case .drain(let params): try await transport.request(.turnDrainAsSteer, params).receipt
        case .promote(let params): try await transport.request(.turnPromoteQueuedAsSteer, params).receipt
        case .interrupt(let params): try await transport.request(.turnInterrupt, params).receipt
        case .humanNote(let params): try await transport.request(.notesHumanSet, params).receipt
        case .clear(let params): try await transport.request(.threadClear, params).receipt
        }
    }

    // MARK: Settling

    /// Settles every record that carries one of `ids`: the hub applied it.
    func reconcileIdentities(_ ids: some Sequence<String>) throws {
        for id in Set(ids) { try store.settleApplied(id) }
    }

    /// Asks a status-capable hub about accepted copies an authoritative read
    /// did not name, and settles those it reports removed or reflected. Only
    /// behind `features.mutationStatusV1`; an older hub answers nothing here.
    /// Returns false when a request failed, so the caller asks again later.
    @discardableResult
    func reconcileAcceptedCopies(
        _ targetRef: String,
        authoritativeIds: Set<String>,
        on transport: any MutationTransport
    ) async -> Bool {
        guard transport.features.mutationStatusV1 else { return true }
        let candidates = store.accepted(for: targetRef).filter {
            $0.payload.isPendingTurn && !authoritativeIds.contains($0.clientMutationId)
        }
        var succeeded = true
        // A ref can be reused by a new thread. Each record's journal owns its receipt.
        let journals = Dictionary(grouping: candidates) { $0.threadId?.trimmed ?? "" }
        let batches = journals.values.sorted { $0[0].intentSequence < $1[0].intentSequence }.flatMap { journal in
            stride(from: 0, to: journal.count, by: Self.statusBatchSize).map { start in
                journal[start..<min(start + Self.statusBatchSize, journal.count)]
            }
        }
        for batch in batches {
            do {
                let response = try await transport.request(
                    .evenerMutationStatus,
                    MutationStatusParams(ref: targetRef, threadId: batch.first?.threadId?.trimmed ?? "",
                                         clientMutationIds: batch.map(\.wireId))
                )
                let terminal = Set(
                    response.receipts
                        .filter { $0.projectionState == .removed || $0.projectionState == .reflected }
                        .map(\.clientMutationId)
                )
                try reconcileIdentities(batch.filter { terminal.contains($0.wireId) }.map(\.clientMutationId))
            } catch {
                // A missing method after a failed batch must not hide that
                // failure; on its own it means there is nothing to ask.
                if isMethodNotFound(error) { return succeeded }
                succeeded = false
            }
        }
        return succeeded
    }
}
