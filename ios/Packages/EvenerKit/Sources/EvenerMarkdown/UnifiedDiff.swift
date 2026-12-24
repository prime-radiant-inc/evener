/// One line of unified diff text, classified.
public struct DiffLine: Sendable, Equatable {
    public enum Kind: Sendable, Equatable {
        case fileHeader
        case hunkHeader
        case context
        case added
        case removed
        /// Git's "\ No newline at end of file". It describes the diff and
        /// belongs to neither file.
        case noNewlineMarker
    }

    public var kind: Kind
    /// The line without its one-character `+`, `-`, or space marker for
    /// added, removed, and context lines; the whole line otherwise.
    public var text: String
    /// Line number in the old file, when a hunk header gave a range.
    public var oldNumber: Int?
    /// Line number in the new file, when a hunk header gave a range.
    public var newNumber: Int?

    public init(kind: Kind, text: String, oldNumber: Int? = nil, newNumber: Int? = nil) {
        self.kind = kind
        self.text = text
        self.oldNumber = oldNumber
        self.newNumber = newNumber
    }
}

/// Unified diff text (a ```` ```diff ```` block, a patch) read into
/// classified lines. It only classifies already-diffed text.
public struct UnifiedDiff: Sendable, Equatable {
    public var lines: [DiffLine]

    public init(parsing text: String) {
        lines = Self.classify(text)
    }

    public init(lines: [DiffLine]) {
        self.lines = lines
    }

    /// The diff as patch text again, for copying and sharing.
    public var patchText: String {
        lines.map { line in
            switch line.kind {
            case .added: "+" + line.text
            case .removed: "-" + line.text
            case .context: " " + line.text
            case .fileHeader, .hunkHeader, .noNewlineMarker: line.text
            }
        }.joined(separator: "\n")
    }

    private struct Hunk {
        var nextOld: Int
        var nextNew: Int
        var oldRemaining: Int
        var newRemaining: Int
    }

    private static func classify(_ text: String) -> [DiffLine] {
        var raw = text.splitLines().map(String.init)
        // A trailing newline ends the last line; it is not an empty line.
        if raw.last == "" { raw.removeLast() }

        var result: [DiffLine] = []
        result.reserveCapacity(raw.count)
        // Between a "diff" line and the first hunk every line describes the file.
        var inFileHeader = false
        // After a "---" header line, a "+++" line completes the pair.
        var sawOldFileHeader = false
        // In a scoped patch, the text after @@ locates context, not a line number.
        var inScopedPatch = false
        // nil outside a hunk or inside a hunk whose header had no ranges.
        var hunk: Hunk?

        for (index, line) in raw.enumerated() {
            // Inside a counted hunk with lines still owed, the marker alone decides.
            if let counted = hunk, counted.oldRemaining > 0 || counted.newRemaining > 0 {
                result.append(contentLine(line, hunk: &hunk))
                continue
            }

            if line.hasPrefix("diff ") || line.hasPrefix("index ") {
                result.append(DiffLine(kind: .fileHeader, text: line))
                inFileHeader = true
                sawOldFileHeader = false
                hunk = nil
            } else if Self.patchEnvelopePrefixes.contains(where: line.hasPrefix) {
                // The patch format names each file on a line of its own,
                // and its content follows at once.
                result.append(DiffLine(kind: .fileHeader, text: line))
                inFileHeader = false
                sawOldFileHeader = false
                inScopedPatch = !line.hasPrefix("*** End Patch")
                hunk = nil
            } else if line.hasPrefix("@@") {
                result.append(DiffLine(kind: .hunkHeader, text: line))
                inFileHeader = false
                sawOldFileHeader = false
                hunk = inScopedPatch ? nil : parseHunkHeader(line)
            } else if isOldFileHeader(line),
                inFileHeader || (index + 1 < raw.count && isNewFileHeader(raw[index + 1]))
            {
                result.append(DiffLine(kind: .fileHeader, text: line))
                sawOldFileHeader = true
                hunk = nil
            } else if isNewFileHeader(line), inFileHeader || sawOldFileHeader {
                result.append(DiffLine(kind: .fileHeader, text: line))
                sawOldFileHeader = false
                inFileHeader = false
                hunk = nil
            } else if inFileHeader {
                result.append(DiffLine(kind: .fileHeader, text: line))
            } else {
                result.append(contentLine(line, hunk: &hunk))
            }
        }
        return result
    }

    /// The lines that frame a patch in the `*** Begin Patch` format.
    private static let patchEnvelopePrefixes = [
        "*** Begin Patch", "*** End Patch", "*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: ",
    ]

    private static func isOldFileHeader(_ line: String) -> Bool {
        line.hasPrefix("--- ") || line == "---"
    }

    private static func isNewFileHeader(_ line: String) -> Bool {
        line.hasPrefix("+++ ") || line == "+++"
    }

    /// Classifies a line by its marker and advances the hunk's counters.
    /// Lines past a hunk's stated count keep numbering, because hand-written
    /// diffs often understate their counts.
    private static func contentLine(_ line: String, hunk: inout Hunk?) -> DiffLine {
        if line.hasPrefix("\\") {
            return DiffLine(kind: .noNewlineMarker, text: line)
        }
        if line.hasPrefix("+") {
            let number = hunk?.nextNew
            hunk?.nextNew += 1
            hunk?.newRemaining -= 1
            return DiffLine(kind: .added, text: String(line.dropFirst()), newNumber: number)
        }
        if line.hasPrefix("-") {
            let number = hunk?.nextOld
            hunk?.nextOld += 1
            hunk?.oldRemaining -= 1
            return DiffLine(kind: .removed, text: String(line.dropFirst()), oldNumber: number)
        }
        let old = hunk?.nextOld
        let new = hunk?.nextNew
        hunk?.nextOld += 1
        hunk?.nextNew += 1
        hunk?.oldRemaining -= 1
        hunk?.newRemaining -= 1
        let text = line.hasPrefix(" ") ? String(line.dropFirst()) : line
        return DiffLine(kind: .context, text: text, oldNumber: old, newNumber: new)
    }

    /// Reads "@@ -a[,b] +c[,d] @@". An omitted count means one line.
    private static func parseHunkHeader(_ line: String) -> Hunk? {
        let fields = line.split(separator: " ")
        guard fields.count >= 3, fields[0] == "@@",
            fields[1].hasPrefix("-"), fields[2].hasPrefix("+"),
            let old = parseRange(fields[1].dropFirst()),
            let new = parseRange(fields[2].dropFirst())
        else { return nil }
        return Hunk(nextOld: old.start, nextNew: new.start, oldRemaining: old.count, newRemaining: new.count)
    }

    /// A hunk start past any real file's length. Text has fewer lines than
    /// this leaves room for, so numbering one per line from a start at or
    /// under it never overflows.
    private static let maxStartLine = Int(Int32.max)

    private static func parseRange(_ field: Substring) -> (start: Int, count: Int)? {
        let parts = field.split(separator: ",", omittingEmptySubsequences: false)
        guard let start = Int(parts[0]), (0...maxStartLine).contains(start) else { return nil }
        if parts.count == 1 { return (start, 1) }
        guard parts.count == 2, let count = Int(parts[1]), count >= 0 else { return nil }
        // A zero-length side ("-0,0") names the line before the hunk.
        return (count == 0 ? start + 1 : start, count)
    }
}
