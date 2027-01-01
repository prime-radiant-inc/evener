import AppWireTypes
import EvenerMarkdown
import Foundation

// The transcript as a screen lists it: one flat list of blocks, each exactly
// one thing to draw. A reply becomes a block for each row of its Markdown, a
// run becomes a line for each call it shows, and everything else is a block
// of its own. A lazy list then builds only what is on screen, however long a
// reply or a run is, and always knows how many blocks it has.

/// One block of the transcript.
public struct TranscriptBlock: Identifiable, Equatable, Sendable {
    /// How a block stands to the one above it. The view turns it into space.
    ///
    /// Small things in a row sit close: an aside under an aside
    /// `followsAside`, close unless it `startsTurn`. Anything else that begins stands a full gap apart: a
    /// reply or a person's message. A row's slot
    /// brings space of its own, so beside one an aside is `besideRow` and
    /// anything else `followsRow`.
    public enum Lead: Hashable, Sendable {
        /// The first block.
        case first
        /// More of what the block above began: a later row of the same
        /// reply, machinery under machinery, images under their message, a
        /// waiting message under another.
        case continues
        /// Something new.
        case follows
        /// Something new under a row, whose slot brings space of its own.
        case followsRow
        /// An aside under another aside.
        case followsAside
        /// An aside under another aside where one of the two is a row, whose
        /// slot already brings the space between them. Of blocks that
        /// `startsTurn` only a row under a row leads so, with a gap between
        /// their slots; a small thing beside one row stands apart.
        case besideRow
    }

    public enum Content: Equatable, Sendable {
        /// One row of an agent reply's Markdown.
        case prose(ReplyRow)
        /// A transcript row shown whole: a message, a thought, a notice, a
        /// failure or images. `isOpen` is whether the person
        /// opened what it folds.
        case row(TranscriptRow, isOpen: Bool)
        /// The count line of a stretch of work, with what it
        /// reports. While it is open, its members follow in order: each call
        /// as a `.step` block, or a `.row` once it failed; each hook result,
        /// handed-over notes, nudge, reminder and thought as a `.row`.
        case actionGroup(ActionTally, isOpen: Bool)
        /// One call of a run.
        case step(TranscriptRow, isOpen: Bool)
        /// The line between what this phone has shown and what came since.
        case seenDivider
        /// A message that waits to reach the agent.
        case pending(PendingRow)
        /// How many queued messages wait beyond the ones shown.
        case moreQueued(Int)
        /// A warning the thread could not place in a turn, and whether it is
        /// open to what to do about it.
        case warning(UnplacedWarning, isOpen: Bool)
    }

    /// Stable from a block's first appearance to its last: a list keys by it.
    public let id: String
    /// The key of the transcript row the block shows or is part of; nil for
    /// a block no row stands behind.
    public let rowKey: String?
    public let turnId: String?
    /// The source of this block, shared by all Markdown rows of one reply.
    public var position: ThreadItemPosition? = nil
    public let content: Content
    /// When the item behind this block was recorded.
    public var timestamp: Date? = nil
    public internal(set) var lead: Lead
    /// Whether the block is its turn's first, under the last block of the
    /// turn before, whatever kinds the two are. A turn's gap stands between
    /// the two: a row's slot counts toward it beside words, and two rows
    /// have a gap between their slots.
    public internal(set) var startsTurn = false
    /// The id of the open action group that lists this block; nil for a
    /// block outside one.
    public internal(set) var memberOf: String? = nil
    /// Each stretch needs the same choice when the unread divider splits the group.
    var actionFoldIDs: [String] = []
    /// Moving the unread divider changes the header and count, but not the last action.
    var lastActionKey: String?
    /// Whether the block is the last one its open action group lists, where
    /// the line that joins the group's members ends.
    public internal(set) var isLastMember = false
    /// Whether the block is a failed turn's row that Retry can still act
    /// on: the failure of the conversation's latest turn. An older failure
    /// is false. Whether Retry can be pressed right now is the session's
    /// `retryEligibility`.
    public var isRetryableFailure: Bool {
        guard case .row(let row, _) = content, case .failure(let failure) = row.content else { return false }
        return failure.isRetryable
    }

    /// On a steer that delivers notifications, the indexes into its
    /// `Notice.notifications` of the ones that are open. Only a notification
    /// that folds (`NotificationRowFacts.isNotice`, such as the reminder about
    /// quiet jobs) has a fold, apart from the others; the block's own
    /// `isOpen` does not apply to them.
    public internal(set) var openNotifications: Set<Int> = []

    /// What `TranscriptPresentation.toggle(_:)` takes to open or fold the
    /// notification at `index` of this block's steer.
    public func notificationFoldID(_ index: Int) -> String {
        Self.notificationFoldID(steer: id, index)
    }

    static func notificationFoldID(steer: String, _ index: Int) -> String {
        "\(steer)#notification\(index)"
    }

    /// Whether the block is a call, ordinary or failed. A thought is not.
    public var isCall: Bool { callDetailsOpen != nil }

    /// Ordinary and failed calls share the same disclosure control.
    var callDetailsOpen: Bool? {
        switch content {
        case .step(_, let open): return open
        case .row(let row, let open):
            guard case .activity(let activity) = row.content, activity.family != .reasoning else { return nil }
            return open
        default: return nil
        }
    }
}

extension [TranscriptBlock] {
    /// Whether the transcript ends in the failed turn Retry can act on: its
    /// card is the last block, or only that turn's numbers follow it.
    public var endsInRetryableFailure: Bool {
        guard let last else { return false }
        if last.isRetryableFailure { return true }
        guard case .row(let row, _) = last.content, case .metrics = row.content, let above = dropLast().last
        else { return false }
        return above.isRetryableFailure && above.turnId == last.turnId
    }
}

extension TranscriptBlock.Content {
    /// Whether the block is a machinery line: a thought, a call, or an
    /// action group's header.
    public var isMachinery: Bool {
        switch self {
        case .actionGroup, .step:
            return true
        case .row(let row, _):
            switch row.content {
            case .activity: return true
            case .failure(let failure):
                if case .thought = failure.kind { return true }
                return false
            default: return false
            }
        default:
            return false
        }
    }

    /// Whether the block is a row: one line of the conversation's work in a
    /// slot a tap target tall, which brings the space above and below its
    /// words. A machinery line is one, and so is a notice, whether or not
    /// it folds, a warning, whether or not the thread placed it, and an older
    /// failed turn. The failed turn Retry can act on is a card. A quiet note
    /// is the agent speaking, set as a reply is.
    public var takesSlot: Bool {
        if isMachinery || isWarning || isOlderFailedTurn { return true }
        guard case .row(let row, _) = self, case .notice(let notice) = row.content else { return false }
        return !notice.isQuietNote
    }

    /// Whether the block is a small thing beside the conversation: a
    /// thought, a call or an action group, a notice or notification, a
    /// warning, an older failed turn, the person's note or a turn's metrics.
    /// A quiet note stands apart as a reply does.
    var isAside: Bool {
        if isMachinery || isWarning || isOlderFailedTurn { return true }
        guard case .row(let row, _) = self else { return false }
        switch row.content {
        case .notice(let notice): return !notice.isQuietNote
        case .note, .metrics: return true
        case .user, .assistant, .activity, .failure, .attachments, .run, .question: return false
        }
    }

    /// Whether the block is a failed turn Retry no longer acts on.
    private var isOlderFailedTurn: Bool {
        guard case .row(let row, _) = self, case .failure(let failure) = row.content, case .turn = failure.kind
        else { return false }
        return !failure.isRetryable
    }

    /// Whether the block is a warning: one the thread could not place in a
    /// turn, or a warning item. A notice that needs attention is a notice.
    public var isWarning: Bool {
        switch self {
        case .warning: return true
        case .row(let row, _):
            guard case .failure(let failure) = row.content, case .warning = failure.kind else { return false }
            return true
        default: return false
        }
    }
}

/// One row of a reply's Markdown, by reference to the reply's parsed rows.
///
/// The block names the row and does not hold it, so text streaming into a
/// reply changes no block: only a view that reads the row is drawn again.
public struct ReplyRow: Equatable, Sendable {
    public let reply: MarkdownContent
    public let index: Int
    public let node: MarkdownNodeID
    /// The reply's last row, which the caret trails while the reply streams.
    public let isLast: Bool

    /// The row as the reply's parse has it now; nil for the moment between a
    /// parse that dropped the row and the arrangement that follows it.
    @MainActor public var row: MarkdownRow? {
        let rows = reply.rows
        guard rows.indices.contains(index), rows[index].id == node else { return nil }
        return rows[index]
    }

    /// A selectable snapshot of the visible words across all the reply’s rows.
    @MainActor public var messageText: String {
        MarkdownRow.plainText(of: reply.rows)
    }

    public static func == (lhs: ReplyRow, rhs: ReplyRow) -> Bool {
        lhs.reply === rhs.reply && lhs.index == rhs.index && lhs.node == rhs.node && lhs.isLast == rhs.isLast
    }
}

extension TranscriptBlock {
    /// Arranges a conversation's rows into blocks.
    ///
    /// - Parameters:
    ///   - rows: `SessionTranscript.rows`.
    ///   - opened: whether the person opened (true) or closed (false) each
    ///     disclosure they set. Any other stands at the preset's default.
    ///   - findDisclosures: temporary open or folded state for matching Find results.
    ///   - heldByFind: the keys of the rows whose words Find matches.
    ///   - dividerTurnId: the first turn not seen to its end, when the seen
    ///     divider shows.
    ///   - pending: what waits to reach the agent.
    ///   - warnings: the warnings the thread could not place in a turn.
    ///   - retryableFailureTurnId: the turn whose failure Retry can act on.
    ///   - reply: the parsed Markdown of the reply with a row key. A reply
    ///     with no parsed rows has no blocks yet.
    @MainActor
    static func arrange(
        rows: [TranscriptRow],
        opened: [String: Bool] = [:],
        findDisclosures: [String: Bool] = [:],
        heldByFind: Set<String> = [],
        verbosity: TranscriptVerbosity = .tools,
        dividerTurnId: String? = nil,
        pending: PendingRows? = nil,
        warnings: [UnplacedWarning] = [],
        retryableFailureTurnId: String? = nil,
        reply: (String) -> MarkdownContent?
    ) -> [TranscriptBlock] {
        var blocks: [TranscriptBlock] = []
        blocks.reserveCapacity(rows.count * 2)
        var group: Group?
        // The index of the last block each item stands behind, by the
        // identity a warning names it by.
        var lastBlock: [String: Int] = [:]
        var dividerPlaced = dividerTurnId == nil

        func isOpen(_ id: String, byDefault: Bool = false) -> Bool {
            findDisclosures[id] ?? opened[id] ?? byDefault
        }

        /// How a block of `joins` showing `content` stands to the block
        /// above it.
        func lead(_ joins: Group?, _ content: Content, startsTurn: Bool = false) -> Lead {
            guard let above = blocks.last?.content else { return .first }
            if let joins, joins.continues(group) { return .continues }
            return Self.lead(of: content, under: above, startsTurn: startsTurn)
        }

        func append(_ id: String, _ content: Content, row: TranscriptRow?, joins: Group) {
            var startsTurn = false
            if let turn = row?.turnId, let above = blocks.last?.turnId { startsTurn = turn != above }
            var block = TranscriptBlock(
                id: id, rowKey: row?.key, turnId: row?.turnId, position: row?.position, content: content,
                timestamp: blocks.last?.rowKey == row?.key ? nil : row?.timestamp,
                lead: lead(joins, content, startsTurn: startsTurn))
            block.startsTurn = startsTurn
            blocks.append(block)
            group = joins
        }

        func held(_ row: TranscriptRow) -> TranscriptRow {
            var held = row
            held.heldByFind = heldByFind.contains(row.key)
            return held
        }

        func appendStep(_ step: TranscriptRow) {
            let step = held(step)
            let open = isOpen(step.key, byDefault: verbosity.stepDetailsOpenByDefault)
            if step.isFailedStep {
                append(step.key, .row(step, isOpen: open), row: step, joins: .other)
            } else {
                append(step.key, .step(step, isOpen: open), row: step, joins: .machinery(step.turnId))
            }
            lastBlock[step.transcriptKey ?? step.id] = blocks.count - 1
        }

        func appendRow(_ row: TranscriptRow) {
            let first = blocks.count
            switch row.content {
            case .question:
                // The question dock shows it.
                return
            case .assistant:
                let key = row.key
                guard let content = reply(key) else { return }
                let markdown = content.rows
                for (index, markdownRow) in markdown.enumerated() {
                    append(
                        "\(key)#\(markdownRow.id.blockSuffix)",
                        .prose(ReplyRow(reply: content, index: index, node: markdownRow.id, isLast: index == markdown.count - 1)),
                        row: row, joins: .reply(key))
                }
            case .run(let run):
                for step in run.steps {
                    appendStep(step)
                }
            case .activity(let activity):
                let opens = activity.family == .reasoning
                    ? verbosity.vector.thinkingOpenByDefault : verbosity.stepDetailsOpenByDefault
                append(row.key, .row(held(row), isOpen: isOpen(row.key, byDefault: opens)), row: row,
                       joins: .machinery(row.turnId))
            case .failure(var failure):
                // A thought its turn cut short is still a thought.
                let joins: Group
                if case .thought = failure.kind { joins = .machinery(row.turnId) } else { joins = .other }
                var shown = row
                if case .turn = failure.kind, row.turnId != nil, row.turnId == retryableFailureTurnId {
                    failure.isRetryable = true
                    shown.content = .failure(failure)
                }
                append(row.key, .row(shown, isOpen: isOpen(row.key)), row: shown, joins: joins)
            case .attachments(let attachments):
                // Images name the row they belong to by its transcript key,
                // and a row without one by its id, which their own id holds.
                let source = attachments.sourceTranscriptKey ?? String(row.id.dropLast(attachmentsSuffix.count))
                append(row.key, .row(row, isOpen: false), row: row, joins: .images(of: source))
            case .user, .note, .notice, .metrics:
                append(
                    row.key, .row(row, isOpen: isOpen(row.key)), row: row,
                    joins: .message(row.transcriptKey ?? row.id))
                if case .notice(let notice) = row.content, let fragments = notice.notifications {
                    let steer = blocks.count - 1
                    blocks[steer].openNotifications = Set(fragments.indices.filter { index in
                        isOpen(blocks[steer].notificationFoldID(index))
                    })
                }
            }
            if blocks.count > first { lastBlock[row.transcriptKey ?? row.id] = blocks.count - 1 }
        }

        for arranged in arrangedRows(rows, dividerTurnId: dividerTurnId, warnings: warnings, opened: opened) {
            let head = arranged.firstRow
            if !dividerPlaced, head.turnId == dividerTurnId {
                dividerPlaced = true
                blocks.append(
                    TranscriptBlock(id: "seen", rowKey: nil, turnId: dividerTurnId, content: .seenDivider, lead: lead(nil, .seenDivider)))
                group = nil
            }
            switch arranged {
            case .row(let row):
                appendRow(row)
            case .step(let step):
                appendStep(step)
            case .group(let ids, let members):
                let id = ids[0]
                let tally = ActionTally(members: members)
                // Older pages can change the header. New turns inherit the group's fold,
                // and an independently opened stretch stays visible when groups join.
                let choices = ids.lazy.compactMap { opened[$0] }
                let expanded = choices.isEmpty ? verbosity.actionGroupOpensByDefault : choices.contains(true)
                let open = findDisclosures[id] ?? expanded
                // The header stands for its first action, as it does at
                // levels and in Find states that show no thought before it.
                let call = members.first { $0.countsAsAction } ?? head
                append(id, .actionGroup(tally, isOpen: open), row: call, joins: .machinery(head.turnId))
                let header = blocks.count - 1
                blocks[header].actionFoldIDs = ids
                blocks[header].lastActionKey = members.last(where: \.countsAsAction)?.key
                guard open else {
                    // A closed group stands for everything it hides. Its
                    // rows only Find reveals stand after it on their own.
                    for member in members { lastBlock[member.transcriptKey ?? member.id] = header }
                    for member in members where member.revealedByFind {
                        if member.isOrdinaryAction { appendStep(member) } else { appendRow(member) }
                    }
                    continue
                }
                // The count line carries the first action's time. In Chat and
                // Intent each later turn keeps its first counted action's time.
                var clockTurn = call.turnId
                for member in members {
                    let showsClock = verbosity.oneClockPerActionTurn
                        ? member.countsAsAction && member.turnId != clockTurn
                        : member.key != call.key
                    if showsClock { clockTurn = member.turnId }
                    let first = blocks.count
                    if member.isOrdinaryAction { appendStep(member) } else { appendRow(member) }
                    for index in first..<blocks.count {
                        blocks[index].memberOf = id
                        if blocks[index].startsTurn { blocks[index].lead = .continues }
                        if !showsClock { blocks[index].timestamp = nil }
                    }
                }
                if blocks.count - 1 > header { blocks[blocks.count - 1].isLastMember = true }
            }
        }

        // Each warning after the item it arrived after. The last place is
        // filled first, so an insertion never moves a place still to be
        // used, and warnings that share a place keep their order.
        var trailing: [UnplacedWarning] = []
        var placed: [(index: Int, warning: UnplacedWarning)] = []
        for warning in warnings {
            if let item = warning.afterItem, let index = lastBlock[item] {
                placed.append((index + 1, warning))
            } else {
                trailing.append(warning)
            }
        }
        for (index, warning) in placed.enumerated().sorted(by: { ($0.element.index, $0.offset) > ($1.element.index, $1.offset) })
            .map(\.element)
        {
            var placedWarning = Self.warning(
                warning, isOpen: isOpen(warning.blockID), under: index > 0 ? blocks[index - 1].content : nil)
            // Between two of an open group's members it stands among them.
            if index < blocks.count, let group = blocks[index - 1].memberOf, blocks[index].memberOf == group {
                placedWarning.memberOf = group
            }
            // What stood under the item now stands under a warning.
            if index < blocks.count {
                blocks[index].lead = Self.lead(
                    of: blocks[index].content, under: placedWarning.content, startsTurn: blocks[index].startsTurn)
            }
            blocks.insert(placedWarning, at: index)
        }
        for warning in trailing {
            blocks.append(Self.warning(warning, isOpen: isOpen(warning.blockID), under: blocks.last?.content))
        }
        if !trailing.isEmpty { group = nil }

        if let pending {
            for row in pending.shown {
                append(row.id, .pending(row), row: nil, joins: .waiting)
            }
            if pending.moreQueued > 0 {
                append("more-queued", .moreQueued(pending.moreQueued), row: nil, joins: .waiting)
            }
        }
        return blocks
    }

    private static func warning(
        _ warning: UnplacedWarning, isOpen: Bool, under above: Content?
    ) -> TranscriptBlock {
        let content = Content.warning(warning, isOpen: isOpen)
        return TranscriptBlock(
            id: warning.blockID, rowKey: nil, turnId: nil, content: content,
            lead: above.map { lead(of: content, under: $0, startsTurn: false) } ?? .first)
    }

    /// How a block that does not continue the one above it leads: small
    /// things sit close under each other, closer still beside a row, and
    /// anything else stands apart. So does a small thing and a row when the
    /// lower one begins a turn: the turn's gap is measured from the row's
    /// words, as it is for anything else that begins. Two rows stay
    /// `besideRow` across turns, with a gap between their slots.
    private static func lead(of content: Content, under above: Content, startsTurn: Bool) -> Lead {
        if content.isAside, above.isAside {
            guard content.takesSlot || above.takesSlot else { return .followsAside }
            return startsTurn && content.takesSlot != above.takesSlot ? apart(under: above) : .besideRow
        }
        return apart(under: above)
    }

    /// How a block that stands apart from `above` leads: a row above it
    /// brought part of the space between them.
    private static func apart(under above: Content) -> Lead {
        above.takesSlot ? .followsRow : .follows
    }

    /// What a block belongs to, for deciding whether the next one continues
    /// it.
    private enum Group: Equatable {
        case reply(String)
        /// Thoughts and tool calls of one turn.
        case machinery(String?)
        /// A row images may follow, by the identity they name it by.
        case message(String)
        case images(of: String)
        case waiting
        case other

        /// Whether a block of this group continues `previous`.
        func continues(_ previous: Group?) -> Bool {
            switch (previous, self) {
            case (.reply(let above), .reply(let key)): above == key
            case (.machinery(let above), .machinery(let turn)): above == turn
            case (.message(let above), .images(let source)): above == source
            case (.images(let above), .images(let source)): above == source
            case (.waiting, .waiting): true
            default: false
            }
        }
    }
}

extension Notice {
    /// A hook's result: the context a hook added, or its exit, failed or not.
    fileprivate var isHookResult: Bool {
        switch origin {
        case .system: return eventKind == .hookCompleted
        case .steering: return daemonSteerKind == .hookContext || daemonSteerKind == .precompactHook
        }
    }

    /// The agent's notes, handed over to it.
    fileprivate var isNotesHandOver: Bool { daemonSteerKind == .noteHandoff }

    /// A nudge or a reminder the daemon gave the agent mid-turn.
    fileprivate var isNudgeOrReminder: Bool {
        switch daemonSteerKind {
        case .compactNudge, .noToolCalls, .delegateNudge, .tasksDone, .taskInactive: return true
        default: return false
        }
    }

    /// The kind of a plain daemon steer; nil for a parent's message and for
    /// a steer that delivers notifications, which are rows of their own.
    private var daemonSteerKind: SteeringKind? {
        guard origin == .steering, !fromParent, notifications == nil else { return nil }
        return labelledSteeringKind
    }
}

/// What `TranscriptRows` ends the id of a row of images with.
private let attachmentsSuffix = ":attachments"

extension TranscriptRow {
    /// A call that failed, shown as its own row when a group is open or no
    /// group holds it.
    fileprivate var isFailedStep: Bool {
        if case .activity(let activity) = content { return activity.state == .failed }
        return false
    }
}

/// A row of the transcript, or a stretch of them, as a level lays it out.
enum ArrangedRow {
    /// A row shown as it is.
    case row(TranscriptRow)
    /// A call of a run, on a line of its own.
    case step(TranscriptRow)
    /// One or more stretches of work under the first stretch's count line.
    case group(ids: [String], members: [TranscriptRow])

    var firstRow: TranscriptRow {
        switch self {
        case .row(let row), .step(let row): row
        case .group(_, let members): members[0]
        }
    }
}

/// The id an action group stands under: the key of its first counted member,
/// a call, a hook's result or handed-over notes. It stays put as more work
/// arrives, and nothing uncounted before that member changes it, even an
/// item that led the call's run while it ran and settles as a row apart.
func actionGroupID(_ key: String) -> String {
    "action-group:\(key)"
}

/// Within a turn, each unbroken stretch of ordinary calls, hook results,
/// handed-over notes, nudges, reminders and thoughts that holds an action
/// makes a group. A stretch with no action leaves its rows as they are.
/// Across turns, adjacent groups share one count line unless a warning or
/// the unread divider stands between them.
///
/// A row only Find reveals that would end a stretch ends none: it is listed
/// in place, uncounted, when the stretch goes on after it, and otherwise
/// stands after the stretch on its own.
func arrangedRows(
    _ rows: [TranscriptRow], dividerTurnId: String?, warnings: [UnplacedWarning], opened: [String: Bool] = [:]
) -> [ArrangedRow] {
    var arranged: [ArrangedRow] = []
    var groupIDs: [String] = []
    var members: [TranscriptRow] = []
    var stretch: [TranscriptRow] = []
    // Rows only Find reveals after the stretch so far, until it goes on.
    var held: [ArrangedRow] = []
    func close(joinNext: Bool = false) {
        if let first = stretch.firstIndex(where: \.countsAsAction) {
            groupIDs.append(actionGroupID(stretch[first].key))
            // A page can start partway through a turn. Keep former headers with
            // saved folds so a tap updates them without saving every action.
            if !opened.isEmpty {
                for action in stretch[(first + 1)...] where action.countsAsAction {
                    let id = actionGroupID(action.key)
                    if opened[id] != nil { groupIDs.append(id) }
                }
            }
            members += stretch
            stretch = []
            if joinNext { return }
        }
        if !groupIDs.isEmpty { arranged.append(.group(ids: groupIDs, members: members)) }
        groupIDs = []
        members = []
        // No counted member: a call only Find reveals stays a call.
        arranged += stretch.map { $0.isOrdinaryAction ? ArrangedRow.step($0) : ArrangedRow.row($0) }
        arranged += held
        stretch = []
        held = []
    }
    func join(_ row: TranscriptRow) {
        stretch += held.map(\.firstRow)
        held = []
        stretch.append(row)
    }
    let warningAnchors = Set(warnings.compactMap(\.afterItem))
    // A Find-only row can sit between stretches of the same group.
    func breaks(_ row: ArrangedRow) {
        let first = row.firstRow
        if first.revealedByFind, !stretch.isEmpty || !groupIDs.isEmpty,
           !warningAnchors.contains(first.transcriptKey ?? first.id) {
            held.append(row)
        } else {
            close()
            arranged.append(row)
        }
    }
    var divider = dividerTurnId
    for row in rows {
        // A turn may appear more than once. Only its first row carries the divider.
        if divider != nil, row.turnId == divider {
            close()
            divider = nil
        } else if let last = stretch.last, row.turnId != last.turnId {
            // A closed group carries any warning placed after a member.
            let followedByWarning = !warningAnchors.isEmpty && stretch.contains { warningAnchors.contains($0.transcriptKey ?? $0.id) }
            close(joinNext: !followedByWarning)
        }
        // An ordinary call is always a step of a run, below.
        if row.joinsActionStretch {
            join(row)
            continue
        }
        guard case .run(let run) = row.content else {
            breaks(.row(row))
            continue
        }
        for step in run.steps {
            if step.isOrdinaryAction { join(step) } else { breaks(.step(step)) }
        }
    }
    close()
    return arranged
}

/// What an action group's count line reports about its stretch.
public struct ActionTally: Hashable, Sendable {
    /// The members counted as actions.
    public var count: Int
    /// The counted members that failed.
    public var failed: Int
    /// Whether any member's work is still running.
    public var isRunning: Bool
}

extension ActionTally {
    init(members: [TranscriptRow]) {
        let counted = members.filter(\.countsAsAction)
        self.init(
            count: counted.count, failed: counted.filter(\.isFailedAction).count,
            isRunning: members.contains(where: \.isRunningWork))
    }
}

extension TranscriptRow {
    /// Whether the row belongs in an action stretch: an ordinary call, a
    /// hook's result, handed-over notes, a nudge, a reminder or a thought.
    var joinsActionStretch: Bool { isOrdinaryAction || isStretchNotice || isThought }

    /// Whether the row is one of the actions its stretch's count line counts.
    /// A row Find reveals is listed in its stretch and never counted.
    var countsAsAction: Bool { isActionKind && !revealedByFind }

    /// Whether the row is the kind of action a count line counts: an
    /// ordinary call, a hook's result or handed-over notes.
    private var isActionKind: Bool {
        if isOrdinaryAction { return true }
        guard case .notice(let notice) = content else { return false }
        return notice.isHookResult || notice.isNotesHandOver
    }

    /// Of a counted action, whether it failed: a call that failed, or a hook
    /// that exited nonzero.
    fileprivate var isFailedAction: Bool {
        if case .notice(let notice) = content { return notice.failedHook }
        return isFailedStep
    }

    /// A notice its stretch lists among its calls: a counted one, or a
    /// nudge or a reminder.
    fileprivate var isStretchNotice: Bool {
        guard case .notice(let notice) = content else { return false }
        return isActionKind || notice.isNudgeOrReminder
    }

    /// A call or thought still at work.
    fileprivate var isRunningWork: Bool {
        if case .activity(let activity) = content { return activity.state == .running }
        return false
    }

    /// A tool call an action group holds, including one that failed.
    fileprivate var isOrdinaryAction: Bool {
        guard case .activity(let activity) = content else { return false }
        return activity.family == .tool && isOrdinaryToolName(activity.toolName)
    }

    /// A thought, settled or cut short by its turn, which an action group
    /// lists among its calls.
    fileprivate var isThought: Bool {
        switch content {
        case .activity(let activity): return activity.family == .reasoning
        case .failure(let failure):
            if case .thought = failure.kind { return true }
            return false
        default: return false
        }
    }
}

extension MarkdownNodeID {
    /// The node as the end of a block id: its path and its kind, since a
    /// node that changes kind is a new node.
    fileprivate var blockSuffix: String {
        "\(path.map(String.init).joined(separator: "."))\(kind)"
    }
}

// MARK: - Find

extension TranscriptBlock {
    /// The words a block shows, for Find. A fold that is closed shows none
    /// of what it hides, so none of it is found.
    @MainActor public var searchText: String {
        searchText(proseRow: proseRowForFind)
    }

    /// A reply's parsed row is fetched on the main actor, where its Markdown
    /// lives. Its words are read where Find scans.
    @MainActor private var proseRowForFind: MarkdownRow? {
        if case .prose(let prose) = content { return prose.row }
        return nil
    }

    /// The words a block shows, with a reply's parsed row already fetched on
    /// the main actor. Everything else is read where Find scans.
    nonisolated func searchText(proseRow: MarkdownRow?) -> String {
        switch content {
        case .prose:
            return proseRow?.plainText ?? ""
        case .row(let row, let isOpen):
            return row.searchText(isOpen: isOpen)
        case .step(let step, let isOpen):
            return step.searchText(isOpen: isOpen)
        case .pending(let pending):
            return pending.text
        case .warning(let warning, _):
            return warning.searchText
        case .actionGroup, .seenDivider, .moreQueued:
            return ""
        }
    }
}

extension UnplacedWarning {
    /// The id of the warning's block.
    var blockID: String { Self.blockIDPrefix + String(id) }

    /// Whether `blockID` names an unplaced warning's block. Its id counts
    /// up from zero in each thread store, so it names nothing past that
    /// store's life.
    static func isBlockID(_ blockID: String) -> Bool { blockID.hasPrefix(blockIDPrefix) }

    private static let blockIDPrefix = "warning:"

    /// What the warning says, folded or open; Find opens it to what it
    /// hides (`TranscriptPresentation`).
    var searchText: String {
        guard let facts else { return "" }
        return [facts.title, facts.message, facts.hint].compactMap { $0 }.joined(separator: "\n")
    }
}

extension TranscriptRow {
    func searchText(isOpen: Bool) -> String {
        switch content {
        case .user(let message):
            return MarkdownLinks.searchable(message.text)
        case .note(let text):
            return text
        case .assistant(let message):
            return message.markdown
        case .activity(let activity):
            if activity.family == .reasoning { return isOpen ? thoughtText(activity.thought ?? "") : "" }
            let item = activity.item
            var fields = [activity.intent, activity.toolName]
            let arguments = parseArguments(item.argumentsJSON)
            if let evidence = HousekeepingEvidence(item, arguments: arguments) {
                switch evidence.change {
                case .note(let note): fields.append(note)
                case .addedURL(let url, let label, let id): fields += [url, label, id]
                case .removedURL(let id): fields.append(id)
                case .compaction(let note, let instructions, let skills): fields += [note, instructions] + (skills ?? [])
                }
                fields += [evidence.intent, evidence.rawArguments, evidence.output]
                fields += evidence.additionalArguments.keys.sorted().compactMap { evidence.additionalArguments[$0]?.displayText }
            } else {
                fields += activity.summary?.searchTerms ?? []
                fields += arguments.sorted(by: { $0.key < $1.key }).map { $0.value.displayText }
                if arguments.isEmpty { fields.append(item.argumentsJSON) }
                let output = item.output.map { text in
                    toolFamily(item.toolName ?? "") == .shell && text.contains("\u{1b}")
                        ? TerminalOutput(parsing: text).plainText : text
                }
                fields += [item.outlineMeta?.summaryTarget, item.outlineMeta?.summaryDetail, output, item.text]
            }
            fields.append(item.error)
            var seen = Set<String>()
            // The intent reads as its row draws it. Fields are compared as
            // recorded first, so an argument that repeats it stays left out.
            return fields.compactMap { $0 }.filter { !$0.isEmpty && seen.insert($0).inserted }
                .map { $0 == activity.intent ? $0.onOneLine : $0 }.joined(separator: "\n")
        case .notice(let notice):
            guard let fragments = notice.notifications else {
                var fields = [notice.text, notice.hint]
                switch notice.event {
                case .quietYield(_, let commentary): fields.append(commentary)
                case .pluginLoaded(let name, _): fields.append(name)
                case .approvalDecision(let decision): fields += [decision.tool, decision.deniedPath]
                // A warning's title is its row's line.
                case .attentionWarning(let warning): fields.insert(warning.title, at: 0)
                default: break
                }
                return fields.compactMap { $0 }.joined(separator: "\n")
            }
            return fragments.map(\.searchText).joined(separator: "\n")
        case .failure(let failure):
            switch failure.kind {
            case .turn(let error):
                return [error.title, error.message, error.hint].joined(separator: "\n")
            case .warning(let warning):
                return [warning.title, warning.message, warning.hint].compactMap { $0 }.joined(separator: "\n")
            case .thought(let text, _, _, _):
                return isOpen ? thoughtText(text) : ""
            }
        case .attachments(let attachments):
            return attachments.images.compactMap(\.image.name).joined(separator: "\n")
        case .run, .question, .metrics:
            return ""
        }
    }
}

extension SteeringFragment {
    /// Find reads the whole delivered output of a notification, not only the
    /// line its row shows.
    var searchText: String {
        switch self {
        case .text(let text):
            return text
        case .notification(let notification):
            return NotificationRowFacts.searchText(for: notification)
        }
    }
}

extension JSONValue {
    /// Decoded strings retain the line breaks the evidence page displays.
    fileprivate var displayText: String {
        if case .string(let value) = self { return value }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return (try? String(decoding: encoder.encode(self), as: UTF8.self)) ?? ""
    }
}

extension ToolSummary {
    /// The targets a step's line names.
    fileprivate var searchTerms: [String?] {
        switch self {
        case .readFile(let path, _), .editFile(let path, _), .writeFile(let path): [path]
        case .grep(let pattern, let path, _, _): [pattern, path]
        case .glob(let pattern, _): [pattern]
        case .listDir(let path, let pattern, _): [path, pattern]
        case .applyPatch(let files, _): files
        case .shell(let command): [command]
        case .webFetch(let url, _): [url]
        case .webSearch(let query, _): [query]
        case .useSkill(let name): [name]
        case .housekeeping(_, let target), .message(let target): [target]
        case .taskList(let touch, _): [touch?.description]
        case .jobStatus(let job, _), .jobStop(let job, _): [job]
        case .jobWatch(_, let watchId): [watchId]
        case .mcp(let name): [name.server, name.tool]
        case .other(let toolName), .job(let toolName, _): [toolName]
        case .askUser, .jobList, .delegate: []
        }
    }
}

/// A thought's words as its opened fold shows them: set as Markdown, which
/// Find then reads away, as it does a reply's.
func thoughtText(_ source: String) -> String {
    MarkdownRow.plainText(of: MarkdownRow.rows(of: MarkdownDocument.parse(source).blocks))
}

extension MarkdownRow {
    /// The words of `rows`, one row to a paragraph.
    static func plainText(of rows: [MarkdownRow]) -> String {
        rows.map(\.plainText).joined(separator: "\n\n")
    }

    /// The row's text with its Markdown read away.
    var plainText: String {
        switch content {
        case .paragraph(let text), .heading(_, let text):
            String(text.characters)
        case .codeBlock(let code):
            code.code
        case .blockQuote(let blocks):
            blocks.map(\.plainText).joined(separator: "\n")
        case .table(let table):
            table.tabSeparatedText
        case .listItem(let item, _):
            item.blocks.map(\.plainText).joined(separator: "\n")
        case .thematicBreak:
            ""
        }
    }
}

extension MarkdownBlock {
    fileprivate var plainText: String {
        switch content {
        case .paragraph(let text), .heading(_, let text):
            String(text.characters)
        case .codeBlock(let code):
            code.code
        case .blockQuote(let blocks):
            blocks.map(\.plainText).joined(separator: "\n")
        case .list(let list):
            list.items.flatMap(\.blocks).map(\.plainText).joined(separator: "\n")
        case .table(let table):
            table.tabSeparatedText
        case .thematicBreak:
            ""
        }
    }
}
