import AppWireTypes
import Foundation
import Observation

// The composer for one session: the draft (ported from native's draft
// repository, minus multi-writer adoption), the send gate applied to it
// (mobile-native/src/session/sendAction.ts), and the verbs it submits through
// the mutation runtime.

/// The specific marker occurrence written by staging an attachment.
public struct ComposerAttachmentAnchor: Codable, Hashable, Sendable {
    public let marker: Int
    public var offset: Int

    public func range(in text: String, attachment: ComposerAttachment) -> Range<String.Index>? {
        let literal = attachment.markerText
        guard offset >= 0, let range = Range(NSRange(location: offset, length: literal.utf16.count), in: text),
              text[range] == literal else { return nil }
        return range
    }
}

/// The draft as persisted: what the person typed and staged, kept as they
/// type so a fold, a relaunch or a crash loses nothing.
public struct ComposerDraft: Codable, Hashable, Sendable {
    public var text: String
    var catalog: [CatalogSelection]?
    var inlineSelections: [InputMention]?
    var stagedAnchors: [ComposerAttachmentAnchor]?
    var adoptedForMutation: String?
    var receivedShares: Set<UUID>?
    var pendingSubmission: UUID?
    struct Move: Codable, Hashable, Sendable {
        var destinationKey: String
        var receipt: String
    }
    var pendingMove: Move?
    public var separateSelections: [CatalogSelection] { catalog ?? [] }
    public var mentions: [InputMention] { inlineSelections ?? [] }
    public var attachmentAnchors: [ComposerAttachmentAnchor] { stagedAnchors ?? [] }
    public var selections: [CatalogSelection] { separateSelections + mentions.compactMap(CatalogSelection.init) }
    public var attachments: [ComposerAttachment]
    /// The next attachment marker; only grows, so a marker is never reused
    /// within a draft.
    public var nextMarker: Int
    /// A refused message restored into this draft whose refusal left its
    /// delivery uncertain; nil otherwise.
    public var earlierCopy: EarlierCopy?

    public init(text: String = "", attachments: [ComposerAttachment] = [], nextMarker: Int = 1) {
        self.text = text
        self.attachments = attachments
        self.nextMarker = nextMarker
    }

    mutating func replaceText(_ next: String, replacing edit: NSRange? = nil) {
        guard next != text else { return }
        let change = edit.flatMap { range in
            Range(range, in: text).map { _ in range }
        } ?? Self.changedRange(from: text, to: next)
        let delta = next.utf16.count - text.utf16.count
        func adjusted(_ offset: Int, length: Int) -> Int? {
            if offset + length <= change.location { return offset }
            return offset >= NSMaxRange(change) ? offset + delta : nil
        }
        inlineSelections = inlineSelections?.compactMap { mention in
            guard let offset = adjusted(mention.offset, length: 1 + mention.name.utf16.count) else { return nil }
            let shifted = mention.shifted(by: offset - mention.offset)
            return shifted.range(in: next) == nil ? nil : shifted
        }
        stagedAnchors = stagedAnchors?.compactMap { anchor in
            guard let attachment = attachments.first(where: { $0.marker == anchor.marker }),
                  let offset = adjusted(anchor.offset, length: attachment.markerText.utf16.count) else { return nil }
            let shifted = ComposerAttachmentAnchor(marker: anchor.marker, offset: offset)
            return shifted.range(in: next, attachment: attachment) == nil ? nil : shifted
        }
        text = next
    }

    /// Used for whole-string edits whose caller does not know the splice.
    private static func changedRange(from before: String, to after: String) -> NSRange {
        if after.hasSuffix(before), !after.hasPrefix(before) { return NSRange(location: 0, length: 0) }
        let old = Array(before.utf16)
        let new = Array(after.utf16)
        let prefix = zip(old, new).prefix(while: { $0 == $1 }).count
        let suffix = zip(old.dropFirst(prefix).reversed(), new.dropFirst(prefix).reversed()).prefix(while: { $0 == $1 }).count
        return NSRange(location: prefix, length: old.count - prefix - suffix)
    }

    mutating func append(_ addition: String, mentions added: [InputMention], separate: [CatalogSelection],
                         anchors: [ComposerAttachmentAnchor]? = nil) {
        let combined = ComposerInput.mergeDraftText(text, adding: addition)
        let offset = combined.utf16.count - addition.utf16.count
        replaceText(combined)
        inlineSelections = mentions + added.map { $0.shifted(by: offset) }
        catalog = separateSelections + separate.filter { !separateSelections.contains($0) }
        if let anchors {
            stagedAnchors = attachmentAnchors + anchors.map { ComposerAttachmentAnchor(marker: $0.marker, offset: $0.offset + offset) }
        }
    }

    mutating func transformText(_ transform: (String) -> String) {
        let before = text
        text = transform(before)
        inlineSelections = inlineSelections?.compactMap { mention in
            guard let range = mention.range(in: before) else { return nil }
            let shifted = mention.shifted(by: transform(String(before[..<range.lowerBound])).utf16.count - mention.offset)
            return shifted.range(in: text) == nil ? nil : shifted
        }
    }

    /// Rebase the original occurrences through marker renumbering before
    /// appending this draft to another draft.
    mutating func renumberAttachmentReferences(using renumbered: [String: ComposerAttachment]) {
        let before = text
        let anchors = stagedAnchors
        let attachments = attachments
        let names = renumbered.mapValues(\.markerText)
        func transform(_ text: String) -> String {
            if let anchors {
                return ComposerInput.replacingAttachmentAnchors(in: text, anchors: anchors, attachments: attachments) {
                    renumbered["\($0.kind.rawValue):\($0.marker)"]?.markerText
                }
            }
            return ComposerInput.remapMarkers(in: text, using: names)
        }
        transformText(transform)
        stagedAnchors = anchors?.compactMap { anchor in
            guard let old = attachments.first(where: { $0.marker == anchor.marker }),
                  let item = renumbered["\(old.kind.rawValue):\(old.marker)"],
                  let range = anchor.range(in: before, attachment: old) else { return nil }
            let offset = transform(String(before[..<range.lowerBound])).utf16.count
            return ComposerAttachmentAnchor(marker: item.marker, offset: offset)
        }
    }

    mutating func insertSelection(_ selection: CatalogSelection, replacing range: Range<String.Index>, with replacement: String) {
        let edit = NSRange(range, in: text)
        let next = text.replacingCharacters(in: range, with: replacement)
        let mention = InputMention(kind: selection.mentionKind, name: selection.name, offset: edit.location)
        guard mention.range(in: next) != nil else { return }
        replaceText(next, replacing: edit)
        inlineSelections = (mentions.filter { $0.offset != edit.location } + [mention]).sorted { $0.offset < $1.offset }
    }

    mutating func insertAttachmentAnchor(_ attachment: ComposerAttachment, at selection: Range<String.Index>) {
        let insertion = selection.upperBound..<selection.upperBound
        let before = text[..<insertion.lowerBound]
        let after = text[insertion.upperBound...]
        let leading = before.last.map { $0.isWhitespace ? "" : " " } ?? ""
        let trailing = after.first.map { $0.isWhitespace ? "" : " " } ?? " "
        let replacement = leading + attachment.markerText + trailing
        let anchor = ComposerAttachmentAnchor(marker: attachment.marker, offset: before.utf16.count + leading.utf16.count)
        replaceText(text.replacingCharacters(in: insertion, with: replacement), replacing: NSRange(insertion, in: text))
        stagedAnchors = (stagedAnchors ?? []) + [anchor]
    }

    mutating func removeAttachment(_ attachment: ComposerAttachment) {
        if let anchors = stagedAnchors {
            for anchor in anchors.filter({ $0.marker == attachment.marker }).sorted(by: { $0.offset > $1.offset }) {
                if let range = anchor.range(in: text, attachment: attachment) {
                    replaceText(text.replacingCharacters(in: range, with: ""), replacing: NSRange(range, in: text))
                }
            }
        } else {
            transformText { $0.replacingOccurrences(of: attachment.markerText, with: "") }
        }
        attachments.removeAll { $0.marker == attachment.marker }
    }

    public var isEmpty: Bool { text.isEmpty && attachments.isEmpty && selections.isEmpty }
}

/// A refused message the draft holds again, whose earlier copy the hub may
/// already have delivered.
///
/// The rule, after the web outbox's wire inheritance: a resend of the same
/// message goes out verbatim under the earlier copy's own id, so the hub's
/// journal replays it if the earlier copy landed and it can never arrive
/// twice. A draft the person changed, or one the message was merged into, is
/// new work and goes under a fresh id; the composer says whether the earlier
/// copy is known to have arrived so the person can decide.
public struct EarlierCopy: Codable, Hashable, Sendable {
    /// The refused message as it went out.
    public var record: MutationRecord
    /// The draft text and attachment markers the restore produced, when the
    /// draft held nothing else; a draft still equal to them is the same
    /// message. Nil when the restore merged into other text.
    public var restoredText: String?
    public var restoredMarkers: [Int]?
}

/// Whether the earlier copy of a restored message arrived.
public enum EarlierCopyDelivery: Hashable, Sendable {
    /// No read has named it yet; it may still have been delivered.
    case uncertain
    /// The thread names it: the session has it.
    case delivered
}

/// Why the composer did not submit.
public enum ComposerSubmitError: Error, Hashable, Sendable {
    /// The thread has not been read yet, so there is no identity to fence on.
    case threadUnknown
    /// The action is not available now; the composer's `actions` say why.
    case unavailable
    /// The staged attachments break a limit.
    case attachments(AttachmentRejection)
}

@MainActor
@Observable
public final class ComposerStore {
    public let ref: String
    public private(set) var draft = ComposerDraft()
    /// An in-flight command can finish saving after the conversation closes.
    /// Keep its recovery copy live without retaining the thread or its session.
    @MainActor @Observable final class DraftRecovery {
        var unsaved: ComposerDraft?
    }
    private(set) var draftRecovery = DraftRecovery()
    public var draftSaveFailed: Bool { draftRecovery.unsaved != nil }
    public private(set) var readIssue: SavedWorkReadIssue? = .cannotRead

    @ObservationIgnored private let runtime: MutationRuntime
    @ObservationIgnored private let source: any MutationThreadSource
    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let draftKey: String
    @ObservationIgnored private let draftWrites = DraftWriter()
    /// The queue can drop a promoted entry before the session names its steer.
    /// Keep the sender for the preview only, keyed by the promotion's own id.
    @ObservationIgnored private var promotedSenders: [String: SessionActor] = [:]
    /// Hears the id of a message the person took back that provably never left
    /// this phone.
    @ObservationIgnored var onTakenBack: (@MainActor (String) -> Void)?

    /// The composer for `ref`, restoring the draft saved under `draftKey`
    /// (unique per hub and session). A failed read leaves its bytes in place.
    public init(
        ref: String,
        runtime: MutationRuntime,
        source: any MutationThreadSource,
        persistence: any Persistence,
        draftKey: String
    ) {
        self.ref = ref
        self.runtime = runtime
        self.source = source
        self.persistence = persistence
        self.draftKey = draftKey
        retryRead()
    }

    func retryRead() {
        guard readIssue != nil else { return }
        do {
            var saved = try persistence.load(ComposerDraft.self, forKey: draftKey) ?? ComposerDraft()
            if let move = saved.pendingMove,
               let destination = try persistence.load(ComposerDraft.self, forKey: move.destinationKey),
               destination.adoptedForMutation == move.receipt {
                // The matching receipt already proves the destination saved this draft.
                try? persistence.remove(forKey: draftKey)
                saved = ComposerDraft()
            }
            let submitted = try saved.pendingSubmission.map { try runtime.store.hasSubmittedDraft($0, for: ref) } ?? false
            draft = saved
            readIssue = nil
            if submitted { finishSubmission() }
        } catch {
            readIssue = error as? SavedWorkReadIssue ?? SavedWorkReadIssue(error)
        }
    }

    private func requireLoadedDraft() throws {
        if let readIssue {
            // The caller may have prepared a replacement against the empty placeholder.
            retryRead()
            throw readIssue
        }
    }

    // MARK: Editing

    /// Native typing updates the visible draft without waiting for storage.
    public func setText(_ text: String, replacing edit: NSRange? = nil, typing: Bool = false) throws {
        try save(background: typing) { $0.replaceText(text, replacing: edit) }
    }

    public func insertSelection(_ selection: CatalogSelection, replacing range: Range<String.Index>, with replacement: String) throws {
        try save { $0.insertSelection(selection, replacing: range, with: replacement) }
    }

    /// Appends the selected words as Markdown, preserving the existing draft
    /// and the whitespace inside the selection, including indented code.
    public func appendQuote(_ passage: String) throws {
        guard !passage.isEmpty else { return }
        try save(background: true) { draft in
            if !draft.text.isEmpty && !draft.text.hasSuffix("\n\n") {
                draft.text += draft.text.hasSuffix("\n") ? "\n" : "\n\n"
            }
            draft.text += "> " + passage.replacingOccurrences(of: "\n", with: "\n> ") + "\n\n"
        }
    }

    func acceptShare(id: UUID, text: String, attachments: [ComposerAttachment], pending: Set<UUID> = []) throws {
        if draft.receivedShares?.contains(id) == true { return }
        var next = draft
        try next.appendShare(text: text, attachments: attachments)
        next.receivedShares = (draft.receivedShares ?? []).intersection(pending).union([id])
        try save { $0 = next }
    }

    public func toggleSelection(_ selection: CatalogSelection, updatingText text: String? = nil) throws {
        try save { draft in
            let isSelected = draft.separateSelections.contains(selection)
            if let text { draft.replaceText(text) }
            var selected = draft.separateSelections
            if isSelected { selected.removeAll { $0 == selection } }
            else { selected.append(selection) }
            draft.catalog = selected.isEmpty ? nil : selected
        }
    }

    /// Stages an attachment after checking the count and file budgets, and
    /// returns it; the view places its `markerText` in the draft. An image
    /// should already be prepared (`ImagePreparation`).
    @discardableResult
    public func addAttachment(kind: AttachmentKind, mediaType: String, data: Data, name: String?,
                              insertingAt selection: Range<String.Index>? = nil) throws -> ComposerAttachment {
        let fileBytes = draft.attachments.filter { $0.kind == .file }.reduce(0) { $0 + $1.data.count }
        let totalBytes = draft.attachments.reduce(0) { $0 + $1.data.count }
        // The caller already chose the kind; a file is measured as a file
        // whatever its media type, and an image by its prepared bytes.
        if let rejection = AttachmentLimits.admissionRejection(
            mediaType: kind == .image ? mediaType : "",
            byteCount: data.count,
            reservedCount: draft.attachments.count,
            stagedFileBytes: fileBytes,
            stagedTotalBytes: totalBytes
        ) ?? AttachmentLimits.sizeRejection(byteCount: data.count, kind: kind) {
            throw ComposerSubmitError.attachments(rejection)
        }
        let attachment = ComposerAttachment(marker: draft.nextMarker, kind: kind, mediaType: mediaType, data: data, name: name)
        try save(background: true) {
            $0.attachments.append(attachment)
            $0.nextMarker += 1
            if let selection { $0.insertAttachmentAnchor(attachment, at: selection) }
        }
        return attachment
    }

    /// Unstages an attachment and removes its anchors from the text.
    public func removeAttachment(marker: Int) throws {
        guard let attachment = draft.attachments.first(where: { $0.marker == marker }) else { return }
        try save(background: true) { $0.removeAttachment(attachment) }
    }

    private func save(background: Bool = false, _ change: (inout ComposerDraft) -> Void) throws {
        try requireLoadedDraft()
        var next = draft
        change(&next)
        next.pendingMove = nil
        next.pendingSubmission = nil
        next.adoptedForMutation = next.adoptedForMutation ?? draft.adoptedForMutation
        if next.isEmpty {
            // An emptied draft let the restored message go.
            next.earlierCopy = nil
        }
        next.receivedShares = next.receivedShares ?? draft.receivedShares
        if background {
            draftWrites.enqueue { [self, next] in
                try writeDraft(next)
            } completion: { [weak self] saved in
                self?.draftRecovery.unsaved = saved ? nil : next
            }
        } else {
            try persist(next)
        }
        draft = next
    }

    func flushDraft() {
        draftWrites.flush()
    }

    func afterDraftSave(_ action: @escaping () -> Void) {
        draftWrites.whenIdle(action)
    }

    /// A failed final edit is newer than the copy on disk.
    func restoreUnsaved(_ draftRecovery: DraftRecovery) {
        guard let value = draftRecovery.unsaved else { return }
        draft = value
        self.draftRecovery = draftRecovery
        readIssue = nil
    }

    private func persist(_ next: ComposerDraft) throws {
        flushDraft()
        try writeDraft(next)
        draftRecovery.unsaved = nil
    }

    private nonisolated func writeDraft(_ next: ComposerDraft) throws {
        if next.isEmpty && next.adoptedForMutation == nil && next.receivedShares == nil {
            try persistence.remove(forKey: draftKey)
        } else {
            try persistence.save(next, forKey: draftKey)
        }
    }

    /// A matching receipt in the queue proves ownership even after its row settles.
    /// A failure before enqueue leaves editable work; a failure after it leaves only cleanup.
    private func submitCurrentDraft(_ enqueue: (UUID) throws -> MutationRecord) throws -> MutationRecord {
        try requireLoadedDraft()
        let id = draft.pendingSubmission ?? UUID()
        if draft.pendingSubmission == nil {
            var prepared = draft
            prepared.pendingSubmission = id
            try persist(prepared)
            draft = prepared
        }
        let record = try enqueue(id)
        finishSubmission()
        return record
    }

    private func finishSubmission() {
        var cleared = ComposerDraft(nextMarker: draft.nextMarker)
        cleared.receivedShares = draft.receivedShares
        cleared.adoptedForMutation = draft.adoptedForMutation
        draft = cleared
        try? persist(cleared)
    }

    /// A move receipt distinguishes a copied draft from new typing if the
    /// app closes between writing the destination and clearing the source.
    func moveDraft(to destination: ComposerStore, target: MutationTarget, for sendID: String) throws {
        try requireLoadedDraft()
        try destination.requireLoadedDraft()
        guard !draft.isEmpty, destination !== self else { return }
        flushDraft()
        destination.flushDraft()
        var incoming = draft
        let move: ComposerDraft.Move
        if let pending = incoming.pendingMove, pending.destinationKey == destination.draftKey {
            move = pending
        } else {
            move = ComposerDraft.Move(destinationKey: destination.draftKey, receipt: sendID + "." + UUID().uuidString)
        }
        if incoming.pendingMove != move {
            incoming.pendingMove = move
            try persist(incoming)
            draft = incoming
        }
        if destination.draft.adoptedForMutation != move.receipt {
            try destination.save { next in
                if next.isEmpty {
                    next = incoming
                } else {
                    var renumbered: [String: ComposerAttachment] = [:]
                    for var attachment in incoming.attachments {
                        let old = attachment.marker
                        attachment.marker = next.nextMarker
                        next.nextMarker += 1
                        next.attachments.append(attachment)
                        renumbered["\(attachment.kind.rawValue):\(old)"] = attachment
                    }
                    var moved = incoming
                    moved.renumberAttachmentReferences(using: renumbered)
                    next.append(moved.text, mentions: moved.mentions, separate: moved.separateSelections, anchors: moved.stagedAnchors)
                    next.earlierCopy = next.earlierCopy ?? incoming.earlierCopy
                    next.earlierCopy?.restoredText = nil
                }
                if var copy = next.earlierCopy, copy.record.targetRef == ref {
                    copy.record.targetRef = target.ref
                    copy.record.threadId = target.threadId
                    copy.record.instanceId = target.expectedInstanceId
                    copy.record.payload.retarget(target)
                    next.earlierCopy = copy
                }
                next.adoptedForMutation = move.receipt
            }
        }
        draft = ComposerDraft()
        try persistence.remove(forKey: draftKey)
    }

    // MARK: What is on offer

    private var hasText: Bool { !draft.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }

    /// The primary action and each action's availability, from the thread,
    /// this phone's own pending sends, the connection and the draft.
    public var actions: ComposerActions {
        let thread = source.thread
        var actions = ComposerActions(
            statusType: thread?.status.type ?? "",
            capabilities: thread?.capabilities ?? ThreadCapabilities(),
            queueDepth: thread?.queue?.depth ?? 0,
            hasPendingSend: runtime.hasPendingSend(to: ref, on: thread),
            connected: runtime.isConnected,
            recovery: recovery,
            policy: .native,
            hasText: hasText,
            hasAttachments: !draft.attachments.isEmpty,
            hasSkills: !draft.selections.isEmpty
        )
        guard let thread else {
            // Before this connection's read, Send records the message against
            // the identity the phone holds, and the runtime's own read decides
            // it. A session the hub will not serve at all takes nothing.
            guard source.provisionalTarget != nil else {
                let reason: SendQueueReason = runtime.isConnected ? .sendUnavailable : .offlineNoQueue
                actions.sendDecision = SendQueueDecision(.none, reason)
                actions.send = .unavailable(.gate(reason))
                return actions
            }
            actions.sendDecision = SendQueueDecision(.send, .awaitingRead)
            let hasContent = hasText || !draft.attachments.isEmpty || !draft.selections.isEmpty
            if !hasContent {
                actions.send = .unavailable(.nothingToSend)
            } else if unchangedEarlierCopy != nil || draft.sessionCommand != nil {
                // An earlier copy's resend keeps the payload it first went
                // with, and an Evener command is a prompt to a foreign
                // harness: only the read can say which applies.
                actions.send = .unavailable(.gate(.awaitingRead))
            } else {
                actions.send = .available
            }
            return actions
        }
        if let unsupported = thread.unsupportedInput(attachments: draft.attachments.map(\.kind), selections: draft.selections) {
            actions.send = .unavailable(.unsupported(unsupported))
            actions.steer = .unavailable(.unsupported(unsupported))
        }
        return actions
    }

    /// The restored message the draft still holds exactly, whose resend goes
    /// verbatim under its own id; nil otherwise.
    private var unchangedEarlierCopy: EarlierCopy? {
        guard let copy = draft.earlierCopy, copy.restoredText == draft.text,
              copy.restoredMarkers == draft.attachments.map(\.marker),
              Set(copy.record.displayInput?.compactMap(CatalogSelection.from) ?? []) == Set(draft.selections)
        else { return nil }
        return copy
    }

    /// Messages on their way, uncertain, or accepted and not yet shown.
    public var pendingInputs: [PendingInput] {
        var inputs = runtime.pendingInputs(for: ref)
        guard !promotedSenders.isEmpty else { return inputs }
        var visible: [String: SessionActor] = [:]
        for index in inputs.indices where inputs[index].promotedEntryId != nil {
            let id = inputs[index].id
            inputs[index].promotedSender = promotedSenders[id]
            visible[id] = promotedSenders[id]
        }
        promotedSenders = visible
        return inputs
    }
    private var recovery: SendQueueRecovery { source.thread?.sendRecovery ?? .none }
    /// Messages a Stop held before they left the phone.
    public var heldByStop: [MutationRecord] { runtime.heldByStop(for: ref) }
    /// Messages the hub refused, with its reason.
    public var refused: [MutationRecord] { runtime.refused(for: ref) }

    /// For a restored message whose refusal left delivery uncertain, whether
    /// the thread as read now names its earlier copy; nil when the draft
    /// holds no such message.
    public var earlierCopyDelivery: EarlierCopyDelivery? {
        guard let copy = draft.earlierCopy else { return nil }
        let id = copy.record.wireId
        guard let thread = source.thread else { return .uncertain }
        let named = thread.pendingMutations.contains { $0.clientMutationId == id }
            || thread.queue?.clientMutationIds.contains(id) == true
            || thread.turns.contains { $0.items.contains { $0.clientMutationId == id } }
        return named ? .delivered : .uncertain
    }

    // MARK: Submitting

    /// The primary Send: sends, queues behind a running turn, or (for a
    /// shut-down session) sends the turn/start that resumes it. The draft
    /// clears once the message is in the outbox; the outbox keeps the
    /// composer's text until the hub accepts or refuses it.
    ///
    /// Before this connection has read the session, the message is recorded
    /// as provisional and the mutation runtime's read chooses among those
    /// verbs by the same gate.
    ///
    /// A draft that is still exactly a restored message whose delivery is
    /// uncertain resends that message verbatim under its own id
    /// (`EarlierCopy`).
    @discardableResult
    public func send() throws -> MutationRecord {
        let barrier = runtime.stopBarrier(for: ref)
        let actions = actions
        guard actions.send.isAvailable else { throw ComposerSubmitError.unavailable }
        if let copy = unchangedEarlierCopy {
            return try submitCurrentDraft { id in
                try runtime.resend(copy.record, barrier: barrier, resumeForSend: recovery == .sendResumes, submittedDraft: id)
            }
        }
        guard source.thread != nil else { return try submitDraft(verb: .send, barrier: barrier) }
        return try submitDraft(verb: try verb(for: actions.sendDecision), barrier: barrier)
    }

    /// Steer: changes the work underway, draining the queue first when it
    /// holds anything or when attachments are staged.
    @discardableResult
    public func steer() throws -> MutationRecord {
        let barrier = runtime.stopBarrier(for: ref)
        let actions = actions
        guard actions.steer.isAvailable else { throw ComposerSubmitError.unavailable }
        switch actions.steerRoute {
        case .steer:
            return try submitDraft(verb: .steer, barrier: barrier)
        case .drain:
            let revision = source.thread?.queue?.revision ?? 0
            return try submitDraft(verb: .drain(expectedQueueRevision: revision), barrier: barrier)
        case .none:
            throw ComposerSubmitError.unavailable
        }
    }

    /// Stop: cancels this session's messages that never left the phone and
    /// interrupts the turn, in one durable step.
    @discardableResult
    public func stop() throws -> MutationRecord {
        guard actions.stop.isAvailable else { throw ComposerSubmitError.unavailable }
        guard let thread = source.thread else { throw ComposerSubmitError.threadUnknown }
        return try runtime.stop(MutationTarget(thread), runningTurnId: thread.runningTurnId)
    }

    /// Sends `text` as the person's own message without touching the draft:
    /// how the question dock's composed answers go out, as the React Native
    /// client sends them (screens.tsx sendAnswers). Connected, answers are a
    /// plain send that needs the session's send control, whatever this
    /// phone's own pending sends; offline they wait in the outbox through the
    /// composer's Send or Queue decision.
    @discardableResult
    public func sendText(_ text: String) throws -> MutationRecord {
        let barrier = runtime.stopBarrier(for: ref)
        guard let thread = source.thread else { throw ComposerSubmitError.threadUnknown }
        let verb: ComposerVerb
        if runtime.isConnected && !thread.resumeRequired {
            let controls = SessionControls(
                statusType: thread.status.type, capabilities: thread.capabilities, queueDepth: thread.queue?.depth ?? 0
            )
            guard controls.send else { throw ComposerSubmitError.unavailable }
            verb = .send
        } else {
            verb = try self.verb(for: thread.sendDecision(
                hasPendingSend: runtime.hasPendingSend(to: ref, on: thread), connected: runtime.isConnected))
        }
        let input = ComposerInput.build(text: text)
        return try runtime.submit(verb, to: MutationTarget(thread), input: input, composerText: text, barrier: barrier)
    }

    private func verb(for decision: SendQueueDecision) throws -> ComposerVerb {
        guard let verb = ComposerVerb(decision, recovery: recovery) else { throw ComposerSubmitError.unavailable }
        return verb
    }

    /// Submits the draft with `verb` to the thread as read; with no thread
    /// read on this connection, records it as provisional against the
    /// identity the phone holds.
    private func submitDraft(verb: ComposerVerb, barrier: MutationStopBarrier) throws -> MutationRecord {
        guard let target = source.thread.map(MutationTarget.init) ?? source.provisionalTarget else {
            throw ComposerSubmitError.threadUnknown
        }
        let current = draft
        if let rejection = AttachmentLimits.capsRejection(current.attachments.map { ($0.kind, $0.data.count) }) {
            throw ComposerSubmitError.attachments(rejection)
        }
        let input = ComposerInput.build(text: current.text, attachments: current.attachments, catalog: current.selections,
                                        mentions: current.mentions, attachmentAnchors: current.stagedAnchors)
        return try submitCurrentDraft { id in
            try runtime.submit(
                verb,
                to: target,
                input: input,
                attachments: current.attachments.map {
                    MutationAttachmentRef(marker: $0.marker, kind: $0.kind, name: $0.name ?? "", mediaType: $0.mediaType, size: $0.data.count)
                },
                composerText: current.text,
                composerMentions: current.mentions,
                composerAttachmentAnchors: current.stagedAnchors,
                submittedDraft: id,
                barrier: barrier,
                provisional: source.thread == nil
            )
        }
    }

    /// Puts a refused message back into the draft, after one blank line,
    /// with its attachments restaged, and drops the refused row.
    public func restoreRefused(_ clientMutationId: String) throws {
        guard let record = runtime.store.recovery(clientMutationId), record.targetRef == ref else { return }
        try restore(record)
        try runtime.store.discardRecovery(clientMutationId, targetRef: ref)
    }

    private func restore(_ record: MutationRecord) throws {
        guard record.canRestoreDraft else { throw WaitingMessageError.unavailable }
        let input = record.displayInput ?? []
        var restored: [ComposerAttachment] = []
        let refusedText = record.composerText ?? input.filter { $0.type == InputItemTypeValue.text }.map(\.text).joined(separator: "\n")
        var original = ComposerDraft(text: refusedText)
        original.inlineSelections = record.composerMentions
        original.stagedAnchors = record.composerAttachmentAnchors
        var nextMarker = draft.nextMarker
        var renumbered: [String: ComposerAttachment] = [:]
        for item in input where item.type == InputItemTypeValue.image || item.type == InputItemTypeValue.file {
            let kind: AttachmentKind = item.type == InputItemTypeValue.file ? .file : .image
            let oldMarker = item.metadata[InputItemTypeValue.markerMetadataKey].flatMap(Int.init)
            let attachment = ComposerAttachment(
                marker: nextMarker,
                kind: kind,
                mediaType: item.mediaType,
                data: item.data,
                name: item.name.isEmpty ? nil : item.name
            )
            if let oldMarker {
                var old = attachment
                old.marker = oldMarker
                original.attachments.append(old)
                renumbered["\(kind.rawValue):\(oldMarker)"] = attachment
            }
            restored.append(attachment)
            nextMarker += 1
        }
        original.renumberAttachmentReferences(using: renumbered)
        let textItems = input.filter { $0.type == InputItemTypeValue.text }
        let legacyMentions = textItems.count == 1 && textItems.first?.text == original.text ? textItems[0].mentions : []
        let mentions = record.composerMentions == nil ? legacyMentions : original.mentions
        let inline = Set(mentions.compactMap(CatalogSelection.init))
        try save {
            let alone = $0.isEmpty
            $0.append(original.text, mentions: mentions, separate: input.compactMap(CatalogSelection.from).filter { !inline.contains($0) },
                      anchors: original.stagedAnchors)
            $0.attachments += restored
            $0.nextMarker = nextMarker
            if record.deliveryUncertain {
                $0.earlierCopy = EarlierCopy(
                    record: record,
                    restoredText: alone ? $0.text : nil,
                    restoredMarkers: alone ? $0.attachments.map(\.marker) : nil
                )
            }
        }
    }

    // MARK: Waiting messages

    public struct QueuedSteer: Equatable {
        let target: MutationTarget
        let revision: UInt
        public let parked: Bool
    }

    /// A press drains only the session instance and queue revision the person saw.
    public var queuedSteer: QueuedSteer? {
        guard runtime.isConnected, let thread = source.thread, !thread.resumeRequired, !thread.retainedByParent,
              let queue = thread.queue else { return nil }
        let controls = SessionControls(statusType: thread.status.type, capabilities: thread.capabilities, queueDepth: queue.depth)
        guard controls.drainQueue else { return nil }
        let target = MutationTarget(thread)
        func drainsThisQueue(_ record: MutationRecord) -> Bool {
            guard case .drain(let params) = record.payload, record.state != .canceled else { return false }
            return params.expectedInstanceId == target.expectedInstanceId && params.expectedQueueRevision == queue.revision
        }
        guard !runtime.store.outbox(for: ref).contains(where: drainsThisQueue),
              !runtime.store.accepted(for: ref).contains(where: drainsThisQueue) else { return nil }
        return QueuedSteer(target: target, revision: queue.revision, parked: !controls.steer)
    }

    @discardableResult
    public func steerQueued(_ queue: QueuedSteer) throws -> MutationRecord {
        guard queuedSteer == queue else { throw WaitingMessageError.unavailable }
        return try runtime.submit(.drain(expectedQueueRevision: queue.revision), to: queue.target,
                                  input: [], barrier: runtime.stopBarrier(for: ref))
    }

    // Ported from mobile-native/src/session/ghosts.ts (queueGhosts,
    // whatCanActNow, ghostActionTarget) and the queued-message handlers of
    // mobile-native/src/screens.tsx (queuedGhostAction). Left out: edit of a
    // message in this phone's own outbox that has not gone out, and edit and
    // remove of one that is on its way.

    /// What `row` can be asked to do now. A queued message's actions go to
    /// the session's daemon, so none are on offer while the hub is away or the
    /// session is shut down, and none for an entry the hub gave no id or that
    /// has left the queue. This phone's own message can only be dropped, while
    /// it has not gone out or once its delivery is unknown; while the hub cannot
    /// read the session's history, it can always be taken back.
    public func actions(for row: PendingRow) -> Set<WaitingMessageAction> {
        switch row.origin {
        case .pending(let clientMutationId):
            if runtime.historyUnreadable(ref),
               let record = runtime.store.waitingInput(clientMutationId, targetRef: ref) {
                return record.canRestoreDraft ? [.edit, .remove] : [.remove]
            }
            // The row can be older than what the phone knows of its message.
            return runtime.store.outbox(clientMutationId)?.isDiscardable == true ? [.remove] : []
        case .queue:
            guard runtime.isConnected, let thread = source.thread, !shutDownStatuses.contains(thread.status.type),
                let entry = liveEntry(of: row, in: thread)
            else { return [] }
            var actions: Set<WaitingMessageAction> = [.remove]
            let controls = SessionControls(
                statusType: thread.status.type, capabilities: thread.capabilities, queueDepth: thread.queue?.depth ?? 0)
            if controls.drain { actions.insert(.steerNow) }
            if editableDraft(at: entry.index, in: thread) != nil { actions.insert(.edit) }
            return actions
        }
    }

    /// Where the message `row` showed sits in the queue now: the same entry
    /// at its current place, or nil once it has left. A press never acts on
    /// whatever now sits at the index the row was drawn with.
    private func liveEntry(of row: PendingRow, in thread: ThreadModel) -> (index: Int, id: String)? {
        guard case .queue(let index, let entryId) = row.origin, !entryId.isEmpty else { return nil }
        let ids = thread.queue?.ids ?? []
        if ids.indices.contains(index), ids[index] == entryId { return (index, entryId) }
        return ids.firstIndex(of: entryId).map { ($0, entryId) }
    }

    /// Editable queue entries carry their text and catalog positions. An
    /// attachment cannot be reconstructed from its display label.
    private func editableDraft(at index: Int, in thread: ThreadModel) -> (text: String, mentions: [InputMention], separate: [CatalogSelection])? {
        guard let queue = thread.queue, let id = queue.ids[safe: index] else { return nil }
        let inputs = QueuedMessageInputs(thread.pendingMutations, local: pendingInputs)
        let mutation = queue.clientMutationIds[safe: index]
        let full = inputs.input(entry: id, mutation: mutation)
        let hasQueueInputFacts = queue.skillNames.indices.contains(index) && queue.commandNames.indices.contains(index)
            && queue.mentions.indices.contains(index) && queue.imageCounts.indices.contains(index)
        guard !full.isEmpty || hasQueueInputFacts else { return nil }
        guard (queue.imageCounts[safe: index] ?? 0) == 0, (queue.fileCounts[safe: index] ?? 0) == 0,
              inputs.attachments(entry: id, mutation: mutation).isEmpty,
              full.allSatisfy({ ["text", "skill", "command"].contains($0.type) && $0.voicePresentation == nil })
        else { return nil }
        let text = queue.texts[safe: index] ?? (full.isEmpty ? nil : full.filter { $0.type == "text" }.map(\.text).joined(separator: "\n"))
        guard let text else { return nil }
        var selections = full.compactMap(CatalogSelection.from)
        selections += (queue.skillNames[safe: index] ?? []).map(CatalogSelection.skill)
        selections += (queue.commandNames[safe: index] ?? []).map(CatalogSelection.command)
        guard !text.trimmed.isEmpty || !selections.isEmpty else { return nil }
        let textItems = full.filter { $0.type == "text" }
        let mentions = queue.mentions[safe: index] ?? (textItems.count == 1 && textItems.first?.text == text ? textItems[0].mentions : [])
        guard mentions.allSatisfy({ $0.range(in: text) != nil && CatalogSelection($0).map(selections.contains) == true }) else { return nil }
        let inline = Set(mentions.compactMap(CatalogSelection.init))
        return (text, mentions, selections.filter { !inline.contains($0) })
    }

    /// Steers a queued message into the work underway now, or sends one whose
    /// session rests. It goes through the outbox like any steer.
    @discardableResult
    public func steerNow(_ row: PendingRow) throws -> MutationRecord {
        let barrier = runtime.stopBarrier(for: ref)
        guard actions(for: row).contains(.steerNow), let thread = source.thread,
            let entry = liveEntry(of: row, in: thread)
        else { throw WaitingMessageError.unavailable }
        let queue = thread.queue
        let restorable = editableDraft(at: entry.index, in: thread)
        let text = restorable?.text ?? queue?.texts[safe: entry.index] ?? queue?.preview[safe: entry.index] ?? ""
        var attachments = QueuedMessageInputs(thread.pendingMutations, local: pendingInputs)
            .attachments(entry: entry.id, mutation: queue?.clientMutationIds[safe: entry.index])
        for (type, count) in [("image", queue?.imageCount(at: entry.index)), ("file", queue?.fileCount(at: entry.index))] {
            let known = attachments.filter { $0.type == type }.count
            let missing = min(count ?? 0, AttachmentLimits.maxAttachments) - known
            if missing > 0 { attachments.append(contentsOf: repeatElement(InputItem(type: type), count: missing)) }
        }
        let mentions = restorable?.mentions ?? []
        let display = (text.isEmpty ? [] : [InputItem(type: InputItemTypeValue.text, text: text, mentions: mentions)]) + attachments
            + CatalogSelection.inputs((restorable?.separate ?? []) + mentions.compactMap(CatalogSelection.init))
        let record = try runtime.submit(
            .promote(index: entry.index, entryId: entry.id),
            to: MutationTarget(thread),
            input: [],
            display: display,
            composerText: restorable?.text,
            composerMentions: restorable?.mentions,
            barrier: barrier
        )
        promotedSenders[record.clientMutationId] = row.actor
        return record
    }

    /// Takes a queued message out of the queue, or drops this phone's own
    /// message that has not gone out or whose delivery is unknown.
    public func remove(_ row: PendingRow) async throws {
        guard actions(for: row).contains(.remove) else { throw WaitingMessageError.unavailable }
        switch row.origin {
        case .pending(let clientMutationId):
            let removed = try takeBack(clientMutationId) {
                try runtime.withdraw(clientMutationId, on: ref)
                    || runtime.discardUndelivered(clientMutationId, on: ref)
            }
            guard removed else { throw WaitingMessageError.unavailable }
        case .queue:
            guard let thread = source.thread, let entry = liveEntry(of: row, in: thread) else {
                throw WaitingMessageError.unavailable
            }
            do {
                try await runtime.cancelQueued(index: entry.index, entryId: entry.id, on: MutationTarget(thread))
            } catch {
                throw WaitingMessageError.notRemoved
            }
        }
    }

    /// Brings a queued message's text back into the draft, after one blank
    /// line, and takes the message out of the queue. The text is in the
    /// draft before the message leaves, so a removal that fails never loses
    /// it; it then throws `movedButStillQueued`.
    public func edit(_ row: PendingRow) async throws {
        guard actions(for: row).contains(.edit) else { throw WaitingMessageError.unavailable }
        if case .pending(let clientMutationId) = row.origin {
            guard var record = runtime.store.waitingInput(clientMutationId, targetRef: ref) else {
                throw WaitingMessageError.unavailable
            }
            record.deliveryUncertain = record.attempted || record.state != .submitting
            try restore(record)
            do {
                try takeBack(clientMutationId) { try runtime.withdraw(clientMutationId, on: ref) }
            } catch {
                throw WaitingMessageError.movedButStillQueued
            }
            return
        }
        guard let thread = source.thread,
            let entry = liveEntry(of: row, in: thread),
            let editable = editableDraft(at: entry.index, in: thread)
        else { throw WaitingMessageError.unavailable }
        try save { draft in
            draft.append(editable.text, mentions: editable.mentions, separate: editable.separate)
        }
        do {
            try await runtime.cancelQueued(index: entry.index, entryId: entry.id, on: MutationTarget(thread))
        } catch {
            throw WaitingMessageError.movedButStillQueued
        }
    }

    /// Whether "Send now" can release a message a Stop held. A held steer
    /// that drained the queue sends only the queue it saw: once that has
    /// changed the hub would refuse it.
    public func canSendHeld(_ record: MutationRecord) -> Bool {
        guard record.state == .canceled else { return false }
        if case .drain(let params) = record.payload {
            return params.expectedQueueRevision == source.thread?.queue?.revision
        }
        return true
    }

    /// "Send now" on a message a Stop held before it left the phone. False
    /// when the message is no longer held, or another Stop landed first.
    @discardableResult
    public func sendHeld(_ clientMutationId: String) throws -> Bool {
        try runtime.releaseCanceled(clientMutationId, on: ref, barrier: runtime.stopBarrier(for: ref))
    }

    /// Drops a message a Stop held before it left the phone.
    @discardableResult
    public func discardHeld(_ clientMutationId: String) throws -> Bool {
        try takeBack(clientMutationId) { try runtime.discardUndelivered(clientMutationId, on: ref) }
    }

    /// Drops this phone's own message with `drop`, and says so when it
    /// provably never left the phone.
    @discardableResult
    private func takeBack(_ clientMutationId: String, _ drop: () throws -> Bool) throws -> Bool {
        let neverLeft = runtime.store.outbox(for: ref).contains {
            $0.clientMutationId == clientMutationId && !$0.attempted && $0.state != .blockedUnknown
        }
        guard try drop() else { return false }
        if neverLeft { onTakenBack?(clientMutationId) }
        return true
    }

    /// "Send now" on a Clear that got no answer. False when it is no longer
    /// waiting for the person.
    @discardableResult
    public func sendUnansweredClear(_ clientMutationId: String) throws -> Bool {
        try runtime.releaseUnansweredClear(clientMutationId, on: ref)
    }

    /// Drops a message the hub refused.
    public func discardRefused(_ clientMutationId: String) throws {
        try runtime.store.discardRecovery(clientMutationId, targetRef: ref)
    }
}

/// What a message waiting to reach the agent can be asked to do.
public enum WaitingMessageAction: Hashable, Sendable {
    /// Steer it into the work underway now; for the queue of a session at rest,
    /// send it now.
    case steerNow
    /// Bring its text back into the draft and take it out of the queue.
    case edit
    /// Take it out of the queue, or drop it from this phone.
    case remove
}

/// Why a waiting message's action did not complete.
public enum WaitingMessageError: Error, Hashable, Sendable {
    /// The action is not on offer now, or the message is no longer where
    /// the row showed it.
    case unavailable
    /// The hub did not confirm that the message left the queue.
    case notRemoved
    /// The text is in the draft, and the hub did not confirm that the
    /// message left the queue: it may still be queued as well.
    case movedButStillQueued
}
