import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/model.ts (ItemModel, TurnModel) and
// transcriptItems.ts (wireItemToModel, wireToTurnModel, normalizeAuthorship,
// epochMsToISO).
//
// The Go wire omits every empty string, false, zero and empty list
// (`omitempty`), so the reference client's "absent" is the generated Swift
// type's zero value. Here both read as nil: a field is non-nil only when the
// wire carried a value. The exceptions are the fields Go sends as pointers or
// `omitzero` (exit code, timestamps, output images), where nil and zero stay
// distinct.

/// One image on an item. `src` is where the bytes come from (see
/// `ItemImage.inputSource` and `ItemImage.outputSource`); the wire's own
/// name, path and source ride along unresolved so a view can caption it.
public struct ItemImage: Codable, Hashable, Sendable {
    public var src: String
    public var name: String?
    public var path: String?
    /// Only a tool's output image has one.
    public var source: String?

    public init(src: String, name: String? = nil, path: String? = nil, source: String? = nil) {
        self.src = src
        self.name = name
        self.path = path
        self.source = source
    }
}

/// The detail behind a warning item, filled by the reducer's warning fold.
public struct ItemWarning: Codable, Hashable, Sendable {
    public var source: String?
    public var title: String?
    public var hint: String?
    public var code: String?

    public init(source: String? = nil, title: String? = nil, hint: String? = nil, code: String? = nil) {
        self.source = source
        self.title = title
        self.hint = hint
        self.code = code
    }
}

/// One transcript item as the thread reducer holds it and the projector reads
/// it.
public struct ItemModel: Codable, Hashable, Sendable {
    public var id: String
    public var turnId: String
    /// The wire ThreadItem.type verbatim.
    public var type: String
    /// The settled text.
    public var text: String
    /// Whether the wire item carried text. An item that omitted it never wins
    /// a merge's text choice against one that carried some, and never blocks
    /// one: a later merge adopts the other side's text.
    public var textProvided: Bool
    /// In-flight stream chunks, joined when the item settles.
    public var pendingText: [String]?

    /// Stable identity across reads and live projections; display ids can
    /// differ for the same recorded item.
    public var transcriptKey: String?
    public var position: ThreadItemPosition?
    /// The item's 1-based position in the parent transcript's entry list. Nil
    /// means no recorded position, never entry 0.
    public var transcriptEntryIndex: Int?
    public var clientMutationId: String?
    /// The conversation inputs a recorded user item speaks for; a promotion or
    /// drain inherits the consumed queue entry's ids.
    public var conversationInputIds: [String]?
    /// The question executions (by turn id) this accepted input answered.
    public var answerToTurnIds: [String]?
    /// The ask_user calls this input's admission captured.
    public var resolvedAskCalls: [PendingAskCall]?
    /// How many captured questions admission could not name.
    public var resolvedAskLegacyCount: Int?
    public var actor: SessionActor?
    public var authorship: TranscriptAuthorship?

    public var toolName: String?
    public var callId: String?
    public var argumentsJSON: String?
    /// The tool call's stated intent (wire ThreadItem.description).
    public var description: String?
    /// What a system item is (wire ThreadItem.eventKind).
    public var eventKind: ThreadItemEventKind?
    /// What a daemon-injected steer is (wire ThreadItem.steeringKind).
    public var steeringKind: String?
    /// Structured detail behind a system item's text.
    public var raw: JSONValue?
    public var output: String?
    /// A failed or denied tool call's error. Its presence, not `status`, marks
    /// the failure: the wire says "completed" either way.
    public var error: String?
    /// The error came from rejecting the call before it ran.
    public var prevalOnly: Bool?
    /// A shell call's or hook's exit status; 0 is a real clean exit.
    public var exitCode: Int?
    public var images: [ItemImage]?
    /// Nil when the wire sent none; an empty list removes held output images.
    public var outputImages: [ItemImage]?
    public var files: [AttachedFile]?
    public var status: String?
    /// "user" for a person's steer; nil for the daemon's own.
    public var source: String?
    /// Reasoning text as chunk lists, one per summary index.
    public var reasoningSummaries: [[String]]?
    public var startedAt: Date?
    public var completedAt: Date?
    /// When this client saw the item start and finish streaming. Not wire
    /// facts; only a reducer that watched the item live sets them.
    public var observedStartedAt: Date?
    public var observedCompletedAt: Date?
    public var warning: ItemWarning?

    /// The highest contributing entry ordinal + 1; merges keep the higher.
    /// Nil on overlay items.
    public var version: UInt?
    /// The outline may carry a preview. Only a full row at this version satisfies a body read.
    public var bodyOmitted: Bool?
    public var outlineMeta: ThreadItemOutlineMeta?
    /// The round an assistant-projected item came from.
    public var roundId: String?
    /// On a tool item, the entry ordinal + 1 of the results that completed it.
    public var completedAtEntry: UInt?
    /// Set on display items the overlay contributes: the OverlayItem.key.
    public var overlayKey: String?
    /// A live row every read re-delivers while it stays ephemeral.
    public var ephemeralFlush: Bool?

    public init(id: String, turnId: String, type: String, text: String = "", textProvided: Bool = true) {
        self.id = id
        self.turnId = turnId
        self.type = type
        self.text = text
        self.textProvided = textProvided
    }
}

/// One turn as the thread reducer holds it.
public struct TurnModel: Codable, Hashable, Sendable {
    public var id: String
    public var status: String
    public var items: [ItemModel]
    public var startedAt: Date?
    public var completedAt: Date?
    public var durationMs: Int?
    public var usage: EvenerUsage?
    public var cost: String?
    public var error: TurnError?
    /// The highest contributing entry ordinal + 1. Nil on a placeholder turn
    /// the overlay opened before history held it.
    public var version: UInt?

    public init(id: String, status: String, items: [ItemModel] = []) {
        self.id = id
        self.status = status
        self.items = items
    }
}

/// The synthetic turn for content before the session's first real turn
/// (appwire.SystemPreludeTurnID). It always sits at the front.
public let systemPreludeTurnID = "turn_system"

extension ItemModel {
    /// The model of a wire item. `imageSessionRoute` is the escaped session
    /// route sha-addressed images are served under
    /// (`ItemImage.sessionRoute(forSessionId:)`); nil when unknown.
    public init(wire item: ThreadItem, imageSessionRoute: String? = nil) {
        self.init(id: item.id, turnId: item.turnId, type: item.type, text: item.text, textProvided: !item.text.isEmpty)
        toolName = item.toolName.nonEmpty
        callId = item.callId.nonEmpty
        argumentsJSON = item.argumentsJson.nonEmpty
        description = item.description.nonEmpty
        eventKind = item.eventKind.rawValue.isEmpty ? nil : item.eventKind
        // JSONValue is itself nil-literal convertible, so a bare `nil` here
        // would become `.some(.null)`.
        raw = item.raw.isNull ? Optional.none : Optional.some(item.raw)
        output = item.output.nonEmpty
        error = item.error.nonEmpty
        prevalOnly = item.prevalOnly ? true : nil
        exitCode = item.exitCode
        images = ItemImage.inputImages(item.images, imageSessionRoute: imageSessionRoute)
        outputImages = ItemImage.outputImages(item.outputImages)
        files = item.files.isEmpty ? nil : item.files
        status = item.status.nonEmpty
        source = item.source.nonEmpty
        steeringKind = item.steeringKind.nonEmpty
        startedAt = wireInstant(milliseconds: item.startedAt)
        completedAt = wireInstant(milliseconds: item.completedAt)
        authorship = normalizedAuthorship(item.authorship)
        transcriptKey = item.transcriptKey.nonEmpty
        position = item.position
        transcriptEntryIndex = item.transcriptEntryIndex == 0 ? nil : item.transcriptEntryIndex
        clientMutationId = item.clientMutationId.nonEmpty
        conversationInputIds = item.conversationInputIds.isEmpty ? nil : item.conversationInputIds
        if let observation = item.observation {
            answerToTurnIds = observation.answerToTurnIds.isEmpty ? nil : observation.answerToTurnIds
            resolvedAskCalls = observation.resolvedAskCalls.isEmpty ? nil : observation.resolvedAskCalls
            resolvedAskLegacyCount = observation.resolvedAskLegacyCount == 0 ? nil : observation.resolvedAskLegacyCount
        }
        actor = item.actor
        version = item.version == 0 ? nil : item.version
        bodyOmitted = item.bodyOmitted ? true : nil
        outlineMeta = item.outlineMeta
        roundId = item.roundId.nonEmpty
        completedAtEntry = item.completedAtEntry == 0 ? nil : item.completedAtEntry
        ephemeralFlush = item.ephemeralFlush ? true : nil
        // Recorded reasoning arrives as flat text; seeding it as one chunk
        // lets display-time joining treat it like streamed reasoning.
        if item.type == "reasoning", textProvided {
            reasoningSummaries = [[item.text]]
        }
    }
}

extension TurnModel {
    /// The model of a wire turn and its items.
    public init(wire turn: Turn, imageSessionRoute: String? = nil) {
        self.init(
            id: turn.id,
            status: turn.status,
            items: turn.items.map { ItemModel(wire: $0, imageSessionRoute: imageSessionRoute) }
        )
        startedAt = wireInstant(milliseconds: turn.startedAt)
        completedAt = wireInstant(milliseconds: turn.completedAt)
        durationMs = turn.durationMs
        usage = turn.usage
        cost = turn.cost.nonEmpty
        error = turn.error
        version = turn.version == 0 ? nil : turn.version
    }
}

/// A wire epoch-millisecond stamp as an instant. Go's zero value leaks
/// through as 0, so a stamp at or before the epoch means absent.
public func wireInstant(milliseconds: Int?) -> Date? {
    guard let milliseconds, milliseconds > 0 else { return nil }
    return Date(timeIntervalSince1970: Double(milliseconds) / 1000)
}

/// A wire epoch-second stamp as an instant (Thread.createdAt and updatedAt
/// are the wire's only second stamps). Zero or less means absent.
public func wireInstant(seconds: Int?) -> Date? {
    guard let seconds, seconds > 0 else { return nil }
    return Date(timeIntervalSince1970: Double(seconds))
}

/// Authorship the transcript can trust: a well-formed author, or the neutral
/// unknown author when any of its fields contradicts its kind. Ported from
/// normalizeAuthorship.
func normalizedAuthorship(_ value: TranscriptAuthorship?) -> TranscriptAuthorship? {
    guard let value else { return nil }
    let neutral = TranscriptAuthorship(author: TranscriptAuthor(kind: .unknown), inherited: value.inherited)
    let author = value.author
    let kind = author.kind
    if kind == .human || kind == .system || kind == .unknown {
        let identifying = [author.sessionRef, author.ownerRef, author.delegateId, author.delegateName]
        if identifying.contains(where: { !$0.isEmpty }) { return neutral }
        return TranscriptAuthorship(author: TranscriptAuthor(kind: kind), inherited: value.inherited)
    }
    guard kind == .agent, isValidTranscriptRef(author.sessionRef) else { return neutral }
    let hasOwner = !author.ownerRef.isEmpty
    let hasDelegate = !author.delegateId.isEmpty
    if hasOwner != hasDelegate { return neutral }
    if hasOwner, !isValidTranscriptRef(author.ownerRef) || !isDelegateID(author.delegateId) { return neutral }
    if !author.delegateName.isEmpty, !hasDelegate { return neutral }
    var name = author.delegateName
    if name.unicodeScalars.count > 200 {
        name = String(String.UnicodeScalarView(name.unicodeScalars.prefix(199))) + "…"
    }
    return TranscriptAuthorship(
        author: TranscriptAuthor(
            kind: kind,
            sessionRef: author.sessionRef,
            ownerRef: author.ownerRef,
            delegateId: author.delegateId,
            delegateName: name
        ),
        inherited: value.inherited
    )
}

/// The qualified `source:thread` ref grammar of appwire/refs.go.
func isValidTranscriptRef(_ value: String) -> Bool {
    guard let separator = value.firstIndex(of: ":") else { return false }
    let source = value[..<separator]
    let thread = value[value.index(after: separator)...]
    return !source.isEmpty && !thread.isEmpty && isRefPart(source) && isRefPart(thread) && !thread.contains("..")
}

/// `dlg_` followed by ref-part characters, with no "..".
func isDelegateID(_ value: String) -> Bool {
    guard value.hasPrefix("dlg_") else { return false }
    let rest = value.dropFirst(4)
    return !rest.isEmpty && isRefPart(rest) && !value.contains("..")
}

/// One or more of `[A-Za-z0-9._~-]`.
private func isRefPart(_ part: Substring) -> Bool {
    !part.isEmpty && part.unicodeScalars.allSatisfy { scalar in
        scalar.isASCII
            && (("a"..."z").contains(scalar) || ("A"..."Z").contains(scalar) || ("0"..."9").contains(scalar)
                || "._~-".unicodeScalars.contains(scalar))
    }
}

extension String {
    /// Nil for the empty string, which the Go wire uses for absent.
    var nonEmpty: String? { isEmpty ? nil : self }
}
