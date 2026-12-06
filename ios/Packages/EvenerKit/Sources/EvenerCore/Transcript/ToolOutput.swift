import AppWireTypes
import Foundation

// Readers for the shapes tools print. Ported from toolEvidence.ts
// (shellOutput, outputTails, toolJSONResult, webFetchResult, skillContext)
// and stepWords.ts (readLineRange, searchResultCount), plus toolSummaries.ts's
// list_dir footer reader. Offsets are UTF-16, as in the reference, so the
// tail windows cut where the reference's do.

/// A command's output read from the tail the shell tool ends it with.
public struct ShellOutput: Hashable, Sendable {
    /// The command's own output, without the footer or anything after it.
    public var text: String
    public var exitCode: Int?
    /// The command, or its foreground wait, ran out of time.
    public var timedOut: Bool
    /// The command kept running as a background job.
    public var stillRunning: Bool
    /// The output was long, so only its start and end are here.
    public var windowed: Bool

    public init(text: String, exitCode: Int? = nil, timedOut: Bool = false, stillRunning: Bool = false, windowed: Bool = false) {
        self.text = text
        self.exitCode = exitCode
        self.timedOut = timedOut
        self.stillRunning = stillRunning
        self.windowed = windowed
    }
}

/// How far from the end an intervention the registry appends can start.
let outputTailWindow = 8192
/// At most this many cuts are tried.
let maxOutputTailCuts = 16

/// A transcript pattern, compiled once into a constant: the projection runs
/// every frame, so no pattern is compiled per call.
func transcriptPattern(_ pattern: String, options: NSRegularExpression.Options = []) -> NSRegularExpression {
    // Every pattern is a literal checked by the tests; a bad one is a
    // programming error.
    try! NSRegularExpression(pattern: pattern, options: options)
}

private func regex(_ pattern: String) -> NSRegularExpression {
    transcriptPattern(pattern)
}

private let trailingWhitespace = regex(#"\s+$"#)

private let footerFirstSegment = regex(
    #"^(?:exit -?\d+|timed out|the foreground wait ended|stopped by evener's runtime limit|no output before the limit|output windowed|output accumulates durably|completion arrives by notification|\d+ bytes dropped|still running as|running in background as)"#
)
private let bracketed = regex(#"\[([^\[\]]*)\]"#)
private let trailingReminder = regex(#"<system-reminder>[\s\S]*?</system-reminder>\s*$"#)
private let bufferedTrailer = regex(#"^exit_code=(-?\d+) duration_ms=\d+ timed_out=(true|false)$"#)
private let environmentError = regex(
    #"\[ERROR: Command (?:was canceled before completion|timed out after \d+ms)\. Partial output is shown above\.(?:\n[^\]]*)?\]\s*$"#
)
private let exitSegment = regex(#"^exit (-?\d+)$"#)
private let timeoutSegment = regex(
    #"^(?:timed out|the foreground wait ended|stopped by evener's runtime limit|no output before the limit)"#
)
private let runningSegment = regex(#"^(?:still running as|running in background as)"#)
private let trailingNewlines = regex(#"\n+$"#)
private let binaryPayloadHeader = regex(#"^\[(image|document): [^\]]+, base64 data follows\]"#)
private let numberedLine = regex(#"^(?: {0,3}\d{1,4}|\d{5,})\t"#)
private let listDirCountHeader = regex(
    #"^(\d+)(?:(?: of \d+)? entries \(offset \d+\)(?: — more with [A-Za-z][A-Za-z0-9_-]*\(offset=\d+\))?| entries)$"#
)
private let skillContextBlock = regex(#"^\s*<skill-context>\s*([\s\S]*?)\s*</skill-context>\s*$"#)

extension NSRegularExpression {
    func firstMatch(in text: String) -> NSTextCheckingResult? {
        firstMatch(in: text, range: NSRange(location: 0, length: (text as NSString).length))
    }

    func matches(_ text: String) -> Bool {
        firstMatch(in: text) != nil
    }

    func replacing(in text: String, with template: String = "") -> String {
        stringByReplacingMatches(
            in: text, range: NSRange(location: 0, length: (text as NSString).length), withTemplate: template)
    }
}

extension NSTextCheckingResult {
    func group(_ index: Int, in text: String) -> String? {
        let range = range(at: index)
        guard range.location != NSNotFound else { return nil }
        return (text as NSString).substring(with: range)
    }
}

/// The UTF-16 offset of the last `needle` starting at or before `from`, as
/// JavaScript's lastIndexOf reads it; -1 when there is none.
private func lastIndex(of needle: String, in text: NSString, from: Int? = nil) -> Int {
    let needleLength = (needle as NSString).length
    let limit = min(text.length, (from ?? text.length) + needleLength)
    guard limit >= needleLength, limit > 0 else { return -1 }
    let found = text.range(of: needle, options: .backwards, range: NSRange(location: 0, length: limit))
    return found.location == NSNotFound ? -1 : found.location
}

/// A text's last line.
func lastLine(_ text: String) -> String {
    let ns = text as NSString
    let newline = lastIndex(of: "\n", in: ns)
    return ns.substring(from: newline + 1)
}

private func withoutTrailingNewlines(_ text: String) -> String {
    trailingNewlines.replacing(in: text)
}

private func tailStart(_ text: NSString) -> Int {
    max(0, text.length - outputTailWindow)
}

/// Where a tool's own output may end: the whole output, then the output cut
/// at each blank line from the last back, within the last
/// `outputTailWindow` characters and at most `maxOutputTailCuts` of them.
/// The registry appends an intervention after a blank line, and it may hold
/// blank lines of its own, so a reader takes the first tail that reads as
/// the tool's.
private func outputTailEnds(_ ns: NSString) -> [Int] {
    var ends = [ns.length]
    let floor = tailStart(ns)
    var limit = ns.length
    while limit - floor >= 2, ends.count <= maxOutputTailCuts {
        let cut = ns.range(of: "\n\n", options: .backwards, range: NSRange(location: floor, length: limit - floor))
        guard cut.location != NSNotFound, cut.location > 0 else { break }
        ends.append(cut.location)
        limit = cut.location + 1
    }
    return ends
}

func outputTails(_ output: String) -> [String] {
    let ns = output as NSString
    return outputTailEnds(ns).map { $0 == ns.length ? output : ns.substring(to: $0) }
}

/// A tool's JSON object result, read before any intervention the registry
/// appended after it; nil for output that is not one.
func toolJSONResult(_ output: String?) -> [String: JSONValue]? {
    guard let output, !output.isEmpty else { return nil }
    for tail in outputTails(output) {
        if let result = parseJSONObject(tail) { return result }
    }
    return nil
}

private func readBracketed(_ ns: NSString, end: Int) -> ShellOutput? {
    let start = max(0, end - outputTailWindow)
    let tail = ns.substring(with: NSRange(location: start, length: end - start))
    let tailNS = tail as NSString
    guard let footer = bracketed.matches(in: tail, range: NSRange(location: 0, length: tailNS.length)).last,
        tailNS.substring(from: NSMaxRange(footer.range)).trimmed.isEmpty
    else { return nil }
    let segments = (footer.group(1, in: tail) ?? "").components(separatedBy: " · ")
    guard footerFirstSegment.matches(segments.first ?? "") else { return nil }
    let body = trailingReminder.replacing(in: ns.substring(to: start + footer.range.location))
    var result = ShellOutput(text: withoutTrailingNewlines(body))
    for segment in segments {
        if let exit = exitSegment.firstMatch(in: segment), let code = exit.group(1, in: segment).flatMap({ Int($0) }) {
            result.exitCode = code
        }
        if timeoutSegment.matches(segment) { result.timedOut = true }
        if runningSegment.matches(segment) { result.stillRunning = true }
        if segment.hasPrefix("output windowed") { result.windowed = true }
    }
    return result
}

private func readBuffered(_ ns: NSString, end: Int) -> ShellOutput? {
    var lineEnd = end
    while lineEnd > 0, ns.character(at: lineEnd - 1) == 10 { lineEnd -= 1 }
    guard lineEnd > 0 else { return nil }
    let cut = lastIndex(of: "\n", in: ns, from: lineEnd - 1)
    let start = cut + 1
    let last = ns.substring(with: NSRange(location: start, length: lineEnd - start))
    guard let trailer = bufferedTrailer.firstMatch(in: last),
        let code = trailer.group(1, in: last).flatMap({ Int($0) })
    else { return nil }
    let body = cut == -1 ? "" : environmentError.replacing(in: ns.substring(to: cut))
    return ShellOutput(text: withoutTrailingNewlines(body), exitCode: code, timedOut: trailer.group(2, in: last) == "true")
}

/// A command's output without the footer the shell tool ends it with (or the
/// buffered environment's trailer) and anything the registry appended after
/// it, with what the footer says. Only the tail is read, so a bracket the
/// command printed itself stays output.
public func shellOutput(_ output: String) -> ShellOutput {
    let text = output.utf8.contains(0x0D) ? output.replacingOccurrences(of: "\r\n", with: "\n") : output
    let ns = text as NSString
    for end in outputTailEnds(ns) {
        if let read = readBracketed(ns, end: end) ?? readBuffered(ns, end: end) { return read }
    }
    return ShellOutput(text: withoutTrailingNewlines(text))
}

/// A fetched page as web_fetch reports it.
public struct WebFetchResult: Hashable, Sendable {
    /// The model's answer, or the page's raw content when both models refused.
    public var text: String?
    public var url: String?
    public var bytes: Int?
}

/// web_fetch's JSON result; nil for output that is not one.
func webFetchResult(_ output: String) -> WebFetchResult? {
    guard let record = parseJSONObject(output) else { return nil }
    let text = record.string("answer") ?? record.string("content")
    let url = record.string("url")
    let bytes = record["size_bytes"]?.wholeNumberValue
    if text == nil && url == nil && bytes == nil { return nil }
    return WebFetchResult(text: text, url: url?.nonEmpty, bytes: bytes)
}

/// The skill a use_skill step loaded, from the <skill-context> block it
/// returns.
public struct SkillContext: Hashable, Sendable {
    public var name: String
    public var description: String?
    /// Markdown.
    public var instructions: String
}

func skillContext(_ output: String) -> SkillContext? {
    let body = outputTails(output).lazy.compactMap { tail in
        skillContextBlock.firstMatch(in: tail)?.group(1, in: tail)
    }.first
    guard let body, let record = parseJSONObject(body),
        let name = record.string("name"), let instructions = record.string("instructions")
    else { return nil }
    return SkillContext(name: name, description: record.string("description")?.nonEmpty, instructions: instructions)
}

/// Whether read_file returned an image's or a document's base64 data rather
/// than lines.
func isBinaryPayload(_ output: String?) -> Bool {
    binaryPayloadHeader.matches(output ?? "")
}

/// An inclusive range of file lines.
public struct LineRange: Hashable, Sendable {
    public var first: Int
    public var last: Int
}

private func numberedLineNumber(_ line: String) -> Int? {
    guard numberedLine.matches(line) else { return nil }
    return Int(line.prefix { $0 == " " || $0.isNumber }.trimmingCharacters(in: .whitespaces))
}

private func numberedOrRawLineCount(_ output: String) -> Int {
    guard let first = numberedLineNumber(output) else { return lineCount(output) }
    var last = first
    for line in output.components(separatedBy: "\n") {
        if let number = numberedLineNumber(line), number > last { last = number }
    }
    return last - first + 1
}

/// A read's line range, from its requested bounds or the output it returned.
func readLineRange(_ args: [String: JSONValue], output: String) -> LineRange? {
    let offsetArg = args["offset"]?.wholeNumberValue ?? 0
    let offset = offsetArg > 0 ? offsetArg : 1
    let limitArg = args["limit"]?.wholeNumberValue ?? 0
    let count = limitArg > 0 ? limitArg : numberedOrRawLineCount(output)
    if count > 0 { return LineRange(first: offset, last: offset + count - 1) }
    return output.isEmpty ? nil : LineRange(first: offset, last: offset)
}

/// How many entries a search result lists (grep, glob), once there is a
/// result to count: only the lines before the first blank line, since notes
/// about the result follow one.
func searchResultCount(_ output: String?) -> Int? {
    guard let output, !output.isEmpty else { return nil }
    let ns = output as NSString
    let blank = ns.range(of: "\n\n")
    return lineCount(blank.location == NSNotFound ? output : ns.substring(to: blank.location))
}

private func footerCountHeader(_ tail: String) -> String {
    let trimmed = trailingWhitespace.replacing(in: tail)
    let ns = trimmed as NSString
    let separator = lastIndex(of: "\n\n", in: ns)
    if separator >= 0 {
        let block = ns.substring(from: separator + 2)
        return block.components(separatedBy: "\n").first ?? block
    }
    let newline = ns.range(of: "\n")
    if newline.location != NSNotFound, trimmed.hasPrefix("0 ") {
        let note = ns.substring(from: newline.location + 1)
        if note.hasPrefix("The walk stopped ") || note.hasPrefix("The listing stopped ") {
            return ns.substring(to: newline.location)
        }
    }
    return lastLine(trimmed)
}

/// How many entries a list_dir call returned: the count its footer states,
/// else the listing's own lines. Only the footer's count header counts, so an
/// entry named like a count never reads as one.
func listDirCount(_ output: String?) -> Int? {
    guard let output, !output.isEmpty else { return nil }
    let tails = outputTails(output)
    for tail in tails {
        let header = footerCountHeader(tail)
        if let stated = listDirCountHeader.firstMatch(in: header)?.group(1, in: header), let count = Int(stated) {
            return count
        }
    }
    return lineCount(tails.last ?? output)
}
