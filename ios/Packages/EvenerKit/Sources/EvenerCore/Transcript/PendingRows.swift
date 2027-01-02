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
        /// In the queue of a session at rest: it goes with the next turn. A
        /// Stop parked it, or the session cannot record its transcript now.
        case held
        /// On its way to the agent: to the hub, or into the turn that runs.
        case sending
        /// The session has it and no turn runs that it could join, as after
        /// a Stop parked it or the session shut down: it goes with the next
        /// turn.
        case nextTurn
        /// It went out and no answer came back.
        case uncertain
    }

    public enum Origin: Hashable, Sendable {
        /// An entry of the session's queue, at its index, with its entry id
        /// ("" when the hub sent none).
        case queue(index: Int, entryId: String)
        /// An input outside the queue, by its client mutation id: this
        /// client's own, or one the session says it holds.
        case pending(clientMutationId: String)
    }

    public var id: String
    public var state: State
    /// The message's text: a queue entry's full text, else its preview. ""
    /// when the hub sent neither.
    public var text: String
    /// Who started the turn, when the session names them.
    public var actor: SessionActor?
    public var attachmentCount: Int
    public var attachmentItems: [InputItem] = []
    public var origin: Origin
    /// The input's client mutation id, when the hub or this client names one.
    public var clientMutationId: String?
    public var managerRef: String? { actor?.managerSessionRef }
    /// Whether this client sent it and still keeps its own copy.
    public var sentHere = false
    /// Whether it never left the phone because the hub could not read the
    /// session's history. It goes once a read lands.
    public var awaitsHistory = false

    /// Whether the person can do anything about it.
    var hasDecision: Bool { awaitsHistory || (state != .sending && state != .nextTurn) }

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
    /// The message this mutation brings, whichever client sent it, as the
    /// session holds it: in its queue, whose entries are `listed` (nil when the
    /// queue does not name them all), or outside it. A control brings none.
    ///
    /// The queue's frame can arrive before the one that says which turn or
    /// steer took a message. Until then the message still waits.
    func heldInput(listed: Set<String>?) -> PendingInput? {
        guard !clientMutationId.isEmpty, let kind = PendingInput.Kind(method: method) else { return nil }
        let left = !queueEntryIds.isEmpty && listed?.isDisjoint(with: queueEntryIds) == true
        let attachments = input.compactMap(\.pendingAttachment)
        var held = PendingInput(
            id: clientMutationId,
            text: input.filter { $0.type == InputItemTypeValue.text }.map(\.text).joined(separator: "\n"),
            attachmentCount: attachments.count,
            delivery: executionState == "claimed" ? .sending : kind == .queue && !left ? .queued : .accepted,
            kind: kind
        )
        held.attachmentItems = attachments
        return held
    }
}

extension PendingInput {
    /// Whether an accepted message has a turn to go into. A steer joins the
    /// one that runs. A start brings its own, unless the session shut down
    /// before it could.
    func hasTurn(statusType: String) -> Bool {
        kind.startsTurn
            ? !shutDownStatuses.contains(statusType) : statusType.isEmpty || statusType == ThreadStatusValue.active
    }
}

extension PendingMutation {
    /// The place the session accepted this input in: the N of its
    /// "turn_m<N>".
    fileprivate var acceptedPlace: Int? {
        turnId.hasPrefix("turn_m") ? Int(turnId.dropFirst("turn_m".count)) : nil
    }
}

extension ThreadModel {
    /// The starts the session accepted that wait behind something a Stop
    /// parked, instead of beginning a turn of their own, by client mutation
    /// id. A session at rest holds only what is parked: a queued message, or a
    /// person's steer. Another session's message is never in
    /// `pendingMutations`, and a start does not wait for it.
    var startsBehindParked: Set<String> {
        guard SessionControls.isResting(statusType: status.type) else { return [] }
        let accepted = pendingMutations.filter { $0.executionState == "accepted" }
        let queueParked = SessionControls.isQueueParked(statusType: status.type, queueDepth: queue?.depth ?? 0)
        let firstSteer = accepted
            .filter { PendingInput.Kind(method: $0.method)?.startsTurn == false }
            .compactMap(\.acceptedPlace).min()
        let waiting = accepted.filter { start in
            guard start.method == "turn/start" else { return false }
            if queueParked, !startsDue.contains(start.clientMutationId) { return true }
            guard let firstSteer, let place = start.acceptedPlace else { return false }
            return firstSteer < place
        }
        return Set(waiting.map(\.clientMutationId))
    }

    /// The starts of `next`, the session's new pending set, with no queued
    /// message parked ahead of them. A start accepted while no turn runs
    /// releases what a Stop parked and runs first; one accepted during a turn
    /// stands behind the messages queued by then.
    func dueStarts(in next: [PendingMutation]) -> Set<String> {
        let held = Set(pendingMutations.map(\.clientMutationId))
        let arrivesDue = status.type != ThreadStatusValue.active || !next.contains { $0.method == "turn/queue" }
        let due = next.filter { mutation in
            let id = mutation.clientMutationId
            return mutation.method == "turn/start" && (held.contains(id) ? startsDue.contains(id) : arrivesDue)
        }
        return Set(due.map(\.clientMutationId))
    }
}

/// Joins the queue's compact counts to the input projected by its owning mutation.
struct QueuedMessageInputs {
    private var mutations: [String: PendingMutation] = [:]
    private var entries: [String: PendingMutation] = [:]
    private var local: [String: [InputItem]] = [:]

    init(_ projected: [PendingMutation], local: [PendingInput]) {
        for row in projected {
            if !row.clientMutationId.isEmpty { mutations[row.clientMutationId] = row }
            if row.method == "turn/queue" {
                for id in row.queueEntryIds where !id.isEmpty { entries[id] = row }
            }
        }
        for row in local { self.local[row.id] = row.attachmentItems }
    }

    func actor(entry: String, mutation: String?) -> SessionActor? {
        if let mutation, let actor = mutations[mutation]?.actor, !actor.kind.isEmpty { return actor }
        if let actor = entries[entry]?.actor, !actor.kind.isEmpty { return actor }
        return nil
    }

    func input(entry: String, mutation: String?) -> [InputItem] {
        if let mutation, let input = mutations[mutation]?.input, !input.isEmpty { return input }
        return entries[entry]?.input ?? []
    }

    /// The session's attachments, each with what this phone's own copy adds to
    /// it. `ownLast` is for a steer with the queue, which puts the queue's
    /// attachments ahead of the phone's and renumbers the markers.
    func attachments(entry: String, mutation: String?, ownLast: Bool = false) -> [InputItem] {
        let remote = input(entry: entry, mutation: mutation).compactMap(\.pendingAttachment)
        let staged = mutation.flatMap { local[$0] } ?? []
        if remote.isEmpty { return staged }
        if staged.isEmpty { return remote }
        var ordinals: [String: Int] = [:]
        return remote.map { item in
            let ordinal = ordinals[item.type, default: 0]
            ordinals[item.type] = ordinal + 1
            let sameKind = staged.filter { $0.type == item.type }
            let own =
                ownLast
                ? sameKind[safe: ordinal - remote.count { $0.type == item.type } + sameKind.count]
                : item.metadata["marker"].flatMap { marker in sameKind.first { $0.metadata["marker"] == marker } }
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

    /// The messages that left the session's queue for a turn or a steer, the
    /// queue in its order, then this client's inputs and those the session says
    /// it holds (`projected`), each once. `statusType` is the thread status's type,
    /// which decides what the queue waits for and whether a steer has a turn
    /// to join. `startsBehindParked` names the starts that wait for the next
    /// turn (ThreadModel.startsBehindParked).
    public init(
        queue: QueueState?, statusType: String, pending: [PendingInput], projected: [PendingMutation] = [],
        startsBehindParked: Set<String> = []
    ) {
        var rows: [PendingRow] = []
        var queuedRows = Set<String>()
        var queuedInputs = Set<String>()
        let localIds = Set(pending.map(\.id))
        let locallyPromotedEntries = Set(pending.compactMap(\.promotedEntryId))
        var takenEntries = locallyPromotedEntries
        // A steer this phone sent took these entries, and the session does not
        // name it yet: until it does, their rows are the only ones with their
        // words, on their way with the steer.
        let named = Set(projected.map(\.clientMutationId))
        var leaving: [String: PendingRow.State] = [:]
        for steer in pending where !named.contains(steer.id) {
            for entry in steer.takenEntryIds where !entry.isEmpty {
                leaving[entry] = steer.hasTurn(statusType: statusType) ? .sending : .nextTurn
            }
        }
        let content = QueuedMessageInputs(projected, local: pending)
        let listed = queue.flatMap { $0.ids.count < $0.depth ? nil : Set($0.ids) }
        var own = pending
        var fromQueue: [(entry: String, input: PendingInput)] = []
        var others: [PendingInput] = []
        // The session numbers its queue's entries as it accepts them.
        func isNumbered(_ entry: String, before other: String) -> Bool {
            entry.compare(other, options: .numeric) == .orderedAscending
        }
        // The messages that left the queue, by client mutation id.
        var leftQueue = Set<String>()
        for mutation in projected {
            guard let held = mutation.heldInput(listed: listed) else { continue }
            // A turn took it, or it is numbered before an entry still listed.
            // One numbered after them all can be new, with its queue still to
            // come.
            if held.kind == .queue, held.delivery != .queued, let entry = mutation.queueEntryIds.first,
                held.delivery == .sending || listed?.contains(where: { isNumbered(entry, before: $0) }) == true
            {
                leftQueue.insert(held.id)
            }
            let local = own.firstIndex { $0.id == held.id }
            if local == nil, mutation.queueEntryIds.contains(where: locallyPromotedEntries.contains) { continue }
            // The steer that took a queue entry stands for it, even before
            // the queue without the entry arrives.
            if !held.kind.startsTurn { takenEntries.formUnion(mutation.queueEntryIds) }
            if let local {
                // What the session holds under an id is the message: a steer
                // brings the words of the messages it took, and this phone's
                // copy has only what was typed with it. The copy adds what the
                // session leaves out, such as a photo's bytes.
                own[local].delivery = held.delivery
                if mutation.input.isEmpty { continue }
                own[local].text = held.text
                own[local].attachmentItems = content.attachments(
                    entry: "", mutation: held.id, ownLast: !held.kind.startsTurn)
                own[local].attachmentCount = max(own[local].attachmentItems.count, held.attachmentCount)
            } else if held.delivery != .queued {
                if held.kind == .queue {
                    fromQueue.append((mutation.queueEntryIds.first ?? "", held))
                } else {
                    others.append(held)
                }
            }
        }
        fromQueue.sort { isNumbered($0.entry, before: $1.entry) }
        let inputs = fromQueue.map(\.input) + own + others
        let depth = min(max(queue?.depth ?? 0, 0), maxWireCount)
        let queueState: PendingRow.State =
            if shutDownStatuses.contains(statusType) { .nextTurn }
            else if SessionControls.isQueueParked(statusType: statusType, queueDepth: depth) { .held }
            else { .queued }
        // An entry past the queue's id, mutation and text lists has nothing of
        // its own to match or show. Rows are built for at most
        // `shownQueuedLimit` such entries, and the rest of the depth is only
        // counted.
        let described = queue.map { queue in
            [queue.ids, queue.clientMutationIds, queue.texts, queue.preview].map(\.count).max() ?? 0
        } ?? 0
        let built = min(depth, described + shownQueuedLimit)
        for index in 0..<built {
            let entryId = queue?.ids[safe: index] ?? ""
            let mutationId = queue?.clientMutationIds[safe: index]?.nonEmpty
            if let mutationId { queuedInputs.insert(mutationId) }
            if takenEntries.contains(entryId) { continue }
            let items = content.attachments(entry: entryId, mutation: mutationId)
            let text = queue?.texts[safe: index]?.nonEmpty ?? queue?.preview[safe: index] ?? ""
            let attachments = queue.map { $0.imageCount(at: index) + $0.fileCount(at: index) } ?? 0
            let id = "queue:\(entryId.isEmpty ? "index-\(index)" : entryId)"
            let leavingState = leaving[entryId]
            let actor = queue?.actors[safe: index] ?? content.actor(entry: entryId, mutation: mutationId)
            if leavingState == nil { queuedRows.insert(id) }
            rows.append(
                PendingRow(
                    id: id,
                    state: leavingState ?? queueState,
                    text: text,
                    actor: actor?.managerSessionRef == nil ? nil : actor,
                    attachmentCount: max(attachments, items.count), attachmentItems: items,
                    origin: .queue(index: index, entryId: entryId),
                    clientMutationId: mutationId
                ))
        }
        for input in inputs where !queuedInputs.contains(input.id) {
            let state: PendingRow.State =
                switch input.delivery {
                case .sending, .awaitingHistory: .sending
                case .queued: queueState
                case .accepted:
                    input.hasTurn(statusType: statusType) && !startsBehindParked.contains(input.id)
                        ? .sending : .nextTurn
                case .uncertain: .uncertain
                }
            let id = "pending:\(input.id)"
            let actor = content.actor(entry: input.promotedEntryId ?? "", mutation: input.id) ?? input.promotedSender
            if input.delivery == .queued { queuedRows.insert(id) }
            rows.append(
                PendingRow(
                    id: id, state: state, text: input.text,
                    actor: input.kind == .send || actor?.managerSessionRef != nil ? actor : nil,
                    attachmentCount: input.attachmentCount, attachmentItems: input.attachmentItems,
                    origin: .pending(clientMutationId: input.id),
                    clientMutationId: input.id,
                    sentHere: localIds.contains(input.id),
                    awaitsHistory: input.delivery == .awaitingHistory))
        }
        // A steer of the queue alone shows nothing beside the messages it took.
        var shownEntries = Set(fromQueue.filter { !queuedInputs.contains($0.input.id) }.map(\.entry))
        for case .queue(_, let entry) in rows.map(\.origin) { shownEntries.insert(entry) }
        let queueOnly = pending.filter {
            !named.contains($0.id) && $0.isQueueOnlySteer
                && !shownEntries.isDisjoint(with: $0.takenEntryIds.filter { !$0.isEmpty })
        }
        let hidden = Set(queueOnly.map { "pending:\($0.id)" })
        rows.removeAll { hidden.contains($0.id) }
        // The queue runs from its front, so what left it stands ahead of the
        // rest.
        let ahead = Set(leftQueue.map { "pending:\($0)" })
        rows = rows.filter { ahead.contains($0.id) } + rows.filter { !ahead.contains($0.id) }
        var queued = 0
        var shown: [PendingRow] = []
        for row in rows {
            if queuedRows.contains(row.id) {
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
