import Foundation

/// One replacement in a file: the text that was there and the text put in
/// its place.
public struct DiffEdit: Sendable, Equatable {
    public var old: String
    public var new: String

    public init(old: String, new: String) {
        self.old = old
        self.new = new
    }
}

/// Physical diff rows. A final LF ends a row, and an empty fragment has no rows.
package func splitDiffLines(_ text: String) -> [String] {
    var lines = text.components(separatedBy: "\n")
    if lines.last == "" { lines.removeLast() }
    return lines.map { $0.hasSuffix("\r") ? String($0.dropLast()) : $0 }
}

extension UnifiedDiff {
    /// A diff made from replacements in one file, for an edit that came
    /// without one. Each edit's old lines are removed and its new lines
    /// added. No line numbers are known. With more than one edit, each
    /// starts a hunk.
    public init(path: String, edits: [DiffEdit]) {
        var lines: [DiffLine] = []
        if !edits.isEmpty {
            lines.append(DiffLine(kind: .fileHeader, text: "--- \(path)"))
            lines.append(DiffLine(kind: .fileHeader, text: "+++ \(path)"))
        }
        for (index, edit) in edits.enumerated() {
            if edits.count > 1 { lines.append(DiffLine(kind: .hunkHeader, text: "@@ edit \(index + 1) @@")) }
            lines += Self.editSide(edit.old, kind: .removed, other: edit.new)
            lines += Self.editSide(edit.new, kind: .added, other: edit.old)
        }
        self.init(lines: lines)
    }

    private static func editSide(_ text: String, kind: DiffLine.Kind, other: String) -> [DiffLine] {
        var lines = splitDiffLines(text).map { DiffLine(kind: kind, text: $0) }
        let lf = UInt8(ascii: "\n")
        if !text.isEmpty, text.utf8.last != lf, other.utf8.last == lf {
            lines.append(DiffLine(kind: .noNewlineMarker, text: "\\ No newline at end of edit text"))
        }
        return lines
    }

    /// The diff as the files it changes.
    public var files: [DiffFile] {
        var files: [DiffFile] = []
        var header = DiffFile.Header()
        // Whether the file being read has been added to `files`.
        var isOpen = false

        func open() {
            if !isOpen { files.append(DiffFile(header)) }
            isOpen = true
        }
        func append(_ kind: DiffFile.Row.Kind, _ line: DiffLine, text: String? = nil) {
            open()
            files[files.count - 1].rows.append(
                DiffFile.Row(kind: kind, text: text ?? line.text, oldNumber: line.oldNumber, newNumber: line.newNumber)
            )
        }

        for line in lines {
            switch line.kind {
            case .fileHeader:
                // A header line after content, or one that starts a file's
                // headers over, begins the next file.
                if isOpen || header.startsOver(with: line.text) {
                    if !isOpen, !header.isEmpty { files.append(DiffFile(header)) }
                    header = DiffFile.Header()
                    isOpen = false
                }
                header.read(line.text)
            case .hunkHeader: append(.hunk, line, text: DiffFile.hunkContext(of: line.text))
            case .context: append(.context, line)
            case .added: append(.added, line)
            case .removed: append(.removed, line)
            case .noNewlineMarker: append(.note, line)
            }
        }
        // Headers with nothing under them still name a file: a deletion, a rename.
        if !isOpen, !header.isEmpty { files.append(DiffFile(header)) }
        return files
    }
}

/// Where a passage of a diff's source is among the rows its files show.
public struct DiffPassage: Sendable, Equatable {
    /// The index in `UnifiedDiff.files`.
    public var file: Int
    /// The index in that file's rows.
    public var row: Int
    /// In UTF-16 units of the row's text.
    public var text: Range<Int>

    public init(file: Int, row: Int, text: Range<Int>) {
        self.file = file
        self.row = row
        self.text = text
    }
}

extension UnifiedDiff {
    /// `passage`, in UTF-16 units of the `source` this diff was parsed from,
    /// among the rows of `files`. Nil unless all of it is in the text of one
    /// row: a file's header, a marker, a hunk's range and a passage of more
    /// than one line are in none.
    public func passage(_ passage: Range<Int>, in source: String) -> DiffPassage? {
        // `lines` has one line for each of the source's.
        for (index, line) in source.splitLines().prefix(lines.count).enumerated() {
            guard passage.upperBound <= line.endIndex.utf16Offset(in: source) else { continue }
            guard lines[index].kind != .fileHeader else { return nil }
            // Every line but a header is one row, in order, across the files.
            var row = lines[..<index].count { $0.kind != .fileHeader }
            for (file, shown) in files.enumerated() {
                guard row < shown.rows.count else {
                    row -= shown.rows.count
                    continue
                }
                // A row's text is what its line ends on.
                guard let found = line.range(of: shown.rows[row].text, options: [.literal, .backwards]) else {
                    return nil
                }
                let start = found.lowerBound.utf16Offset(in: source)
                let end = found.upperBound.utf16Offset(in: source)
                guard passage.lowerBound >= start, passage.upperBound <= end else { return nil }
                return DiffPassage(
                    file: file, row: row, text: passage.lowerBound - start..<passage.upperBound - start)
            }
            return nil
        }
        return nil
    }
}

/// One file's part of a diff, as a diff view shows it: the file's path and
/// what happened to it in place of its header lines, then its lines.
public struct DiffFile: Sendable, Equatable {
    public enum Change: Sendable, Equatable {
        case modified
        case added
        case deleted
        case renamed(from: String)
    }

    public struct Row: Sendable, Equatable {
        public enum Kind: Sendable, Equatable {
            /// The start of a hunk. Its text is the context the hunk header
            /// names (usually the enclosing function), or empty.
            case hunk
            case context
            case added
            case removed
            /// A remark about the diff that belongs to neither file.
            case note
        }

        public var kind: Kind
        public var text: String
        public var oldNumber: Int?
        public var newNumber: Int?

        public init(kind: Kind, text: String, oldNumber: Int? = nil, newNumber: Int? = nil) {
            self.kind = kind
            self.text = text
            self.oldNumber = oldNumber
            self.newNumber = newNumber
        }
    }

    /// The file's path after the change, or before it for a deleted file.
    /// Nil when the diff does not say.
    public var path: String?

    /// Whether `subject`, a line the page shows above this file, already
    /// names its path. A renamed file's path is where it went, so a subject
    /// that is where it started does not.
    public func isNamed(by subject: String?) -> Bool {
        subject != nil && subject == path
    }
    public var change: Change
    public var rows: [Row]

    public init(path: String?, change: Change = .modified, rows: [Row] = []) {
        self.path = path
        self.change = change
        self.rows = rows
    }

    public var additions: Int { rows.count { $0.kind == .added } }
    public var deletions: Int { rows.count { $0.kind == .removed } }

    /// The largest line number any row shows, which sizes the number gutter.
    public var largestLineNumber: Int? {
        rows.lazy.flatMap { [$0.oldNumber, $0.newNumber] }.compactMap { $0 }.max()
    }

    /// The text after a hunk header's second `@@`.
    fileprivate static func hunkContext(of header: String) -> String {
        guard let close = header.dropFirst(2).range(of: "@@") else { return "" }
        return header[close.upperBound...].trimmingCharacters(in: .whitespaces)
    }

    fileprivate init(_ header: Header) {
        self.init(path: header.path, change: header.change)
    }

    /// What a file's header lines say about it.
    fileprivate struct Header {
        private var isGit = false
        private var oldPath: String?
        private var newPath: String?
        private var renamedFrom: String?
        private var isNew = false
        private var isDeleted = false
        /// Whether the `+++` line that ends a file's headers has been read.
        private var isComplete = false
        private(set) var isEmpty = true

        /// Whether `line` can only be the first header line of a file.
        func startsOver(with line: String) -> Bool {
            guard !isEmpty else { return false }
            return line.hasPrefix("diff ") || Self.patchFile(in: line) != nil || (line.hasPrefix("--- ") && isComplete)
        }

        mutating func read(_ line: String) {
            // The envelope of a patch names no file.
            if line.hasPrefix("*** Begin Patch") || line.hasPrefix("*** End Patch") { return }
            isEmpty = false
            if let (verb, path) = Self.patchFile(in: line) {
                newPath = path
                isNew = verb == "Add"
                isDeleted = verb == "Delete"
            } else if line.hasPrefix("*** Move to: ") {
                renamedFrom = newPath
                newPath = Self.patchPath(line.dropFirst("*** Move to: ".count))
            } else if line.hasPrefix("diff --git ") {
                isGit = true
            } else if line.hasPrefix("--- ") {
                oldPath = Self.path(in: line, isGit: isGit)
                if oldPath == nil { isNew = true }
            } else if line.hasPrefix("+++ ") {
                isComplete = true
                newPath = Self.path(in: line, isGit: isGit)
                if newPath == nil { isDeleted = true }
            } else if line.hasPrefix("rename from ") {
                renamedFrom = String(line.dropFirst("rename from ".count))
            } else if line.hasPrefix("rename to ") {
                newPath = String(line.dropFirst("rename to ".count))
            } else if line.hasPrefix("new file mode") {
                isNew = true
            } else if line.hasPrefix("deleted file mode") {
                isDeleted = true
            }
        }

        var path: String? { newPath ?? oldPath }

        var change: Change {
            if isDeleted { return .deleted }
            if isNew { return .added }
            if let renamedFrom, renamedFrom != path { return .renamed(from: renamedFrom) }
            return .modified
        }

        /// The path named by a `---` or `+++` line, or nil for `/dev/null`.
        /// Git prefixes the two sides `a/` and `b/`; a timestamp may follow a tab.
        private static func path(in line: String, isGit: Bool) -> String? {
            var path = line.dropFirst(4)
            if let tab = path.firstIndex(of: "\t") { path = path[..<tab] }
            if path == "/dev/null" { return nil }
            if isGit, path.hasPrefix("a/") || path.hasPrefix("b/") { path = path.dropFirst(2) }
            return String(path)
        }

        /// The verb and path of a line that names a file in the patch
        /// format: `*** Update File: path`, and the same for Add and Delete.
        private static func patchFile(in line: String) -> (verb: Substring, path: String)? {
            guard line.hasPrefix("*** ") else { return nil }
            let rest = line.dropFirst(4)
            for verb in ["Update", "Add", "Delete"] where rest.hasPrefix("\(verb) File: ") {
                return (rest.prefix(verb.count), patchPath(rest.dropFirst("\(verb) File: ".count)))
            }
            return nil
        }

        /// The path a header line of the patch format names after its verb.
        /// As `apply_patch` reads it, the whitespace around it is not part
        /// of it.
        private static func patchPath(_ rest: Substring) -> String {
            rest.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }
}
