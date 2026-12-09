import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/editDiff.ts. edit_file's diff is
// synthesized from its edit operations, since the wire carries none: a flat
// diff for one edit, "@@ edit N @@" hunks for a batch. apply_patch carries its
// own patch text. write_file has no prior content anywhere, so no diff.

/// One replacement an edit_file call asked for.
public struct EditOperation: Hashable, Sendable {
    public var oldString: String
    public var newString: String

    public init(oldString: String, newString: String) {
        self.oldString = oldString
        self.newString = newString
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
                let newString = fields.string("new_string")
            else { return nil }
            if let replaceAll = fields["replace_all"], replaceAll.boolValue == nil { return nil }
            operations.append(EditOperation(oldString: oldString, newString: newString))
        }
        return operations
    }
    let old = args.string("old_string")
    let new = args.string("new_string")
    if old == nil && new == nil { return nil }
    return [EditOperation(oldString: old ?? "", newString: new ?? "")]
}

/// The synthesized unified diff text for edits to one file: every old line
/// prefixed "-", every new line "+", framed by "---"/"+++" headers, with an
/// "@@ edit N @@" header before each edit of a batch.
func editDiffText(path: String, edits: [EditOperation]) -> String {
    guard !edits.isEmpty else { return "" }
    var lines = ["--- \(path)", "+++ \(path)"]
    let batch = edits.count > 1
    for (index, edit) in edits.enumerated() {
        if batch { lines.append("@@ edit \(index + 1) @@") }
        lines += editSide(edit.oldString, prefix: "-", other: edit.newString)
        lines += editSide(edit.newString, prefix: "+", other: edit.oldString)
    }
    return lines.joined(separator: "\n")
}

private func editSide(_ text: String, prefix: String, other: String) -> [String] {
    var lines = splitDiffLines(text).map { prefix + $0 }
    let lf = UInt8(ascii: "\n")
    if !text.isEmpty, text.utf8.last != lf, other.utf8.last == lf {
        lines.append("\\ No newline at end of edit text")
    }
    return lines
}

/// Lines a diff adds and removes.
public struct DiffStats: Hashable, Sendable {
    public var added: Int
    public var removed: Int

    public init(added: Int, removed: Int) {
        self.added = added
        self.removed = removed
    }
}

private func splitDiffLines(_ text: String) -> [String] {
    var lines = text.components(separatedBy: "\n")
    if lines.last == "" { lines.removeLast() }
    return lines.map { $0.hasSuffix("\r") ? String($0.dropLast()) : $0 }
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

/// The files a v4a patch touches, in order, each once, from its
/// "*** Add/Update/Delete File:" headers.
func patchFiles(_ patch: String) -> [String] {
    var seen = Set<String>()
    var files: [String] = []
    for line in patch.components(separatedBy: "\n") {
        for prefix in ["*** Add File: ", "*** Update File: ", "*** Delete File: "] where line.hasPrefix(prefix) {
            let file = String(line.dropFirst(prefix.count))
            if !file.isEmpty, seen.insert(file).inserted { files.append(file) }
        }
    }
    return files
}
