import AppWire
import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/state/mutation/dispatcher.ts (the
// receipt check and the error table), settledIdentities.ts,
// transcriptHistory.ts collectAuthoritativeMutationIds, and the per-kind
// receipt rules of mobile-native/src/conversation/services/conversation.ts
// decodeMutationResult.

/// What the dispatcher does with a mutation whose request failed, decided by
/// the error alone (dispatcher.ts #attempt's catch).
enum MutationFailureDisposition: Equatable {
    /// Leave the row submitting with its attempt evidence and stop this pass.
    /// A later ready or scan sends it again under the same id. Timeouts, lost
    /// connections, automatically retryable unknown outcomes, and refusals
    /// that name another mutation land here.
    case keepAndStop
    /// The hub refused it for good: move it to recovery and go on to the next.
    case recover(MutationRecoveryKind, reason: String?)
    /// The hub refused this attempt in band without queueing it: roll the
    /// attempt back and stop, so a later scan sends it again.
    case transientRefusal
    /// A refused Stop found nothing left to stop: settle it like an applied one.
    case nothingLeft
    /// Nobody can say whether it was applied: park it blockedUnknown, close
    /// its target until an authoritative read, and stop.
    case blockUnknown

    static func classify(
        _ error: any Error, wireId: String, isClear: Bool = false, isStop: Bool = false
    ) -> MutationFailureDisposition {
        let wireError = error as? WireCallError
        let data = wireError?.errorData
        let namedId = data.flatMap { $0.clientMutationId.isEmpty ? nil : $0.clientMutationId }
        guard namedId == wireId, let data else {
            // A refusal that names no mutation can still be final: the hub
            // refused the request's shape before running any of it, so an
            // identical retry can only get the same answer. A Clear the hub
            // finds unavailable is final too: what keeps it out, such as a
            // question to the person, can need the messages behind it.
            if namedId == nil, let wireError,
               refusedBeforeRunning(wireError) || (isClear && refusedAsUnavailable(wireError)) {
                return .recover(.rejected, reason: rejectionReason(wireError, data))
            }
            return .keepAndStop
        }
        switch data.mutationOutcome {
        case .notAccepted where data.retryDisposition == .automatic:
            return .transientRefusal
        case .notAccepted where isStop && data.retryDisposition == .noneValue && wireError.map(refusedStopAsIdle) == true:
            return .nothingLeft
        case .notAccepted:
            return .recover(.rejected, reason: wireError.flatMap { rejectionReason($0, data) })
        case .targetDeleted:
            return .recover(.orphaned, reason: nil)
        // The hub's persistenceUnavailable cause always carries a blocked
        // disposition (appwire/errors.go MutationUnknown), so the disposition
        // alone decides here.
        case .unknown where data.retryDisposition == .blocked:
            return .blockUnknown
        default:
            return .keepAndStop
        }
    }

    /// A Stop was refused because nothing runs that it could end: no turn, or
    /// no daemon that serves the session (errors.ts refusedStopAsIdle). A
    /// machine that is away answers the same, but to be retried automatically.
    static func refusedStopAsIdle(_ error: WireCallError) -> Bool {
        error.evenerErrorInfo == ErrorInfo.turnNotRunning.rawValue
            || error.evenerErrorInfo == ErrorInfo.sessionUnavailable.rawValue
    }

    /// The hub refused the request on its shape alone, before running any of
    /// it (errors.ts refusedBeforeRunning).
    static func refusedBeforeRunning(_ error: WireCallError) -> Bool {
        error.code == JSONRPCCode.invalidParams || error.code == JSONRPCCode.invalidRequest
    }

    /// The hub refused the request because the session does not offer the
    /// action now, as a hub does that names neither the mutation nor its
    /// outcome (errors.ts refusedAsUnavailable). Final only for a Clear, whose
    /// availability the hub checks before it does anything; it withholds a
    /// note save from a closing session too, and that one passes.
    static func refusedAsUnavailable(_ error: WireCallError) -> Bool {
        error.code == JSONRPCCode.unavailable && error.evenerErrorInfo == ErrorInfo.actionUnavailable.rawValue
            && error.mutationOutcome == nil
    }

    /// What to keep for a refused control: the hub's own sentence, else its
    /// error category, else the outcome.
    static func rejectionReason(_ error: WireCallError, _ data: ErrorData?) -> String? {
        let message = error.message.trimmingCharacters(in: .whitespacesAndNewlines)
        if !message.isEmpty { return message }
        if let info = error.evenerErrorInfo?.trimmingCharacters(in: .whitespacesAndNewlines), !info.isEmpty {
            return info
        }
        guard let outcome = data?.mutationOutcome.rawValue, !outcome.isEmpty else { return nil }
        return outcome
    }
}

/// Whether the hub answered "no such method" (errors.ts isMethodNotFound).
func isMethodNotFound(_ error: any Error) -> Bool {
    guard let error = error as? WireCallError else { return false }
    return error.code == JSONRPCCode.methodNotFound || error.evenerErrorInfo == ErrorInfo.methodNotFound.rawValue
}

/// The receipt a dispatched mutation must carry to count as applied: its own
/// wire id and an applied or replayed disposition.
func isAppliedReceipt(_ receipt: MutationReceipt, wireId: String) -> Bool {
    receipt.clientMutationId == wireId && (receipt.disposition == .applied || receipt.disposition == .replayed)
}

/// A drain's consumed ids, or none when any entry is blank: a malformed list
/// settles nothing rather than guessing.
func validConsumedClientMutationIds(_ ids: [String]) -> [String] {
    ids.allSatisfy { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty } ? ids : []
}

/// Every mutation id an authoritative read names: the daemon's pending
/// projection, the queue, every recorded item, and the rows a changes payload
/// refreshed. An id named here is present, never absent.
public func authoritativeMutationIds(thread: WireThread, changes: HistoryChanges?) -> Set<String> {
    var ids = Set<String>()
    for pending in thread.evener.pendingMutations where !pending.clientMutationId.isEmpty {
        ids.insert(pending.clientMutationId)
    }
    for id in thread.evener.queue.clientMutationIds where !id.isEmpty { ids.insert(id) }
    for item in thread.turns.flatMap(\.items) where !item.clientMutationId.isEmpty {
        ids.insert(item.clientMutationId)
    }
    for item in changes?.items ?? [] where !item.clientMutationId.isEmpty { ids.insert(item.clientMutationId) }
    for item in (changes?.turns ?? []).flatMap(\.items) where !item.clientMutationId.isEmpty {
        ids.insert(item.clientMutationId)
    }
    return ids
}

/// The ids a queue frame proves the daemon has moved past: the ids still
/// queued, and the ones this push's own transition consumed.
public func settledMutationIds(_ params: ThreadQueueChangedParams) -> [String] {
    params.queue.clientMutationIds + validConsumedClientMutationIds(params.consumedClientMutationIds)
}

/// The ids a history frame records: every item that carries one.
public func settledMutationIds(_ params: HistoryUpdatedParams) -> [String] {
    params.items.map(\.clientMutationId).filter { !$0.isEmpty }
}

// MARK: Strict receipts for direct calls

/// Which mutation a directly-made call's receipt answers, with the
/// projection state its receipt must report (conversation.ts
/// CANONICAL_MUTATION_PROJECTION).
public enum ReceiptKind: Hashable, Sendable {
    case send
    case queue
    case cancel
    case interrupt

    var expectedProjection: MutationProjectionState {
        switch self {
        case .send, .queue: .pending
        case .cancel: .removed
        case .interrupt: .reflected
        }
    }

    var requiresTurnId: Bool { self == .send || self == .interrupt }
    var requiresQueueEntryIds: Bool { self == .queue || self == .cancel }
}

/// Why a directly-made call's receipt is not proof it was applied.
public enum ReceiptRejection: Error, Hashable, Sendable {
    case correlationMismatch
    case notApplied
    case wrongProjection
    case missingThreadId
    case missingTurnId
    case invalidQueueEntryIds
    case instanceMismatch
}

/// Checks a receipt against the per-kind rules: it must answer this id, be
/// applied or replayed, report the kind's projection state, name a thread,
/// name a turn or non-empty queue entries where the kind requires one, and,
/// when it names an instance, name the expected one. The generated types
/// decode leniently, so an absent field reads as empty and fails the same
/// check a missing key fails in the reference.
public func validateReceipt(
    _ receipt: MutationReceipt,
    kind: ReceiptKind,
    clientMutationId: String,
    expectedInstanceId: String
) throws(ReceiptRejection) {
    guard receipt.clientMutationId == clientMutationId else { throw .correlationMismatch }
    guard receipt.disposition == .applied || receipt.disposition == .replayed else { throw .notApplied }
    guard receipt.projectionState == kind.expectedProjection else { throw .wrongProjection }
    guard !receipt.threadId.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { throw .missingThreadId }
    if !receipt.instanceId.isEmpty, receipt.instanceId != expectedInstanceId { throw .instanceMismatch }
    if kind.requiresTurnId, receipt.turnId.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
        throw .missingTurnId
    }
    if kind.requiresQueueEntryIds {
        let ids = receipt.queueEntryIds
        if ids.isEmpty || ids.contains(where: { $0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }) {
            throw .invalidQueueEntryIds
        }
    }
}
