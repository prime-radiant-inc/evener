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
    public enum Lead: Hashable, Sendable {
        /// The first block.
        case first
        /// More of what the block above began: a later row of the same
        /// reply, machinery under machinery, images under their message, a
        /// waiting message under another.
        case continues
        /// Something new.
        case follows
        /// Something new under a thought or a tool call, whose line brings
        /// space of its own.
        case followsMachinery
    }

    public enum Content: Equatable, Sendable {
        /// One row of an agent reply's Markdown.
        case prose(ReplyRow)
        /// A transcript row shown whole: a message, a thought, a notice, a
        /// failure, images, a time marker. `isOpen` is whether the person
        /// opened what it folds.
        case row(TranscriptRow, isOpen: Bool)
        /// A run of ordinary tool actions. While it is open, the actions
        /// follow as `.step` blocks.
        case actionGroup(count: Int, isOpen: Bool)
        /// One call of a run.
        case step(TranscriptRow, isOpen: Bool)
        /// The line between what this phone has shown and what came since.
        case seenDivider
        /// A message that waits to reach the agent.
        case pending(PendingRow)
        /// How many queued messages wait beyond the ones shown.
        case moreQueued(Int)
        /// A warning the thread could not place in a turn.
        case warning(UnplacedWarning)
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
    public let lead: Lead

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
    ///   - opened: the disclosures the person toggled away from the preset's default.
    ///   - findDisclosures: temporary open or folded state for matching Find results.
    ///   - dividerTurnId: the first turn not seen to its end, when the seen
    ///     divider shows.
    ///   - pending: what waits to reach the agent.
    ///   - warnings: the warnings the thread could not place in a turn.
    ///   - reply: the parsed Markdown of the reply with a row key. A reply
    ///     with no parsed rows has no blocks yet.
    @MainActor
    static func arrange(
        rows: [TranscriptRow],
        opened: Set<String> = [],
        findDisclosures: [String: Bool] = [:],
        verbosity: TranscriptVerbosity = .tools,
        dividerTurnId: String? = nil,
        pending: PendingRows? = nil,
        warnings: [UnplacedWarning] = [],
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
            findDisclosures[id] ?? (byDefault != opened.contains(id))
        }

        /// How a block of `joins` stands to the block above it.
        func lead(_ joins: Group?) -> Lead {
            if blocks.isEmpty { return .first }
            if let joins, joins.continues(group) { return .continues }
            if case .machinery = group { return .followsMachinery }
            return .follows
        }

        func append(_ id: String, _ content: Content, row: TranscriptRow?, joins: Group) {
            blocks.append(
                TranscriptBlock(id: id, rowKey: row?.key, turnId: row?.turnId, position: row?.position, content: content, lead: lead(joins)))
            group = joins
        }

        for row in rows {
            if !dividerPlaced, row.turnId == dividerTurnId {
                dividerPlaced = true
                blocks.append(
                    TranscriptBlock(id: "seen", rowKey: nil, turnId: dividerTurnId, content: .seenDivider, lead: lead(nil)))
                group = nil
            }
            let first = blocks.count
            switch row.content {
            case .question:
                // The question dock shows it.
                continue
            case .assistant:
                let key = row.key
                guard let content = reply(key) else { continue }
                let markdown = content.rows
                for (index, markdownRow) in markdown.enumerated() {
                    append(
                        "\(key)#\(markdownRow.id.blockSuffix)",
                        .prose(ReplyRow(reply: content, index: index, node: markdownRow.id, isLast: index == markdown.count - 1)),
                        row: row, joins: .reply(key))
                }
            case .run(let run):
                func appendStep(_ step: TranscriptRow, opensDetails: Bool) {
                    if step.isFailedStep {
                        append(
                            step.key,
                            .row(step, isOpen: isOpen(step.key, byDefault: verbosity.stepDetailsOpenByDefault)),
                            row: step, joins: .other)
                    } else {
                        append(
                            step.key,
                            .step(step, isOpen: isOpen(step.key, byDefault: opensDetails)),
                            row: step, joins: .machinery(row.turnId))
                    }
                    lastBlock[step.transcriptKey ?? step.id] = blocks.count - 1
                }
                if verbosity.arrangesActionGroups {
                    for span in actionSpans(in: run) {
                        guard let first = span.steps.first else { continue }
                        guard let id = span.id else {
                            appendStep(first, opensDetails: verbosity.stepDetailsOpenByDefault)
                            continue
                        }
                        let open = isOpen(id, byDefault: verbosity.actionGroupOpensByDefault)
                        append(
                            id, .actionGroup(count: span.steps.count, isOpen: open), row: first,
                            joins: .machinery(row.turnId))
                        let group = blocks.count - 1
                        if open {
                            for step in span.steps { appendStep(step, opensDetails: false) }
                        } else {
                            for step in span.steps {
                                lastBlock[step.transcriptKey ?? step.id] = group
                            }
                        }
                    }
                } else {
                    for step in run.steps {
                        appendStep(step, opensDetails: verbosity.stepDetailsOpenByDefault)
                    }
                }
            case .activity(let activity):
                let opens = activity.family == .reasoning
                    ? verbosity.vector.thinkingOpenByDefault : verbosity.stepDetailsOpenByDefault
                append(row.key, .row(row, isOpen: isOpen(row.key, byDefault: opens)), row: row, joins: .machinery(row.turnId))
            case .failure(let failure):
                // A thought its turn cut short is still a thought.
                let joins: Group
                if case .thought = failure.kind { joins = .machinery(row.turnId) } else { joins = .other }
                append(row.key, .row(row, isOpen: isOpen(row.key)), row: row, joins: joins)
            case .attachments(let attachments):
                // Images name the row they belong to by its transcript key,
                // and a row without one by its id, which their own id holds.
                let source = attachments.sourceTranscriptKey ?? String(row.id.dropLast(attachmentsSuffix.count))
                append(row.key, .row(row, isOpen: false), row: row, joins: .images(of: source))
            case .user, .note, .notice, .time, .metrics:
                append(
                    row.key, .row(row, isOpen: isOpen(row.key)), row: row,
                    joins: .message(row.transcriptKey ?? row.id))
            }
            if blocks.count > first { lastBlock[row.transcriptKey ?? row.id] = blocks.count - 1 }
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
            // What stood under the item now stands under a warning.
            if index < blocks.count, blocks[index].lead == .continues {
                blocks[index] = blocks[index].leading(.follows)
            }
            blocks.insert(Self.warning(warning), at: index)
        }
        for warning in trailing {
            blocks.append(Self.warning(warning, first: blocks.isEmpty))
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

    private static func warning(_ warning: UnplacedWarning, first: Bool = false) -> TranscriptBlock {
        TranscriptBlock(
            id: "warning:\(warning.id)", rowKey: nil, turnId: nil, content: .warning(warning),
            lead: first ? .first : .follows)
    }

    private func leading(_ lead: Lead) -> TranscriptBlock {
        TranscriptBlock(id: id, rowKey: rowKey, turnId: turnId, content: content, lead: lead)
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

/// What `TranscriptRows` ends the id of a row of images with.
private let attachmentsSuffix = ":attachments"

extension TranscriptRow {
    /// A call that failed, which never joins an action group.
    fileprivate var isFailedStep: Bool {
        if case .activity(let activity) = content { return activity.state == .failed }
        return false
    }
}

/// A stretch of a run's calls that stands together: either an action group,
/// or one call that stays a row of its own.
struct ActionSpan {
    var steps: [TranscriptRow]
    /// The group's disclosure id; nil for a call that stands alone.
    var id: String?
}

/// The id an action group stands under: the run's key for the first group,
/// which stays put as calls arrive, and its first call's key after that.
func actionGroupID(_ key: String) -> String {
    "action-group:\(key)"
}

/// A run's calls split into the stretches the named levels arrange. At Chat
/// and Intent, consecutive ordinary calls make one action group; a failed or
/// non-ordinary call, or a result message that is not a logical action, stands
/// on its own.
func actionSpans(in run: Run) -> [ActionSpan] {
    var spans: [ActionSpan] = []
    var actions: [TranscriptRow] = []
    func flush() {
        guard !actions.isEmpty else { return }
        let id = spans.isEmpty ? actionGroupID(run.key) : actionGroupID(actions[0].key)
        spans.append(ActionSpan(steps: actions, id: id))
        actions.removeAll(keepingCapacity: true)
    }
    for step in run.steps {
        if step.isOrdinaryAction {
            actions.append(step)
        } else {
            flush()
            spans.append(ActionSpan(steps: [step], id: nil))
        }
    }
    flush()
    return spans
}

extension TranscriptRow {
    /// A completed ordinary tool call, the only call an action group holds.
    fileprivate var isOrdinaryAction: Bool {
        guard case .activity(let activity) = content else { return false }
        return activity.family == .tool && activity.state != .failed && isOrdinaryToolName(activity.toolName)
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
        switch content {
        case .prose(let prose):
            return prose.row?.plainText ?? ""
        case .row(let row, let isOpen):
            return row.searchText(isOpen: isOpen)
        case .step(let step, let isOpen):
            return step.searchText(isOpen: isOpen)
        case .pending(let pending):
            return pending.text
        case .warning(let warning):
            return [warning.text, warning.warning.title, warning.warning.hint].compactMap { $0 }.joined(separator: "\n")
        case .actionGroup, .seenDivider, .moreQueued:
            return ""
        }
    }
}

extension TranscriptRow {
    func searchText(isOpen: Bool) -> String {
        switch content {
        case .user(let message):
            return message.text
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
            return fields.compactMap { $0 }.filter { !$0.isEmpty && seen.insert($0).inserted }.joined(separator: "\n")
        case .notice(let notice):
            guard let fragments = notice.notifications else {
                var fields = [notice.text, notice.hint]
                switch notice.event {
                case .quietYield(_, let commentary): fields.append(commentary)
                case .pluginLoaded(let name, _): fields.append(name)
                case .approvalDecision(let decision): fields += [decision.tool, decision.deniedPath]
                default: break
                }
                return fields.compactMap { $0 }.joined(separator: "\n")
            }
            return fragments.map { fragment in
                switch fragment {
                case .text(let text):
                    return text
                case .notification(let notification):
                    return [
                        notification.name, notification.intent, notification.description, notification.message,
                        notification.prose, notification.excerpt, notification.error,
                    ].compactMap { $0 }.joined(separator: "\n")
                }
            }.joined(separator: "\n")
        case .failure(let failure):
            switch failure.kind {
            case .turn(let error):
                return [error.title, error.message, error.hint].joined(separator: "\n")
            case .warning(let warning):
                return [warning.title, warning.message, warning.hint].compactMap { $0 }.joined(separator: "\n")
            case .thought(let text, _):
                return isOpen ? thoughtText(text) : ""
            }
        case .attachments(let attachments):
            return attachments.images.compactMap(\.image.name).joined(separator: "\n")
        case .run, .question, .time, .metrics:
            return ""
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
        case .housekeeping(_, let target): [target]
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
private func thoughtText(_ source: String) -> String {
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
