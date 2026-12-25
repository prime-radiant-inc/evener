import AppWireTypes
import Foundation

// What waits to reach the agent, shown after the transcript's last row.
// Ported from mobile-native/src/session/ghosts.ts (queueGhosts, shownGhosts,
// isQueueParked) over this app's PendingInput, the mutation stream's
// not-yet-recorded input, in place of the reference's outbox rows. Actions
// (Steer now, Edit, Remove) are the composer's; these rows carry the facts
// that decide them.

/// One message waiting to reach the agent.
public struct PendingRow: Hashable, Sendable, Identifiable {
    public enum State: Hashable, Sendable {
        /// In the session's queue; sends when the turn ends.
        case queued
        /// In the queue of a session at rest: a Stop parked it.
        case held
        /// The session has it and shut down, so no turn runs that it could
        /// wait for: it goes with the next one.
        case nextTurn
        /// On its way to the hub, or waiting for a connection.
        case sending
        /// It went out and no answer came back.
        case uncertain
    }

    public enum Origin: Hashable, Sendable {
        /// An entry of the session's queue, at its index, with its entry id
        /// ("" when the hub sent none).
        case queue(index: Int, entryId: String)
        /// This client's own input, by its client mutation id.
        case pending(clientMutationId: String)
    }

    public var id: String
    public var state: State
    /// The message's text: a queue entry's full text, else its preview. ""
    /// when the hub sent neither.
    public var text: String
    public var attachmentCount: Int
    public var attachmentItems: [InputItem] = []
    public var origin: Origin
    /// This client's input, when the row is its own.
    public var clientMutationId: String?

    /// Whether the person can do anything about it.
    var hasDecision: Bool { state != .sending && state != .nextTurn }

    public func images(sessionRoute: String?) -> [AttachmentImage] {
        let images = attachmentItems.filter {
            $0.type == InputItemTypeValue.image && (!$0.data.isEmpty || !$0.url.isEmpty || $0.metadata["sha"] != nil)
        }
        return (ItemImage.inputImages(images, imageSessionRoute: sessionRoute) ?? []).enumerated().map {
            AttachmentImage(id: "\(id)/image/\($0.offset)", image: $0.element)
        }
    }
}

extension InputItem {
    /// A pending file keeps the hub's projected staged path and content hash
    /// so the app can open its bytes on demand. A photo can carry a preview.
    var pendingAttachment: InputItem? {
        if type == InputItemTypeValue.image { return self }
        guard type == InputItemTypeValue.file else { return nil }
        var file = self
        if file.metadata["size"] == nil, !data.isEmpty { file.metadata["size"] = String(data.count) }
        file.data = Data()
        return file
    }
}

extension QueueState {
    /// An entry's image count, or none past the wire bound, so a sum or
    /// difference of a few such counts never overflows.
    func imageCount(at index: Int) -> Int { wireCount(imageCounts[safe: index]) }

    /// An entry's file count, or none past the wire bound.
    func fileCount(at index: Int) -> Int { wireCount(fileCounts[safe: index]) }

    private func wireCount(_ value: Int?) -> Int {
        guard let value, (0...maxWireCount).contains(value) else { return 0 }
        return value
    }
}

extension PendingMutation {
    /// A daemon-projected promotion with files keeps its pending row after the
    /// queue entry leaves the queue, so the phone can still open its files.
    var projectedFilePromotion: PendingInput? {
        guard method == "turn/promoteQueuedAsSteer", !clientMutationId.isEmpty else { return nil }
        let attachments = input.compactMap(\.pendingAttachment)
        guard attachments.contains(where: { $0.type == InputItemTypeValue.file }) else { return nil }
        var promotion = PendingInput(
            id: clientMutationId,
            text: input.filter { $0.type == InputItemTypeValue.text }.map(\.text).joined(separator: "\n"),
            attachmentCount: attachments.count,
            delivery: .sending,
            kind: .promote
        )
        promotion.attachmentItems = attachments
        return promotion
    }
}

/// Joins the queue's compact counts to the input projected by its owning mutation.
struct QueuedMessageInputs {
    private var mutations: [String: [InputItem]] = [:]
    private var entries: [String: [InputItem]] = [:]
    private var local: [String: [InputItem]] = [:]

    init(_ projected: [PendingMutation], local: [PendingInput]) {
        for row in projected where !row.input.isEmpty {
            if !row.clientMutationId.isEmpty { mutations[row.clientMutationId] = row.input }
            if row.method == "turn/queue" {
                for id in row.queueEntryIds where !id.isEmpty { entries[id] = row.input }
            }
        }
        for row in local { self.local[row.id] = row.attachmentItems }
    }

    func input(entry: String, mutation: String?) -> [InputItem] {
        mutation.flatMap { mutations[$0] } ?? entries[entry] ?? []
    }

    func attachments(entry: String, mutation: String?) -> [InputItem] {
        let remote = input(entry: entry, mutation: mutation).compactMap(\.pendingAttachment)
        let staged = mutation.flatMap { local[$0] } ?? []
        if remote.isEmpty { return staged }
        if staged.isEmpty { return remote }
        var ordinals: [String: Int] = [:]
        return remote.map { item in
            let ordinal = ordinals[item.type, default: 0]
            ordinals[item.type] = ordinal + 1
            let sameKind = staged.filter { $0.type == item.type }
            let own = item.metadata["marker"].flatMap { marker in sameKind.first { $0.metadata["marker"] == marker } }
                ?? sameKind[safe: ordinal]
            guard let own else { return item }
            var merged = item
            if merged.name.isEmpty { merged.name = own.name }
            if merged.mediaType.isEmpty { merged.mediaType = own.mediaType }
            if merged.data.isEmpty { merged.data = own.data }
            merged.metadata.merge(own.metadata) { projected, _ in projected }
            return merged
        }
    }
}

/// At most this many queued messages show; the rest are counted.
public let shownQueuedLimit = 3

/// The pending rows to show, and how many queued ones are counted past
/// `shownQueuedLimit`.
public struct PendingRows: Hashable, Sendable {
    public var shown: [PendingRow]
    public var moreQueued: Int

    /// The session's queue in order, then this client's inputs and daemon
    /// projected file promotions the queue does not already show. `statusType`
    /// is the thread status's type, which decides what the queue waits for.
    public init(queue: QueueState?, statusType: String, pending: [PendingInput], projected: [PendingMutation] = []) {
        var rows: [PendingRow] = []
        var queuedInputs = Set<String>()
        let localIds = Set(pending.map(\.id))
        let locallyPromotedEntries = Set(pending.compactMap(\.promotedEntryId))
        let projectedPromotions = projected.compactMap { mutation -> PendingInput? in
            guard !localIds.contains(mutation.clientMutationId),
                !mutation.queueEntryIds.contains(where: locallyPromotedEntries.contains) else { return nil }
            return mutation.projectedFilePromotion
        }
        let inputs = pending + projectedPromotions
        let content = QueuedMessageInputs(projected, local: pending)
        let promoted = Set(inputs.compactMap(\.promotedEntryId))
        let depth = min(max(queue?.depth ?? 0, 0), maxWireCount)
        let queueState: PendingRow.State =
            if shutDownStatuses.contains(statusType) { .nextTurn }
            else if SessionControls.isQueueParked(statusType: statusType, queueDepth: depth) { .held }
            else { .queued }
        // An entry past the queue's id, mutation and text lists has nothing of
        // its own to match or show. Rows are built for at most
        // `shownQueuedLimit` such entries, and the rest of the depth is only
        // counted.
        let listed = queue.map { queue in
            [queue.ids, queue.clientMutationIds, queue.texts, queue.preview].map(\.count).max() ?? 0
        } ?? 0
        let built = min(depth, listed + shownQueuedLimit)
        for index in 0..<built {
            let entryId = queue?.ids[safe: index] ?? ""
            let mutationId = queue?.clientMutationIds[safe: index]?.nonEmpty
            if let mutationId { queuedInputs.insert(mutationId) }
            if promoted.contains(entryId) { continue }
            let items = content.attachments(entry: entryId, mutation: mutationId)
            let text = queue?.texts[safe: index]?.nonEmpty ?? queue?.preview[safe: index] ?? ""
            let attachments = queue.map { $0.imageCount(at: index) + $0.fileCount(at: index) } ?? 0
            rows.append(
                PendingRow(
                    id: "queue:\(entryId.isEmpty ? "index-\(index)" : entryId)",
                    state: queueState,
                    text: text,
                    attachmentCount: max(attachments, items.count), attachmentItems: items,
                    origin: .queue(index: index, entryId: entryId),
                    clientMutationId: mutationId
                ))
        }
        for input in inputs where !queuedInputs.contains(input.id) {
            let state: PendingRow.State =
                switch input.delivery {
                case .sending: .sending
                case .queued: queueState
                case .uncertain: .uncertain
                }
            rows.append(
                PendingRow(
                    id: "pending:\(input.id)", state: state, text: input.text, attachmentCount: input.attachmentCount,
                    attachmentItems: input.attachmentItems, origin: .pending(clientMutationId: input.id), clientMutationId: input.id))
        }
        var queued = 0
        var shown: [PendingRow] = []
        for row in rows {
            if row.state == queueState {
                queued += 1
                if queued > shownQueuedLimit { continue }
            }
            shown.append(row)
        }
        queued += depth - built
        self.shown = shown
        self.moreQueued = max(0, queued - shownQueuedLimit)
    }

    /// The rows the dock has a card for: every one with something to decide.
    /// A message on its way has nothing, and neither has one that goes with
    /// the next turn.
    public var inDock: [PendingRow] { shown.filter(\.hasDecision) }

    /// How many of `moreQueued` the dock counts: those behind queue rows it
    /// has cards for.
    public var moreInDock: Int { inDock.contains { $0.state == .queued || $0.state == .held } ? moreQueued : 0 }

    /// What the transcript draws: what the dock is not showing, so each
    /// message is in one place or the other.
    public func inTranscript(dockShowsWaiting: Bool) -> PendingRows {
        guard dockShowsWaiting else { return self }
        var rows = self
        rows.shown = shown.filter { !$0.hasDecision }
        rows.moreQueued -= moreInDock
        return rows
    }
}

extension Array {
    /// The element at `index`, or nil past the end: the queue's lists are
    /// FIFO-aligned but older daemons omit some of them.
    subscript(safe index: Int) -> Element? {
        indices.contains(index) ? self[index] : nil
    }
}
