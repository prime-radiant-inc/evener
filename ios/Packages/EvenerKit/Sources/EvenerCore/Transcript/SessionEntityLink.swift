import Foundation

/// Authored entity links and bare identifiers use the same grammar as the
/// hub transcript (appwire-client/typescript/entityLinks.ts and entityIds.ts).
public enum SessionEntityLink: Hashable, Sendable {
    case job(id: String, owner: String)
    case task(Int)
    case agent(String)
    case session(String)
    case watch(String)

    public init?(_ href: String) {
        guard !href.isEmpty, href.rangeOfCharacter(from: .whitespacesAndNewlines.union(.controlCharacters)) == nil else { return nil }
        if let colon = href.firstIndex(of: ":") {
            let value = String(href[href.index(after: colon)...])
            switch href[..<colon].lowercased() {
            case "session" where isValidTranscriptRef(value): self = .session(value)
            case "task":
                guard value.first != "0", value.utf8.allSatisfy({ (48...57).contains($0) }),
                      let number = Int(value), (1...maxWireCount).contains(number) else { return nil }
                self = .task(number)
            case "job":
                guard case let .job(id, owner) = Self(rawID: value) else { return nil }
                self = .job(id: id, owner: owner)
            case "agent":
                guard case .agent = Self(rawID: value) else { return nil }
                self = .agent(value)
            default: return nil
            }
        } else {
            self.init(rawID: href)
        }
    }

    private init?(rawID: String) {
        let parts = rawID.split(separator: "_", omittingEmptySubsequences: false)
        guard parts.count >= 2, Self.isUUIDv7(parts[1]) else { return nil }
        switch parts[0] {
        case "job" where parts.count == 3 && parts[2].utf8.count == 12 && parts[2].utf8.allSatisfy({ Self.digit($0) != nil }):
            self = .job(id: rawID, owner: String(parts[1]))
        case "dlg" where parts.count == 2: self = .agent(rawID)
        case "watch" where parts.count == 2: self = .watch(rawID)
        default: return nil
        }
    }

    private static func digit(_ byte: UInt8) -> UInt128? {
        switch byte {
        case 48...57: UInt128(byte - 48)
        case 65...90: UInt128(byte - 65 + 10)
        case 97...122: UInt128(byte - 97 + 36)
        default: nil
        }
    }

    private static func isUUIDv7(_ payload: Substring) -> Bool {
        guard payload.utf8.count == 22 else { return false }
        var value: UInt128 = 0
        for byte in payload.utf8 {
            guard let digit = digit(byte), value <= (UInt128.max - digit) / 62 else { return false }
            value = value * 62 + digit
        }
        return (value >> 76) & 15 == 7 && (value >> 62) & 3 == 2
    }

    /// About a line and a half of a reply on a phone.
    private static let titleLimit = 60

    /// Links each bare id. The link reads as the entity's title from `titles`
    /// (keyed by id), or as a short handle when the id has no usable title.
    /// `untitled` runs once for each job or agent id whose title is not in `titles`.
    public static func linkingBareIDs(
        in source: AttributedString, titles: [String: String] = [:], untitled: () -> Void = {}
    ) -> AttributedString {
        var edits: [(offset: Int, length: Int, id: String)] = []
        // Stretches that differ only in how they are drawn, such as a Find
        // mark over part of an id, read as one.
        for (link, intent, range) in source.runs[\.link, \.inlinePresentationIntent]
        where link == nil && intent?.contains(.code) != true {
            let text = String(source[range].characters)
            guard text.contains("job_") || text.contains("dlg_") || text.contains("watch_") else { continue }
            let runOffset = source.characters.distance(from: source.startIndex, to: range.lowerBound)
            for token in text.matches(of: /[A-Za-z0-9_]+/) {
                let word = String(token.output)
                guard Self(rawID: word) != nil else { continue }
                edits.append((runOffset + text.distance(from: text.startIndex, to: token.range.lowerBound), word.count, word))
            }
        }
        // Later edits first, so an earlier edit's offset is still where it was.
        var linked = source
        for edit in edits.reversed() {
            let lower = linked.characters.index(linked.startIndex, offsetBy: edit.offset)
            let upper = linked.characters.index(lower, offsetBy: edit.length)
            if !edit.id.hasPrefix("watch_"), readableTitle(titles[edit.id], id: edit.id) == nil { untitled() }
            var label = readableLabel(for: edit.id, title: titles[edit.id],
                                      spelled: AttributedString(linked[lower..<upper]))
            label.link = URL(string: edit.id)
            linked.replaceSubrange(lower..<upper, with: label)
        }
        return linked
    }

    /// The title when there is one, else the kind and the id's tail, as the web shows it.
    private static func readableTitle(_ title: String?, id: String) -> String? {
        guard let title = title?.trimmingCharacters(in: .whitespacesAndNewlines), !title.isEmpty, title != id else { return nil }
        return title
    }

    /// `spelled` is the id as the text holds it. A title takes its first
    /// stretch's attributes. A short handle keeps the letters of the id it
    /// shows as they are, marks included, and the words it adds take only the
    /// text's style.
    private static func readableLabel(for id: String, title: String?, spelled: AttributedString) -> AttributedString {
        let first = spelled.runs.first
        if let title = readableTitle(title, id: id) {
            return AttributedString(clip(firstLine(title), titleLimit), attributes: first?.attributes ?? AttributeContainer())
        }
        var added = AttributeContainer()
        added.inlinePresentationIntent = first?.inlinePresentationIntent
        let kind = id.prefix { $0 != "_" }
        let tailLength = kind == "job" ? (id.split(separator: "_").last?.count ?? 0) : min(8, id.count)
        let kindEnd = spelled.characters.index(spelled.startIndex, offsetBy: kind.count)
        let tailStart = spelled.characters.index(spelled.endIndex, offsetBy: -tailLength)
        var label = kind == "dlg"
            ? AttributedString("agent", attributes: added) : AttributedString(spelled[spelled.startIndex..<kindEnd])
        label.append(AttributedString(" ", attributes: added))
        label.append(AttributedString(spelled[tailStart..<spelled.endIndex]))
        return label
    }
}

extension AppRouter {
    public func open(_ agent: InlineAgent, from scope: SessionScope) async {
        switch agent.target {
        case .transcript(let ref): push(.delegate(ref: ref))
        case .delegateID(let id): await open(.agent(id), from: scope)
        case .session(let ref): await open(.session(ref), from: scope)
        }
    }

    public func open(_ link: SessionEntityLink, from scope: SessionScope, fromBoard: Bool = false) async {
        guard !Task.isCancelled else { return }
        let boardSource = fromBoard ? scope.ref : nil
        switch link {
        case let .job(id, owner):
            guard let colon = scope.ref.firstIndex(of: ":") else { return }
            push(.jobLog(ownerRef: "\(scope.ref[..<colon]):\(owner)", jobId: id), fromBoard: boardSource)
        case .task(let id):
            present(.overview(ref: scope.ref, section: .tasks))
            inspectorPath.replaceSubrange((inspectorPath.count - 1)..., with: [
                .overview(ref: scope.ref, section: .tasks, taskID: id),
                .task(ref: scope.ref, id: id),
            ])
        case .agent(let id):
            let selection = selectedSession
            let sourcePath = path
            let sourceSheet = sheet
            let sourceInspector = inspectorPath
            let sessionID = scope.thread.model?.imageSessionId
            let child = await scope.linkedAgent(id: id)
            guard !Task.isCancelled, selection == selectedSession, path == sourcePath,
                  sheet == sourceSheet, inspectorPath == sourceInspector,
                  sessionID == nil || sessionID == scope.thread.model?.imageSessionId else { return }
            if let child {
                push(.delegate(ref: child), fromBoard: boardSource)
            } else {
                present(.overview(ref: scope.ref, section: .agents))
                unresolvedAgentID = id
            }
        case .watch(let id):
            openWatch(id, receiverRef: scope.ref)
        case .session(let ref):
            if ref == scope.ref, fromBoard {
                open(ref)
                path = []
            } else if visibleConversation != ref || fromBoard {
                push(.session(ref: ref), fromBoard: boardSource)
            }
        }
    }

    public func openWatch(
        _ id: String, receiverRef: String, recorded: WatchToolResult? = nil, watchedJob: String? = nil,
        note: String? = nil
    ) {
        present(.overview(ref: receiverRef, section: .watches))
        inspectorPath.append(.watch(ref: receiverRef, id: id, recorded: recorded, watchedJob: watchedJob, note: note))
    }
}
