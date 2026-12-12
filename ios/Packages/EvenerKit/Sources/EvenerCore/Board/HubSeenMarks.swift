import AppWire
import AppWireTypes

/// The hub's seen marker on this device. Port of `HubSeenMarks` and
/// `BoardSeen` in `mobile-native/src/board/hubSeen.ts`.
///
/// A row that carries a readable `turn_ended_at` is the hub's to decide: it
/// is unseen while the hub says so. Marks this device makes go to the hub
/// through `evener/session/seen/set` and override the hub's answer at once,
/// through a pending map, until the hub's rows catch up. A row without a
/// readable turn end counts as seen: the hub only marks a row unseen once it
/// carries one.
@MainActor
final class HubSeenMarks {
    typealias Send = @MainActor ([SessionSeenMark]) async throws -> Void

    /// The hub caps one call at 500 marks.
    static let maxMarksPerCall = 500

    private struct Pending {
        /// The hub time, in ms, the mark reads the session through.
        var seenThrough: Int64
        /// The hub answered a call carrying this very entry.
        var acknowledged = false
        /// Tells entries for one ref apart, so a call's answer lands only on
        /// the entry it carried.
        var serial: Int
        /// When the ref was first marked: a newer mark keeps its place in the
        /// send order.
        var order: Int
    }

    private var pending: [String: Pending] = [:]
    private var nextSerial = 0
    private let send: Send
    private let onChange: @MainActor () -> Void
    /// The connection generation marks go out on; nil while none is ready.
    private var connection: Int?
    /// A connection whose hub answered method-not-found: an older hub. A
    /// reconnect may reach an upgraded one, so it is tried again.
    private var withoutSeenSet: Int?
    private var sending = false

    init(send: @escaping Send, onChange: @escaping @MainActor () -> Void) {
        self.send = send
        self.onChange = onChange
    }

    /// Whether the hub counts the row as seen, with this device's pending
    /// marks applied; nil when the row has no readable turn end.
    func isSeenOnHub(_ row: NavigationSessionSummary) -> Bool? {
        guard let ended = HubTimestamp.milliseconds(row.turnEndedAt) else { return nil }
        if let entry = pending[row.ref], ended <= entry.seenThrough, !unreadSince(row, entry) { return true }
        return !row.unseen
    }

    func pendingSeenThrough(_ ref: String) -> Int64? {
        pending[ref]?.seenThrough
    }

    /// Records seen marks and sends them. A mark that does not advance the
    /// pending one for its ref records and sends nothing, so opening a
    /// session twice costs one request.
    func markSeen(_ marks: [(ref: String, seenThrough: Int64)]) {
        var changed = false
        for mark in marks where mark.seenThrough > 0 {
            let current = pending[mark.ref]
            if let current, current.seenThrough >= mark.seenThrough { continue }
            nextSerial += 1
            pending[mark.ref] = Pending(
                seenThrough: mark.seenThrough, serial: nextSerial, order: current?.order ?? nextSerial)
            changed = true
        }
        guard changed else { return }
        onChange()
        flush(connection: connection)
    }

    /// Sends every mark the hub has not acknowledged over `connection`; nil
    /// says none is ready, and the marks wait for one.
    func flush(connection: Int?) {
        self.connection = connection
        guard connection != nil, !sending else { return }
        sending = true
        Task { await sendAll() }
    }

    /// Drops each pending mark the hub's rows show landed or no longer
    /// applies. On a hub that sends `seen_through`, a mark has landed once
    /// the row's mark reaches it; on an older one, once the row reads seen.
    /// A newer turn end supersedes it either way. A row that shows neither
    /// cannot show a mark landed and is skipped.
    func prune(_ rows: [NavigationSessionSummary]) {
        var changed = false
        for row in rows {
            guard let entry = pending[row.ref] else { continue }
            let ended = HubTimestamp.milliseconds(row.turnEndedAt)
            let mark = HubTimestamp.milliseconds(row.seenThrough)
            if ended == nil, mark == nil { continue }
            let landed = (!row.unseen && (mark.map { $0 >= entry.seenThrough } ?? true)) || unreadSince(row, entry)
            if landed || (ended.map { $0 > entry.seenThrough } ?? false) {
                pending[row.ref] = nil
                changed = true
            }
        }
        if changed { onChange() }
    }

    /// An unread set elsewhere came after this device's mark: the hub
    /// answered the mark and its seen-through reached it, yet the row still
    /// reads unseen. That unread is the newer word.
    private func unreadSince(_ row: NavigationSessionSummary, _ entry: Pending) -> Bool {
        guard entry.acknowledged, row.unseen, let mark = HubTimestamp.milliseconds(row.seenThrough) else {
            return false
        }
        return mark >= entry.seenThrough
    }

    /// Sends until nothing unacknowledged is left or there is no connection.
    /// One call at a time keeps the acknowledgement bookkeeping simple; the
    /// hub keeps the newest seen-through it is sent, so order cannot undo a
    /// mark, and a mark whose call failed is simply sent again.
    private func sendAll() async {
        defer { sending = false }
        while let connection, withoutSeenSet != connection {
            let batch = pending.filter { !$0.value.acknowledged }
                .sorted { $0.value.order < $1.value.order }
                .prefix(Self.maxMarksPerCall)
                .map { (ref: $0.key, entry: $0.value) }
            guard !batch.isEmpty else { return }
            let stillSent = { @MainActor (ref: String, entry: Pending) in self.pending[ref]?.serial == entry.serial }
            do {
                try await send(batch.map { SessionSeenMark(ref: $0.ref, seenThrough: Int($0.entry.seenThrough)) })
                for item in batch where stillSent(item.ref, item.entry) {
                    pending[item.ref]?.acknowledged = true
                }
            } catch {
                let notFound = WireErrorCodes.isMethodNotFound(error)
                if notFound { withoutSeenSet = connection }
                // The connection changed while the call was out: whatever
                // the failure, the marks go again over the current one.
                if self.connection != connection { continue }
                // Closed, timed out, or failed for now: they go again on the
                // next flush.
                guard notFound || WireErrorCodes.isInvalidParams(error) else { return }
                // The hub refused for good: resending is pointless, so the
                // rows show the hub's own state again.
                var refused = false
                for item in batch where stillSent(item.ref, item.entry) {
                    pending[item.ref] = nil
                    refused = true
                }
                if refused { onChange() }
            }
        }
    }
}

/// The JSON-RPC error codes the clients branch on where no `evenerErrorInfo`
/// tells the cases apart (`appwire/errors.go`).
enum WireErrorCodes {
    static let methodNotFound = JSONRPCErrorCode.methodNotFound
    static let invalidParams = JSONRPCErrorCode.invalidParams

    /// The hub has never heard of the method: an older hub.
    static func isMethodNotFound(_ error: any Error) -> Bool {
        guard let error = error as? WireCallError else { return false }
        return error.code == methodNotFound || error.evenerErrorInfo == ErrorInfo.methodNotFound.rawValue
    }

    static func isInvalidParams(_ error: any Error) -> Bool {
        (error as? WireCallError)?.code == invalidParams
    }
}
