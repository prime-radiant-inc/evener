import AppWireTypes
import Foundation

/// The recorded effect or request, together with the arguments the typed fields cannot explain.
public struct HousekeepingEvidence: Equatable, Sendable {
    public enum Change: Equatable, Sendable {
        case note(String?)
        case addedURL(String, label: String?, id: String?)
        case removedURL(id: String)
        case compaction(note: String?, instructions: String?, reloadSkills: [String]?)
    }

    public let change: Change
    public let intent: String?
    public let additionalArguments: [String: JSONValue]
    public let rawArguments: String?
    public let output: String?

    init?(_ item: ItemModel, arguments: [String: JSONValue]) {
        var remaining = arguments
        let stated = remaining.string("intent")?.trimmed
        if stated != nil { remaining["intent"] = nil }
        intent = stated == item.description?.trimmed ? nil : stated?.nonEmpty
        var confirmation = item.output?.nonEmpty
        func takeString(_ key: String) -> String? {
            guard let value = remaining.string(key) else { return nil }
            remaining[key] = nil
            return value
        }
        func nonblank(_ value: String?) -> String? {
            guard let value, !value.trimmed.isEmpty else { return nil }
            return value
        }
        func diagnostic() -> String? {
            guard let text = confirmation, let separator = text.range(of: "\n\n") else { return nil }
            return String(text[separator.upperBound...]).trimmed.nonEmpty
        }
        switch item.toolName {
        case "notes_agent_set":
            let content = takeString("content")
            let legacyNote = takeString("note")
            let stored = item.raw?["agentNote"]?.stringValue
            guard item.error == nil, !hasItemFailure(item), let text = stored ?? content ?? legacyNote else { return nil }
            let note = nonblank(text)
            guard note != nil || stored != nil || item.status == "completed" || confirmation != nil else { return nil }
            change = .note(note)
            confirmation = diagnostic()
        case "urls_add":
            let requestedURL = takeString("url")
            let requestedLabel = takeString("label")
            guard !hasItemFailure(item) else { return nil }
            if let url = nonblank(item.raw?["url"]?.stringValue) {
                change = .addedURL(url, label: nonblank(item.raw?["label"]?.stringValue), id: nonblank(item.raw?["id"]?.stringValue))
            } else if let url = nonblank(requestedURL) {
                change = .addedURL(url, label: nonblank(requestedLabel), id: nil)
            } else { return nil }
            confirmation = diagnostic()
        case "urls_remove":
            let requested = takeString("id")
            guard !hasItemFailure(item), let id = nonblank(item.raw?["id"]?.stringValue) ?? nonblank(requested) else { return nil }
            change = .removedURL(id: id)
        case "compact_context":
            let note = takeString("note_to_self")?.nonEmpty
            let instructions = takeString("compaction_instructions")?.nonEmpty
            var skills: [String]?
            if let values = remaining["reload_skills"]?.arrayElements {
                let names = values.compactMap(\.stringValue)
                if names.count == values.count {
                    skills = names
                    remaining["reload_skills"] = nil
                }
            } else if remaining["reload_skills"] == .null {
                remaining["reload_skills"] = nil
            }
            change = .compaction(note: note, instructions: instructions, reloadSkills: skills)
        default: return nil
        }
        additionalArguments = remaining
        rawArguments = arguments.isEmpty ? nonblank(item.argumentsJSON) : nil
        output = confirmation
    }

    /// Markdown presentation is bounded. The stored value remains available to Find and Copy.
    public static func preview(_ text: String) -> String { clip(text, 8_000) }
}

/// Only the complete whiteboard format can be laid out as progress. Other notes stay Markdown.
public struct WhiteboardProgress: Sendable {
    public let summary: String
    public let now: String
    public let next: [String]

    public init?(_ note: String) {
        guard HousekeepingEvidence.preview(note) == note else { return nil }
        let lines = note.trimmingCharacters(in: .newlines)
            .split(maxSplits: 4, omittingEmptySubsequences: false, whereSeparator: \.isNewline)
        func value(_ line: Substring, after prefix: String) -> String? {
            guard line.hasPrefix(prefix) else { return nil }
            return String(line.dropFirst(prefix.count)).trimmed.nonEmpty
        }
        guard (3...4).contains(lines.count), let summary = String(lines[0]).trimmed.nonEmpty,
              let now = value(lines[1], after: "Now:") else { return nil }
        let steps = lines.dropFirst(2).compactMap { value($0, after: "Next:") }
        guard steps.count == lines.count - 2 else { return nil }
        self.summary = summary
        self.now = now
        next = steps
    }
}
