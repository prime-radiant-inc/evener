import AppWireTypes
import Foundation
import Observation

// Ported from mobile-native/src/mutationOutboxStorage.ts (MutationOutboxSQLite),
// the native implementation of the MutationOutboxStorage port in
// appwire-client/typescript/state/mutation/outbox.ts. Its contract is
// appwire-client/typescript/testing/mutationOutboxStorageConformance.ts.
//
// Every record lives in one snapshot saved under one Persistence key. A write
// changes a copy and saves the copy whole; only a save that succeeded becomes
// the current state. That makes every compound write (Stop's cancel, its
// epoch bump and its interrupt; a settlement across three stores) one atomic
// step, which is what SQLite savepoints gave the reference.

/// What a settle read makes of one provisional message.
enum ProvisionalDecision {
    /// It goes to `target` with this verb.
    case bind(ComposerVerb, to: MutationTarget)
    /// It waits with the refused messages, for this reason.
    case refuse(SettleRefusal)
}

/// The durable mutation records for one hub: the outbox waiting to be
/// applied, accepted copies waiting to be seen in a read, and recovery rows
/// the hub refused.
@MainActor
@Observable
public final class MutationOutboxStore {
    static func key(for hubID: UUID) -> String { "outbox.\(hubID.uuidString.lowercased())" }

    struct Snapshot: Codable, Equatable {
        var outbox: [MutationRecord] = []
        var accepted: [MutationRecord] = []
        var recovery: [MutationRecord] = []
        var targets: [String: TargetCounters] = [:]
    }

    struct TargetCounters: Codable, Equatable {
        var lastSequence = 0
        var stopEpoch = 0
        // The draft's ownership receipt outlives its mutation row settling.
        var submittedDraft: UUID?
    }

    public enum StoreError: Error, Equatable {
        case pairingBeingRemoved
        /// An enqueue named no target.
        case targetRequired
        /// The id generator repeated an id still held by a record.
        case duplicateMutationId(String)
    }

    private(set) var snapshot = Snapshot()
    public private(set) var readIssue: SavedWorkReadIssue? = .cannotRead

    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let key: String
    @ObservationIgnored private let makeID: () -> String
    @ObservationIgnored private let now: () -> Date
    @ObservationIgnored var canWrite: () -> Bool = { true }

    /// A read failure keeps the queue unavailable until it can be restored.
    public init(
        persistence: any Persistence,
        key: String,
        makeID: @escaping () -> String = ClientMutationID.make,
        now: @escaping () -> Date
    ) {
        self.persistence = persistence
        self.key = key
        self.makeID = makeID
        self.now = now
        retryRead()
    }

    func retryRead() {
        guard readIssue != nil else { return }
        do {
            snapshot = try persistence.load(Snapshot.self, forKey: key) ?? Snapshot()
            readIssue = nil
        } catch {
            readIssue = SavedWorkReadIssue(error)
        }
    }

    private func commit<T>(_ change: (inout Snapshot) throws -> T) throws -> T {
        guard canWrite() else { throw StoreError.pairingBeingRemoved }
        if let readIssue {
            // A Stop or Send pressed against the placeholder has no reliable queue epoch.
            retryRead()
            throw readIssue
        }
        var next = snapshot
        let result = try change(&next)
        if next != snapshot {
            try persistence.save(next, forKey: key)
            snapshot = next
        }
        return result
    }

    // MARK: Reads

    func hasSubmittedDraft(_ id: UUID, for ref: String) throws -> Bool {
        retryRead()
        if let readIssue { throw readIssue }
        return snapshot.targets[ref]?.submittedDraft == id
    }

    public func outbox(_ clientMutationId: String) -> MutationRecord? {
        snapshot.outbox.first { $0.clientMutationId == clientMutationId }
    }

    public func accepted(_ clientMutationId: String) -> MutationRecord? {
        snapshot.accepted.first { $0.clientMutationId == clientMutationId }
    }

    public func recovery(_ clientMutationId: String) -> MutationRecord? {
        snapshot.recovery.first { $0.clientMutationId == clientMutationId }
    }

    /// A target's outbox rows in sequence order.
    public func outbox(for targetRef: String) -> [MutationRecord] {
        snapshot.outbox.filter { $0.targetRef == targetRef }.sorted { $0.intentSequence < $1.intentSequence }
    }

    /// A target's accepted copies in sequence order.
    public func accepted(for targetRef: String) -> [MutationRecord] {
        snapshot.accepted.filter { $0.targetRef == targetRef }.sorted { $0.intentSequence < $1.intentSequence }
    }

    /// A target's recovery rows in sequence order.
    public func recovery(for targetRef: String) -> [MutationRecord] {
        snapshot.recovery.filter { $0.targetRef == targetRef }.sorted { $0.intentSequence < $1.intentSequence }
    }

    /// Every target with an outbox row or an accepted copy, sorted.
    public func targetRefs() -> [String] {
        Array(Set(snapshot.outbox.map(\.targetRef) + snapshot.accepted.map(\.targetRef))).sorted()
    }

    /// Every target with a promotion the hub refused.
    func refusedPromotionRefs() -> Set<String> {
        Set(snapshot.recovery.filter { if case .promote = $0.payload { true } else { false } }.map(\.targetRef))
    }

    /// The target's durable stop epoch; 0 for a target never stopped.
    public func stopEpoch(of targetRef: String) -> Int {
        snapshot.targets[targetRef]?.stopEpoch ?? 0
    }

    /// The FIFO head when it may go out: the lowest-sequence row still in
    /// play, unless that row's outcome is unknown or its target and verb are
    /// still provisional. A cancelled row never left the phone and never
    /// holds the line; an unknown one may already be applied, so everything
    /// behind it on the same target waits, as everything behind an unbound
    /// one does.
    public func nextDispatchable(_ targetRef: String) -> MutationRecord? {
        let head = outbox(for: targetRef).first(where: \.holdsItsPlace)
        guard let head, head.state == .submitting, head.provisional != true else { return nil }
        return head
    }

    /// Whether `targetRef` holds a provisional message waiting for a settle
    /// read to bind it. One a Stop holds waits for the person instead.
    public func awaitsBinding(_ targetRef: String) -> Bool {
        snapshot.outbox.contains { $0.targetRef == targetRef && $0.provisional == true && $0.state == .submitting }
    }

    // MARK: Enqueue

    /// A resumed daemon can replace the source identity. Move the journal
    /// as one write, preserving wire IDs and ordering after existing work.
    func adoptResumedTarget(_ target: MutationTarget, from ref: String, stopped: Bool) throws {
        try commit { snapshot in
            var counters = snapshot.targets[target.ref] ?? TargetCounters()
            func move(_ rows: inout [MutationRecord]) {
                let indices = rows.indices.filter {
                    let row = rows[$0]
                    return row.targetRef == ref && row.state != .canceled
                        && (ref != target.ref || (row.state == .submitting && !row.attempted))
                }
                    .sorted { rows[$0].intentSequence < rows[$1].intentSequence }
                for index in indices {
                    if stopped, rows[index].state == .submitting, !rows[index].attempted {
                        rows[index].state = .canceled
                    }
                    rows[index].resumeForSend = nil
                    rows[index].bind(to: target)
                    if ref != target.ref {
                        counters.lastSequence += 1
                        rows[index].targetRef = target.ref
                        rows[index].intentSequence = counters.lastSequence
                        rows[index].stopEpochAtEnqueue = counters.stopEpoch
                    }
                }
            }
            move(&snapshot.outbox)
            move(&snapshot.accepted)
            move(&snapshot.recovery)
            snapshot.targets[target.ref] = counters
        }
    }

    /// Binds the target's provisional messages, oldest first, in one write:
    /// each takes the target and verb `decide` gives it, wire id unchanged,
    /// or moves to recovery with the refusal `decide` gives. `decide` sees
    /// them in order, so it can count the sends it has already bound.
    func bindProvisional(_ targetRef: String, decide: (MutationRecord) -> ProvisionalDecision) throws {
        try commit { snapshot in
            let indices = snapshot.outbox.indices.filter {
                let row = snapshot.outbox[$0]
                return row.targetRef == targetRef && row.provisional == true && row.state == .submitting
            }
            .sorted { snapshot.outbox[$0].intentSequence < snapshot.outbox[$1].intentSequence }
            var refused: Set<String> = []
            for index in indices {
                var row = snapshot.outbox[index]
                row.provisional = nil
                switch decide(row) {
                case .bind(let verb, let target):
                    if case .start(let placeholder) = row.payload {
                        row.payload = MutationPayload(verb, to: target, input: placeholder.input)
                        row.payload.clientMutationId = row.clientMutationId
                    }
                    row.resumeForSend = verb.resumes ? true : nil
                    row.bind(to: target)
                    snapshot.outbox[index] = row
                case .refuse(let refusal):
                    row.recoveryKind = .rejected
                    row.settleRefusal = refusal
                    refused.insert(row.clientMutationId)
                    snapshot.recovery.append(row)
                }
            }
            snapshot.outbox.removeAll { refused.contains($0.clientMutationId) }
        }
    }

    /// Moves what the target's outbox still means to send or settle to
    /// recovery with `kind` and the hub's `reason`: no read will ever open the
    /// target for it. What went out with no answer may have been delivered. A
    /// Stop is done when the session is gone. A message a Stop held stays,
    /// since it already waits for the person.
    func refuseUnsettled(_ targetRef: String, kind: MutationRecoveryKind, reason: String? = nil) throws {
        try commit { snapshot in
            let refused = snapshot.outbox.filter {
                $0.targetRef == targetRef && ($0.state == .submitting || $0.state == .blockedUnknown)
            }
            guard !refused.isEmpty else { return }
            let ids = Set(refused.map(\.clientMutationId))
            snapshot.outbox.removeAll { ids.contains($0.clientMutationId) }
            snapshot.recovery += refused.compactMap { row in
                if kind == .orphaned, case .interrupt = row.payload { return nil }
                var row = row
                row.provisional = nil
                row.recoveryKind = kind
                row.recoveryReason = reason
                row.deliveryUncertain = row.attempted
                return row
            }
        }
    }

    /// Moves accepted messages no read can confirm to recovery, where the
    /// person can edit or discard them. Their delivery is uncertain: the hub
    /// accepted them as pending, but no read will show what became of them.
    func refuseAccepted(_ targetRef: String, kind: MutationRecoveryKind, reason: String? = nil) throws {
        try commit { snapshot in
            let refused = snapshot.accepted.filter {
                $0.targetRef == targetRef && $0.displayInput != nil
            }
            guard !refused.isEmpty else { return }
            let ids = Set(refused.map(\.clientMutationId))
            snapshot.accepted.removeAll { ids.contains($0.clientMutationId) }
            snapshot.recovery += refused.map { row in
                var row = row
                row.recoveryKind = kind
                row.recoveryReason = reason
                row.deliveryUncertain = true
                return row
            }
        }
    }

    /// Writes `intent` as a new outbox row with a fresh id. A barrier whose
    /// epoch a Stop has since passed makes the row commit cancelled.
    @discardableResult
    public func enqueue(_ intent: MutationIntent, barrier: MutationStopBarrier? = nil) throws -> MutationRecord {
        try enqueue(intent, barrier: barrier, clientMutationId: nil)
    }

    /// Writes `intent` as a new outbox row under `clientMutationId` when
    /// given, else a fresh id. Reusing the id of a refused message whose
    /// delivery is uncertain lets the hub's journal replay the resend instead
    /// of applying it twice; the id must be held by no record. Such a resend
    /// keeps the time the message was written at, `createdAt`.
    @discardableResult
    public func enqueue(
        _ intent: MutationIntent, barrier: MutationStopBarrier?, clientMutationId: String?, submittedDraft: UUID? = nil,
        createdAt: Date? = nil
    ) throws -> MutationRecord {
        guard !intent.targetRef.trimmingCharacters(in: .whitespaces).isEmpty else { throw StoreError.targetRequired }
        return try commit { snapshot in
            let epoch = snapshot.targets[intent.targetRef]?.stopEpoch ?? 0
            let cancelled = barrier.map { epoch > $0.stopEpoch } ?? false
            if let submittedDraft { snapshot.targets[intent.targetRef, default: TargetCounters()].submittedDraft = submittedDraft }
            return try insert(
                intent, state: cancelled ? .canceled : .submitting, id: clientMutationId ?? makeID(), createdAt: createdAt,
                into: &snapshot
            )
        }
    }

    /// Stop, as one write: cancels the target's rows that were never
    /// attempted, raises its stop epoch, and enqueues the interrupt. An
    /// attempted row may already be on the wire, so it stays as it is.
    @discardableResult
    public func enqueueInterruptAndCancel(_ intent: MutationIntent) throws -> MutationRecord {
        guard !intent.targetRef.trimmingCharacters(in: .whitespaces).isEmpty else { throw StoreError.targetRequired }
        return try commit { snapshot in
            Self.holdUnsentInputs(intent.targetRef, in: &snapshot)
            // The interrupt is the press the epoch records, so it captures the
            // epoch it just raised: a refusal of the interrupt itself
            // redelivers instead of cancelling its own Stop.
            return try insert(intent, state: .submitting, id: makeID(), into: &snapshot)
        }
    }

    /// Holds `ref`'s rows that never left the phone, as a Stop's own write
    /// does in its one atomic step: a shutdown or the person's own harness
    /// Resume writes this, and only the person's explicit "Send now"
    /// releases what it held. A row that went out keeps its receipts: the
    /// hold never touches an attempted row.
    public func cancelUnattempted(_ ref: String) throws {
        try commit { Self.holdUnsentInputs(ref, in: &$0) }
    }

    private static func holdUnsentInputs(_ ref: String, in snapshot: inout Snapshot) {
        for index in snapshot.outbox.indices
        where snapshot.outbox[index].targetRef == ref
            && (snapshot.outbox[index].state == .submitting || snapshot.outbox[index].state == .blockedUnknown)
            && !snapshot.outbox[index].attempted {
            snapshot.outbox[index].state = .canceled
        }
        snapshot.targets[ref, default: TargetCounters()].stopEpoch += 1
    }

    private func insert(
        _ intent: MutationIntent, state: MutationState, id: String, createdAt: Date? = nil, into snapshot: inout Snapshot
    ) throws -> MutationRecord {
        snapshot.targets[intent.targetRef, default: TargetCounters()].lastSequence += 1
        let counters = snapshot.targets[intent.targetRef] ?? TargetCounters()
        // An id is unique across all three stores: a record that moved on to
        // accepted or recovery still owns it, and a settlement keyed on the id
        // would otherwise reach the wrong record.
        let held = (snapshot.outbox + snapshot.accepted + snapshot.recovery).contains { $0.clientMutationId == id }
        if held { throw StoreError.duplicateMutationId(id) }
        let record = MutationRecord(
            intent: intent,
            clientMutationId: id,
            intentSequence: counters.lastSequence,
            createdAt: createdAt ?? now(),
            state: state,
            stopEpoch: counters.stopEpoch
        )
        snapshot.outbox.append(record)
        return record
    }

    // MARK: Attempts

    /// Records an attempt before the request goes out. Only a submitting row
    /// can be attempted.
    @discardableResult
    public func markAttempted(_ clientMutationId: String) throws -> Bool {
        try commit { snapshot in
            guard let index = snapshot.outbox.firstIndex(where: { $0.clientMutationId == clientMutationId }),
                snapshot.outbox[index].state == .submitting
            else { return false }
            snapshot.outbox[index].attempted = true
            snapshot.outbox[index].unresolvedAttempts += 1
            return true
        }
    }

    /// Rolls back one attempt the hub refused in band without queueing it.
    /// True only when the row is back in its never-attempted, dispatchable
    /// shape. Evidence of another unresolved attempt survives. A Stop that
    /// landed while the attempt was out holds the row cancelled instead, so
    /// it cannot overtake the interrupt that Stop queued.
    @discardableResult
    public func unmarkAttempted(_ clientMutationId: String) throws -> Bool {
        try commit { snapshot in
            guard let index = snapshot.outbox.firstIndex(where: { $0.clientMutationId == clientMutationId }) else {
                return false
            }
            var row = snapshot.outbox[index]
            let stopped = (snapshot.targets[row.targetRef]?.stopEpoch ?? 0) > row.stopEpochAtEnqueue
            defer { snapshot.outbox[index] = row }
            switch row.state {
            case .blockedUnknown where row.unresolvedAttempts > 1:
                row.unresolvedAttempts -= 1
                return false
            case .blockedUnknown:
                // The refusal proves the park's only attempt never landed.
                row.state = stopped ? .canceled : .submitting
                row.attempted = false
                row.unresolvedAttempts = 0
                return !stopped
            case .submitting:
                let remaining = max(0, row.unresolvedAttempts - 1)
                if remaining == 0, stopped {
                    row.state = .canceled
                    row.attempted = false
                    row.unresolvedAttempts = 0
                    return false
                }
                row.attempted = remaining > 0
                row.unresolvedAttempts = remaining
                return remaining == 0
            case .canceled, .accepted:
                return false
            }
        }
    }

    /// Parks a row whose outcome nobody can vouch for. Never touches a
    /// cancelled row: that is the person's decision. With `onlyAttempted`, a
    /// row that never went out is left alone.
    @discardableResult
    public func markUnknown(_ clientMutationId: String, onlyAttempted: Bool = false) throws -> Bool {
        try commit { snapshot in
            guard let index = snapshot.outbox.firstIndex(where: { $0.clientMutationId == clientMutationId }),
                snapshot.outbox[index].state != .canceled,
                !onlyAttempted || snapshot.outbox[index].attempted
            else { return false }
            snapshot.outbox[index].state = .blockedUnknown
            return true
        }
    }

    // MARK: Settlement

    /// Retires the target's Stops that went out, got no answer and that
    /// `settles` names, as their receipts would. `holdsWork` tells it whether a
    /// record behind the Stop is still to be done. One behind it that went out
    /// before is there because the person released it after the Stop. What the
    /// Stops held stays held.
    func settleUnansweredStops(
        _ targetRef: String, where settles: (_ stop: MutationRecord, _ holdsWork: Bool) -> Bool
    ) throws {
        try commit { snapshot in
            let lastWaiting = snapshot.outbox
                .filter { $0.targetRef == targetRef && !$0.payload.isStop && $0.holdsItsPlace }
                .map(\.intentSequence).max()
            snapshot.outbox.removeAll { row in
                guard row.targetRef == targetRef, row.payload.isStop, row.attempted else { return false }
                return settles(row, lastWaiting.map { row.intentSequence < $0 } ?? false)
            }
        }
    }

    /// Moves the target's parked Clears to recovery, where the person sends or
    /// discards each (`MutationRecord.isUnansweredClear`): no daemon can answer
    /// until something behind them starts one. `shown` is the conversation the
    /// read named; when it is another than a Clear's, the messages behind that
    /// Clear belong to it.
    func setAsideUnansweredClears(_ targetRef: String, shown: MutationTarget) throws {
        for row in outbox(for: targetRef) where row.payload.isClear && row.state == .blockedUnknown {
            // A saved view names no instance, so there the thread id alone has
            // to show that the conversation was replaced.
            if shown.threadId != row.threadId || (shown.instanceId != nil && shown.instanceId != row.instanceId) {
                try commit { Self.moveMessages(behind: row, to: shown, in: &$0) }
            }
            try transferToRecovery(row.clientMutationId, kind: .rejected, deliveryUncertain: true)
        }
    }

    /// Gives the messages that follow `clear` the conversation that replaced
    /// the one it cleared: they carry the old one, which refuses them. Only a
    /// message that never went out moves.
    private static func moveMessages(behind clear: MutationRecord, to replacement: MutationTarget, in snapshot: inout Snapshot) {
        for index in snapshot.outbox.indices
        where snapshot.outbox[index].follows(clear) && !snapshot.outbox[index].attempted {
            snapshot.outbox[index].bind(to: replacement)
        }
    }

    /// Whether `message` follows a Clear of its conversation that went out and
    /// has not settled: another instance that the session runs under now is
    /// then the one the person wrote it for.
    func followsUnsettledClear(_ message: MutationRecord) -> Bool {
        snapshot.outbox.contains { $0.attempted && message.follows($0) }
            || snapshot.recovery.contains { $0.isUnansweredClear && message.follows($0) }
    }

    /// Records a receipt. A pending receipt for an input-bearing message or a
    /// note keeps an accepted copy until a read shows it; anything else is
    /// retired from every store that holds it. `replacement` is the
    /// conversation that a Clear's receipt names.
    @discardableResult
    public func settleReceipt(
        _ clientMutationId: String,
        projectionState: MutationProjectionState,
        queueEntryIds: [String] = [],
        replacement: MutationTarget? = nil
    ) throws -> Bool {
        try commit { snapshot in
            let fromOutbox = snapshot.outbox.first { $0.clientMutationId == clientMutationId }
            let fromRecovery = snapshot.recovery.first { $0.clientMutationId == clientMutationId }
            let fromAccepted = snapshot.accepted.first { $0.clientMutationId == clientMutationId }
            guard var source = fromOutbox ?? fromRecovery ?? fromAccepted else { return false }
            Self.discardSupersededNoteRecovery(by: source, in: &snapshot)
            if case .clear = source.payload {
                Self.returnHeldMessages(before: source, in: &snapshot)
                if let replacement { Self.moveMessages(behind: source, to: replacement, in: &snapshot) }
            }
            if source.retainsAcceptedCopy(projectionState: projectionState) {
                if !queueEntryIds.isEmpty { source.queueEntryIds = queueEntryIds }
                source.state = .accepted
                source.attempted = false
                source.unresolvedAttempts = 0
                source.recoveryKind = nil
                source.recoveryReason = nil
                source.deliveryUncertain = false
                // A read already out when this receipt landed never saw the
                // record, so its absence there must not retire it.
                source.acceptedAt = now()
                snapshot.accepted.removeAll { $0.clientMutationId == clientMutationId }
                snapshot.accepted.append(source)
            } else {
                snapshot.accepted.removeAll { $0.clientMutationId == clientMutationId }
            }
            snapshot.outbox.removeAll { $0.clientMutationId == clientMutationId }
            snapshot.recovery.removeAll { $0.clientMutationId == clientMutationId }
            return true
        }
    }

    /// Moves the messages a Stop held before `clear` to recovery: the
    /// conversation they were written for is gone, so only the person can say
    /// where they belong. A held control of that conversation ends with it.
    private static func returnHeldMessages(before clear: MutationRecord, in snapshot: inout Snapshot) {
        let held = snapshot.outbox.filter {
            $0.targetRef == clear.targetRef && $0.state == .canceled && $0.intentSequence < clear.intentSequence
        }
        let ids = Set(held.map(\.clientMutationId))
        snapshot.outbox.removeAll { ids.contains($0.clientMutationId) }
        snapshot.recovery += held.filter(\.canRestoreDraft).map { row in
            var row = row
            row.provisional = nil
            row.recoveryKind = .rejected
            row.deliveryUncertain = row.attempted
            row.settleRefusal = row.attempted ? nil : .instanceChanged
            return row
        }
    }

    /// Removes a record the hub has applied from every store that holds it.
    /// Returns the record it settled, or nil when nothing held the id.
    @discardableResult
    public func settleApplied(_ clientMutationId: String) throws -> MutationRecord? {
        try commit { snapshot in
            let source =
                snapshot.outbox.first { $0.clientMutationId == clientMutationId }
                ?? snapshot.accepted.first { $0.clientMutationId == clientMutationId }
                ?? snapshot.recovery.first { $0.clientMutationId == clientMutationId }
            guard let source else { return nil }
            Self.discardSupersededNoteRecovery(by: source, in: &snapshot)
            snapshot.outbox.removeAll { $0.clientMutationId == clientMutationId }
            snapshot.accepted.removeAll { $0.clientMutationId == clientMutationId }
            snapshot.recovery.removeAll { $0.clientMutationId == clientMutationId }
            return source
        }
    }

    /// A settled note supersedes the same target's earlier note recovery rows,
    /// whatever their kind: a later save is the note editor's only retry.
    private static func discardSupersededNoteRecovery(by source: MutationRecord, in snapshot: inout Snapshot) {
        guard source.isHumanNote else { return }
        snapshot.recovery.removeAll {
            $0.isHumanNote && $0.targetRef == source.targetRef && $0.intentSequence < source.intentSequence
        }
    }

    /// Moves an outbox row to recovery with the hub's reason, and whether the
    /// refusal left its delivery uncertain.
    @discardableResult
    public func transferToRecovery(
        _ clientMutationId: String,
        kind: MutationRecoveryKind,
        reason: String? = nil,
        deliveryUncertain: Bool = false
    ) throws -> MutationRecord? {
        try commit { snapshot in
            guard let index = snapshot.outbox.firstIndex(where: { $0.clientMutationId == clientMutationId }) else {
                return nil
            }
            var record = snapshot.outbox.remove(at: index)
            record.recoveryKind = kind
            record.recoveryReason = reason
            record.deliveryUncertain = deliveryUncertain
            snapshot.recovery.removeAll { $0.clientMutationId == clientMutationId }
            snapshot.recovery.append(record)
            return record
        }
    }

    /// Reopens the target's parked rows an authoritative read does not name.
    /// Returns the reopened rows in sequence order.
    @discardableResult
    public func restoreProvenAbsent(_ targetRef: String, authoritativeIds: Set<String>) throws -> [MutationRecord] {
        try commit { snapshot in
            var restored: [MutationRecord] = []
            for index in snapshot.outbox.indices
            where snapshot.outbox[index].targetRef == targetRef && snapshot.outbox[index].state == .blockedUnknown
                && !authoritativeIds.contains(snapshot.outbox[index].clientMutationId)
            {
                snapshot.outbox[index].state = .submitting
                restored.append(snapshot.outbox[index])
            }
            return restored.sorted { $0.intentSequence < $1.intentSequence }
        }
    }

    /// Puts the target's requests of unknown outcome back in their place in
    /// the line, for a session no daemon runs. One a later Stop followed is
    /// held instead: that Stop is over, so nothing would end the turn the
    /// request starts. A Stop stays parked: there is no turn to end, and it
    /// must not start a daemon. Whether any goes out again.
    func reopenUnanswered(_ targetRef: String) throws -> Bool {
        try commit { snapshot in
            let stopEpoch = snapshot.targets[targetRef]?.stopEpoch ?? 0
            var reopened = false
            for index in snapshot.outbox.indices {
                let row = snapshot.outbox[index]
                guard row.targetRef == targetRef, row.state == .blockedUnknown, !row.payload.isStop else { continue }
                let held = stopEpoch > row.stopEpochAtEnqueue
                snapshot.outbox[index].state = held ? .canceled : .submitting
                if !held { reopened = true }
            }
            return reopened
        }
    }

    /// Retires accepted turn-verb copies a complete, authoritative read no
    /// longer lists. The daemon stops listing a start or queue once its turn
    /// is incorporated, so absence is proof. Only copies accepted no later
    /// than `acceptedBefore` (the read's start) take part. Returns the
    /// retired ids in sequence order.
    @discardableResult
    public func pruneUnlistedAccepted(
        _ targetRef: String,
        acceptedBefore: Date,
        authoritativeIds: Set<String>
    ) throws -> [String] {
        try commit { snapshot in
            let pruned = snapshot.accepted.filter { record in
                guard record.targetRef == targetRef, record.payload.isPendingTurn,
                    let acceptedAt = record.acceptedAt, acceptedAt <= acceptedBefore
                else { return false }
                return !authoritativeIds.contains(record.clientMutationId)
            }
            let ids = Set(pruned.map(\.clientMutationId))
            snapshot.accepted.removeAll { ids.contains($0.clientMutationId) }
            return pruned.sorted { $0.intentSequence < $1.intentSequence }.map(\.clientMutationId)
        }
    }

    /// Retires the accepted turn-verb copies an instance took that `current`
    /// replaced behind its ref. That session is over, so no read of the
    /// conversation names them again. Returns the retired ids in sequence order.
    @discardableResult
    func retireReplacedInstanceAccepted(by current: MutationTarget) throws -> [String] {
        try commit { snapshot in
            let replaced = snapshot.accepted.filter { record in
                guard record.targetRef == current.ref, record.payload.isPendingTurn,
                    let instance = record.instanceId ?? record.threadId
                else { return false }
                return instance != current.instanceId && instance != current.threadId
            }
            let ids = Set(replaced.map(\.clientMutationId))
            snapshot.accepted.removeAll { ids.contains($0.clientMutationId) }
            return replaced.sorted { $0.intentSequence < $1.intentSequence }.map(\.clientMutationId)
        }
    }

    /// Drops refused promotions of messages the session no longer lists as
    /// pending. A promotion only points at a queued message: once a turn took
    /// that message, or someone cancelled it, nothing is left to decide.
    func pruneRefusedPromotions(_ targetRef: String, pending: [PendingMutation]) throws {
        let waitingEntries = Set(pending.flatMap(\.queueEntryIds))
        try commit { snapshot in
            snapshot.recovery.removeAll { record in
                guard record.targetRef == targetRef, case .promote(let params) = record.payload else { return false }
                return !waitingEntries.contains(params.expectedEntryId)
            }
        }
    }

    // MARK: The person's own decisions

    /// Discards a recovery row on its target.
    @discardableResult
    public func discardRecovery(_ clientMutationId: String, targetRef: String) throws -> Bool {
        try commit { snapshot in
            let before = snapshot.recovery.count
            snapshot.recovery.removeAll { $0.clientMutationId == clientMutationId && $0.targetRef == targetRef }
            return snapshot.recovery.count != before
        }
    }

    /// Discards the person's own message that has not gone out, that a Stop
    /// held, or whose delivery could not be confirmed. A row that is out and
    /// may still be answered is never discarded.
    @discardableResult
    public func discardUndelivered(_ clientMutationId: String, targetRef: String) throws -> Bool {
        try commit { snapshot in
            let before = snapshot.outbox.count
            snapshot.outbox.removeAll {
                $0.clientMutationId == clientMutationId && $0.targetRef == targetRef && $0.isDiscardable
            }
            return snapshot.outbox.count != before
        }
    }

    /// The person's own message still waiting to be sent, settled or shown.
    public func waitingInput(_ clientMutationId: String, targetRef: String) -> MutationRecord? {
        (snapshot.outbox + snapshot.accepted).first {
            $0.clientMutationId == clientMutationId && $0.targetRef == targetRef
                && $0.state != .canceled && $0.displayInput != nil
        }
    }

    /// Drops what `waitingInput` finds, whatever its delivery.
    func withdraw(_ clientMutationId: String, targetRef: String) throws -> Bool {
        guard waitingInput(clientMutationId, targetRef: targetRef) != nil else { return false }
        return try commit { snapshot in
            snapshot.outbox.removeAll { $0.clientMutationId == clientMutationId }
            snapshot.accepted.removeAll { $0.clientMutationId == clientMutationId }
            return true
        }
    }

    /// "Send now" on a Clear that got no answer: puts it at the back of its
    /// target's line under its own id, so the session's journal replays it if
    /// the first request landed.
    @discardableResult
    func releaseUnansweredClear(_ clientMutationId: String, targetRef: String) throws -> Bool {
        try commit { snapshot in
            guard let index = snapshot.recovery.firstIndex(where: {
                $0.clientMutationId == clientMutationId && $0.targetRef == targetRef && $0.isUnansweredClear
            }) else { return false }
            let row = snapshot.recovery.remove(at: index)
            _ = try insert(
                MutationIntent(
                    targetRef: targetRef, threadId: row.threadId, instanceId: row.instanceId, payload: row.payload),
                state: .submitting, id: clientMutationId, into: &snapshot)
            return true
        }
    }

    /// "Send now" on a message a Stop held: moves it to the back of its
    /// target's line, so it never overtakes the interrupt, unless a Stop
    /// landed after the press `barrier` captured.
    @discardableResult
    public func releaseCanceled(_ clientMutationId: String, targetRef: String, barrier: MutationStopBarrier) throws -> Bool {
        try commit { snapshot in
            guard let index = snapshot.outbox.firstIndex(where: { $0.clientMutationId == clientMutationId }),
                snapshot.outbox[index].state == .canceled, snapshot.outbox[index].targetRef == targetRef
            else { return false }
            let counters = snapshot.targets[targetRef] ?? TargetCounters()
            guard counters.stopEpoch <= barrier.stopEpoch else { return false }
            snapshot.targets[targetRef, default: TargetCounters()].lastSequence += 1
            snapshot.outbox[index].state = .submitting
            snapshot.outbox[index].intentSequence = counters.lastSequence + 1
            // The release re-authorizes the row past the Stop it was held by.
            snapshot.outbox[index].stopEpochAtEnqueue = counters.stopEpoch
            return true
        }
    }
}
