import AppWireTypes
import EvenerMarkdown
import Foundation

/// One line of a job's output, as a log shows it.
public struct JobLogLine: Equatable, Sendable, Identifiable {
    /// The lifetime byte offset where the line starts. It stays the same as
    /// the job writes more and as older pages load in front of it, so a log
    /// can hold its place by it.
    public var id: Int
    /// The line's text with its terminal colors read, without its line
    /// ending.
    public var runs: [TerminalOutput.Run]
}

/// The lines of `bytes`, output that starts at lifetime offset
/// `offsetBytes`. Lines end at a newline byte, so offsets stay exact
/// whatever the text holds. A carriage return before the newline is a
/// line ending; one inside a line redraws it, and only the last drawing is
/// kept. Text after the last newline is a line still being written.
///
/// Colors are read line by line: a color left open at the end of a line
/// does not carry to the next.
public func jobLogLines(bytes: [UInt8], offsetBytes: Int) -> [JobLogLine] {
    let newline = UInt8(ascii: "\n")
    let carriageReturn = UInt8(ascii: "\r")
    var lines: [JobLogLine] = []
    var start = 0
    while start < bytes.count {
        let end = bytes[start...].firstIndex(of: newline) ?? bytes.count
        var drawn = bytes[start..<end]
        if drawn.last == carriageReturn { drawn = drawn.dropLast() }
        if let redraw = drawn.lastIndex(of: carriageReturn) { drawn = drawn[(redraw + 1)...] }
        let runs = TerminalOutput(parsing: decodeJobOutputText(Array(drawn))).lines.first ?? []
        lines.append(JobLogLine(id: offsetBytes + start, runs: runs))
        start = end + 1
    }
    return lines
}

extension JobOutputSpan {
    public var lines: [JobLogLine] { jobLogLines(bytes: bytes, offsetBytes: offsetBytes) }
}

extension JobOutputWindow {
    /// The lines of the run that ends at the newest output.
    public var lines: [JobLogLine] { jobLogLines(bytes: bytes, offsetBytes: offsetBytes) }
}

extension JobActivityJob {
    /// When the job started, if the hub said.
    public var startedDate: Date? { hubDate(startedAt) }
    /// When the job ended, if it has.
    public var endedDate: Date? { hubDate(endedAt) }
}
