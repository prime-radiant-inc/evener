import AppWireTypes
import EvenerCore
import Foundation
import SwiftUI

// The words of the evidence screens: what a call did to what, and the facts
// beside it. The stores give the facts; the wording lives here.

extension ToolSummary {
    /// The kind of tool call. The body carries the full input and targets.
    var evidenceTitle: Text {
        switch self {
        case .readFile:
            return Text("Read a file", comment: "Evidence title: the agent read a file.")
        case .grep:
            return Text("Searched files", comment: "Evidence title: the agent searched files.")
        case .glob:
            return Text("Matched file paths", comment: "Evidence title: the agent looked for files by a glob pattern.")
        case .listDir:
            return Text("Listed a folder", comment: "Evidence title: the agent listed a folder.")
        case .editFile:
            return Text("Edited a file", comment: "Evidence title: the agent edited a file.")
        case .writeFile:
            return Text("Wrote a file", comment: "Evidence title: the agent wrote a file.")
        case .applyPatch:
            return Text("Applied a patch", comment: "Evidence title: the agent applied a patch to files.")
        case .shell:
            return Text("Command", comment: "Evidence title for a shell command.")
        case .webFetch:
            return Text("Fetched a page", comment: "Evidence title: the agent fetched a web page.")
        case .webSearch:
            return Text("Searched the web", comment: "Evidence title: the agent searched the web.")
        case .useSkill:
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
        case .jobWatch(let operation, _):
            return Text(verbatim: WatchToolWords.summary(operation: operation, result: nil))
        case .job(let toolName, _):
            return Text(verbatim: toolName)
        case .delegate:
            return Text("Started a delegate", comment: "Evidence title: the agent handed work to a delegate.")
        case .message:
            return Text("Message")
        case .housekeeping(.updateNote, _), .housekeeping(.clearNote, _):
            return Text("Whiteboard")
        case .mcp(let name):
            return Text("\(name.tool) on \(name.server)", comment: "Evidence title: the agent called a tool of a connected server. The variables are the tool and the server.")
        case .other(let toolName):
            return Text(verbatim: toolName)
        case .housekeeping(let action, _):
            return Text(action.words.settled)
        }
    }
}

extension ToolSummary {
    /// An evidence page's title: always a short past-tense phrase. A tool's
    /// own name is a machine's word, so the page's subject line carries it
    /// and the title says only that a tool was used.
    var evidencePageTitle: Text {
        switch self {
        case .shell:
            Text("Ran a command", comment: "Evidence page title: the agent ran a shell command.")
        case .job, .mcp, .other:
            Text("Used a tool", comment: "Evidence page title: the agent called a tool, whose own name is on the page.")
        case .delegate:
            Text("Started an agent", comment: "Evidence page title: the agent handed work to another agent.")
        case .message:
            Text("Sent a message", comment: "Evidence page title: the agent sent a message to another agent.")
        case .jobWatch(let operation, _):
            switch operation {
            case "list": Text("Listed watches", comment: "Evidence page title: the agent listed its watches.")
            case "inspect": Text("Checked a watch", comment: "Evidence page title: the agent checked a watch.")
            case "clear": Text("Cleared a watch", comment: "Evidence page title: the agent cleared a watch.")
            case "create": Text("Set a watch", comment: "Evidence page title: the agent set a watch.")
            default: Text("Used a tool", comment: "Evidence page title: the agent called a tool, whose own name is on the page.")
            }
        default:
            evidenceTitle
        }
    }
}

/// A file's language as a code block labels it: its extension.
func codeLanguage(of path: String?) -> String? {
    guard let path else { return nil }
    let ext = (path as NSString).pathExtension.lowercased()
    return ext.isEmpty ? nil : ext
}

/// How long something took, to the second or, under one, to the millisecond.
/// None for a length no whole count of milliseconds holds.
func elapsed(_ seconds: TimeInterval) -> String? {
    guard let milliseconds = Int64(exactly: (seconds * 1000).rounded()) else { return nil }
    let duration = Duration.milliseconds(milliseconds)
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
