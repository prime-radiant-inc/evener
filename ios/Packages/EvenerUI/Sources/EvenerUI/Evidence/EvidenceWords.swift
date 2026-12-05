import AppWireTypes
import EvenerCore
import EvenerMarkdown
import Foundation
import SwiftUI

// The words of the evidence screens: what a call did to what, and the facts
// beside it. The stores give the facts; the wording lives here.

extension ToolSummary {
    /// What the call did to what, short enough for a navigation bar.
    var evidenceTitle: Text {
        switch self {
        case .readFile(let path, _):
            if let name = fileName(path) { return Text("Read \(name)", comment: "Evidence title: the agent read a file. The variable is its name.") }
            return Text("Read a file", comment: "Evidence title: the agent read a file it did not name.")
        case .grep(let pattern, _, _, _):
            if let pattern { return Text("Searched for \(pattern)", comment: "Evidence title: the agent searched files for a pattern.") }
            return Text("Searched files", comment: "Evidence title: the agent searched files.")
        case .glob(let pattern, _):
            if let pattern { return Text("Found files matching \(pattern)", comment: "Evidence title: the agent looked for files by a glob pattern.") }
            return Text("Found files", comment: "Evidence title: the agent looked for files.")
        case .listDir(let path, _, _):
            if let name = fileName(path) { return Text("Listed \(name)", comment: "Evidence title: the agent listed a folder. The variable is its name.") }
            return Text("Listed a folder", comment: "Evidence title: the agent listed a folder.")
        case .editFile(let path, _):
            if let name = fileName(path) { return Text("Edited \(name)", comment: "Evidence title: the agent edited a file. The variable is its name.") }
            return Text("Edited a file", comment: "Evidence title: the agent edited a file.")
        case .writeFile(let path):
            if let name = fileName(path) { return Text("Wrote \(name)", comment: "Evidence title: the agent wrote a file. The variable is its name.") }
            return Text("Wrote a file", comment: "Evidence title: the agent wrote a file.")
        case .applyPatch(let files, _):
            if files.count == 1, let name = fileName(files[0]) {
                return Text("Patched \(name)", comment: "Evidence title: the agent patched one file. The variable is its name.")
            }
            return Text("Patched \(files.count) files", comment: "Evidence title: the agent patched several files. The variable is how many.")
        case .shell:
            return Text("Ran a command", comment: "Evidence title: the agent ran a shell command.")
        case .webFetch(let url, _):
            if let host = url.flatMap({ URL(string: $0)?.host() }) {
                return Text("Fetched \(host)", comment: "Evidence title: the agent fetched a web page. The variable is the site.")
            }
            return Text("Fetched a page", comment: "Evidence title: the agent fetched a web page.")
        case .webSearch:
            return Text("Searched the web", comment: "Evidence title: the agent searched the web.")
        case .useSkill(let name):
            if let name { return Text("Loaded \(name)", comment: "Evidence title: the agent loaded a skill. The variable is its name.") }
            return Text("Loaded a skill", comment: "Evidence title: the agent loaded a skill.")
        case .taskList(_, let changes):
            return changes
                ? Text("Updated the plan", comment: "Evidence title: the agent changed its task list.")
                : Text("Read the plan", comment: "Evidence title: the agent read its task list.")
        case .askUser:
            return Text("Asked you", comment: "Evidence title: the agent asked the person questions.")
        case .jobStatus:
            return Text("Checked a job", comment: "Evidence title: the agent checked a background job.")
        case .jobList:
            return Text("Listed jobs", comment: "Evidence title: the agent listed its background jobs.")
        case .jobStop:
            return Text("Stopped a job", comment: "Evidence title: the agent stopped a background job.")
        case .jobWatch:
            return Text("Watched a job", comment: "Evidence title: the agent set up or read a watch on a job.")
        case .job(let toolName, _):
            return Text(verbatim: toolName)
        case .delegate:
            return Text("Started a delegate", comment: "Evidence title: the agent handed work to a delegate.")
        case .mcp(let name):
            return Text("\(name.tool) on \(name.server)", comment: "Evidence title: the agent called a tool of a connected server. The variables are the tool and the server.")
        case .other(let toolName):
            return Text(verbatim: toolName)
        case .housekeeping(let action, _):
            return Text(action.words.settled)
        }
    }
}

/// The last part of a path: a file's name, a folder's name. Nil for none.
func fileName(_ path: String?) -> String? {
    guard let path, !path.isEmpty else { return nil }
    let name = (path as NSString).lastPathComponent
    return name.isEmpty ? path : name
}

/// A file's language as a code block labels it: its extension.
func codeLanguage(of path: String?) -> String? {
    guard let path else { return nil }
    let ext = (path as NSString).pathExtension.lowercased()
    return ext.isEmpty ? nil : ext
}

extension UnifiedDiff {
    /// The diff as patch text again, for copying and sharing.
    var patchText: String {
        lines.map { line in
            switch line.kind {
            case .added: "+" + line.text
            case .removed: "-" + line.text
            case .context: " " + line.text
            case .fileHeader, .hunkHeader, .noNewlineMarker: line.text
            }
        }.joined(separator: "\n")
    }
}

/// How long something took, to the second or, under one, to the millisecond.
func elapsed(_ seconds: TimeInterval) -> String {
    let duration = Duration.milliseconds(Int64((seconds * 1000).rounded()))
    let units: Set<Duration.UnitsFormatStyle.Unit> =
        seconds < 1 ? [.milliseconds] : [.hours, .minutes, .seconds]
    return duration.formatted(.units(allowed: units, width: .abbreviated, maximumUnitCount: 2))
}

/// A count of bytes as people read it: 18 KB.
func byteCount(_ bytes: Int) -> String {
    Int64(bytes).formatted(.byteCount(style: .file))
}

/// JSON text laid out to read: indented, keys in order. The text as given
/// when it is not JSON.
func readableJSON(_ text: String) -> String {
    guard let data = text.data(using: .utf8),
        let value = try? JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed]),
        value is [String: Any] || value is [Any],
        let pretty = try? JSONSerialization.data(
            withJSONObject: value, options: [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes])
    else { return text }
    return String(decoding: pretty, as: UTF8.self)
}

/// A JSON value laid out to read.
func readableJSON(_ value: JSONValue) -> String {
    guard let data = try? JSONEncoder().encode(value) else { return "" }
    return readableJSON(String(decoding: data, as: UTF8.self))
}
