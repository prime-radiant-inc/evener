import AppWireTypes
import EvenerMarkdown
import Foundation

// Ported from appwire-client/typescript/editDiff.ts. edit_file's diff is
// synthesized from its edit operations, since the wire carries none: a flat
// diff for one edit, "@@ edit N @@" hunks for a batch. apply_patch carries its
// own patch text. write_file has no prior content anywhere, so no diff.

/// One replacement an edit_file call asked for.
public struct EditOperation: Hashable, Sendable {
    public var oldString: String
    public var newString: String
    /// Whether the tool replaces every match, so the arguments do not say
    /// how many places it changed.
    public var replaceAll: Bool

    public init(oldString: String, newString: String, replaceAll: Bool = false) {
        self.oldString = oldString
        self.newString = newString
        self.replaceAll = replaceAll
    }
}

/// The edit operations in an edit_file (or memory_edit) call's arguments:
/// the canonical edits[], or the historical top-level old_string/new_string.
/// Nil when the arguments carry neither, or a malformed edits list.
func editOperations(_ args: [String: JSONValue]) -> [EditOperation]? {
    if let edits = args["edits"] {
        guard let list = edits.arrayElements, !list.isEmpty else { return nil }
        var operations: [EditOperation] = []
        for entry in list {
            guard let fields = entry.objectMembers,
                let oldString = fields.string("old_string"),
                let newString = fields.string("new_string"),
                let replaceAll = replacesEveryMatch(fields)
            else { return nil }
            operations.append(EditOperation(oldString: oldString, newString: newString, replaceAll: replaceAll))
        }
        return operations
    }
    let old = args.string("old_string")
    let new = args.string("new_string")
    if old == nil && new == nil { return nil }
    return [EditOperation(oldString: old ?? "", newString: new ?? "", replaceAll: replacesEveryMatch(args) == true)]
}

/// Whether one edit replaces every match, read as the daemon's argument
/// repair reads it before running the call: a Boolean, or a "true"/"false"
/// string in any case and padding, under replace_all or else its replaceAll
/// alias. False when neither key is present; nil when the value is anything
/// else, which the daemon refuses.
private func replacesEveryMatch(_ fields: [String: JSONValue]) -> Bool? {
    guard let value = fields["replace_all"] ?? fields["replaceAll"] else { return false }
    if let flag = value.boolValue { return flag }
    switch value.stringValue?.trimmed.lowercased() {
    case "true": return true
    case "false": return false
    default: return nil
    }
}

/// Recorded replacements identify their own sides, even when the text looks like a patch header.
func editDiff(path: String, edits: [EditOperation]) -> UnifiedDiff {
    UnifiedDiff(path: path, edits: edits.map { DiffEdit(old: $0.oldString, new: $0.newString) })
}

/// Lines a diff adds and removes.
public struct DiffStats: Hashable, Sendable {
    public var added: Int
    public var removed: Int

    public init(added: Int, removed: Int) {
        self.added = added
        self.removed = removed
    }

    init(_ diff: UnifiedDiff) {
        added = diff.lines.count { $0.kind == .added }
        removed = diff.lines.count { $0.kind == .removed }
    }
}

/// Counts added and removed lines with the reference client's header rule
/// (editDiff.ts classifyDiffLineKinds): header mode holds from the start
/// until a "---"/"+++" pair or an "@@" line, so a flat synthesized diff's
/// own file headers never count as a change.
func diffStats(_ text: String) -> DiffStats {
    var added = 0
    var removed = 0
    var inHeader = true
    var sawMinusHeader = false
    for line in splitDiffLines(text) {
        if line.hasPrefix("diff --git") || line.hasPrefix("index ") {
            inHeader = true
            sawMinusHeader = false
        } else if line.hasPrefix("@@") {
            inHeader = false
            sawMinusHeader = false
        } else if inHeader && (line.hasPrefix("--- ") || line == "---") {
            sawMinusHeader = true
        } else if inHeader && (line.hasPrefix("+++ ") || line == "+++") {
            if sawMinusHeader {
                inHeader = false
                sawMinusHeader = false
            }
        } else if line.hasPrefix("+") {
            added += 1
        } else if line.hasPrefix("-") {
            removed += 1
        }
    }
    return DiffStats(added: added, removed: removed)
}

/// The lines a patch adds and removes, when the patch says. Nil when it
/// deletes a file without recording that file's lines, so how many lines it
/// removed is unknown.
func knownPatchStats(_ patch: String) -> DiffStats? {
    let deletesUnrecordedLines = UnifiedDiff(parsing: patch).files.contains { file in
        file.change == .deleted && !file.rows.contains { $0.kind == .removed }
    }
    return deletesUnrecordedLines ? nil : diffStats(patch)
}

/// The files a v4a patch touches, in order, each once, from its
/// "*** Add/Update/Delete File:" headers. As `apply_patch` reads them, the
/// whitespace around a path is not part of it.
func patchFiles(_ patch: String) -> [String] {
    var seen = Set<String>()
    var files: [String] = []
    for line in patch.components(separatedBy: "\n") {
        for prefix in ["*** Add File: ", "*** Update File: ", "*** Delete File: "] where line.hasPrefix(prefix) {
            let file = line.dropFirst(prefix.count).trimmingCharacters(in: .whitespacesAndNewlines)
            if !file.isEmpty, seen.insert(file).inserted { files.append(file) }
        }
    }
    return files
}
