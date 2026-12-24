import EvenerCore
import EvenerDesign
import SwiftUI

struct WatchToolRows: View {
    let result: WatchToolResult
    let scope: SessionScope
    var compact = false
    var showsDestinations = true
    /// The screen the rows are on, which starts their identifiers.
    var area = "transcript"
    @Environment(AppModel.self) private var app

    var body: some View {
        let shown = compact ? result.rows.prefix(3) : result.rows[...]
        VStack(alignment: .leading, spacing: 8) {
            if shown.isEmpty {
                Text("No watches").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            }
            ForEach(Array(shown.enumerated()), id: \.offset) { _, row in
                watchRow(row)
            }
            if shown.count < result.rows.count {
                Text("Showing \(shown.count) of \(result.rows.count) watches")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }

    @ViewBuilder private func watchRow(_ row: WatchToolResult.Row) -> some View {
        if showsDestinations, let id = row.id {
            // The row is named by the watch's note, else by what it watches,
            // else by its id.
            DestinationRow(kind: .watch, name: row.note ?? row.source.map(subject) ?? id,
                           identifier: DestinationKind.watch.identifier(area, id),
                           go: {
                               app.router.openWatch(id, receiverRef: scope.ref,
                                                    recorded: WatchToolResult(operation: result.operation, row: row))
                           }) {
                watchFacts(row, named: true).foregroundStyle(Theme.inkSecondary)
            }
        } else {
            watchFacts(row, named: false).accessibilityIdentifier("transcript.watch.result")
        }
    }

    /// What a watch is and does. A `named` row's name is its note when it has
    /// one, else what it watches.
    private func watchFacts(_ row: WatchToolResult.Row, named: Bool) -> some View {
        let namedByNote = named && row.note != nil
        return VStack(alignment: .leading, spacing: 4) {
            if !named, let source = row.source {
                Label(subject(source), systemImage: "eye")
            } else if namedByNote, let source = row.source {
                Text(verbatim: subject(source))
            }
            if let id = row.id, (row.source == nil && !named) || (result.operation == "list" && !compact) {
                Text(verbatim: id).textStyle(.code)
            }
            status(row).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            if compact {
                if let condition = compactCondition(row) { Text(verbatim: condition).lineLimit(2) }
                if !namedByNote, let note = row.note { Text(verbatim: note).lineLimit(2) }
            } else {
                conditions(row, showsNote: !namedByNote)
            }
        }
        .textStyle(.supporting)
        .accessibilityElement(children: .combine)
    }

    @ViewBuilder private func conditions(_ row: WatchToolResult.Row, showsNote: Bool) -> some View {
        if let delay = row.delay.flatMap(MachineryWords.duration) {
            Text("After \(delay)")
        }
        if let interval = row.repeatInterval.flatMap(MachineryWords.duration) {
            Text("Repeats every \(interval)")
        }
        if let interval = row.progressInterval.flatMap(MachineryWords.duration) {
            Text("Progress every \(interval)")
        }
        if let match = row.outputMatch {
            Text("Output rule").textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            Text(verbatim: match).textStyle(.code)
        }
        if !row.events.isEmpty {
            Text("Events: \(row.events.map(toolNameWords).joined(separator: ", "))")
        }
        if let every = row.every {
            Text("Every \(every.formatted()) events")
        }
        if let tool = row.filterTool { Text("Tool: \(toolNameWords(tool))") }
        if let status = row.filterStatus { Text("Status: \(toolNameWords(status))") }
        if let condition = row.condition {
            ForEach(Array(Self.conditionClauses(condition, note: row.note).enumerated()), id: \.offset) { _, clause in
                Text(verbatim: clause)
            }
        }
        if let reason = row.endReason ?? row.terminalStatus {
            Text(verbatim: toolNameWords(reason))
        }
        if let deliveries = row.deliveries {
            Text("^[\(deliveries) delivery](inflect: true)")
        }
        if showsNote, let note = row.note { Text(verbatim: note) }
    }

    private func compactCondition(_ row: WatchToolResult.Row) -> String? {
        if let delay = row.delay.flatMap(MachineryWords.duration) { return String(localized: "After \(delay)") }
        if let interval = row.repeatInterval.flatMap(MachineryWords.duration) { return String(localized: "Repeats every \(interval)") }
        if let match = row.outputMatch { return String(localized: "Output matches \(match)") }
        if !row.events.isEmpty {
            let qualifiers = [row.filterTool, row.filterStatus].compactMap { $0 }.map(toolNameWords)
            let events = row.events.map(toolNameWords).joined(separator: ", ")
            return ([events] + qualifiers).joined(separator: " · ")
        }
        if let interval = row.progressInterval.flatMap(MachineryWords.duration) { return String(localized: "Progress every \(interval)") }
        return row.condition.flatMap { Self.conditionClauses($0, note: row.note).first }
    }

    private func status(_ row: WatchToolResult.Row) -> Text {
        switch row.state {
        case .watching: Text("Watching")
        case .pending: Text("Pending")
        case .ended: row.fired ? Text("Fired on terminal output") : Text("Ended")
        case .missing: Text("Watch not found")
        case .cleared: Text("Cleared")
        }
    }

    private func subject(_ source: String) -> String {
        switch scope.activity.watchSubject(source) {
        case .job(let title), .agent(let title): title
        case .thisSession: String(localized: "This session")
        case .parentSession: String(localized: "Parent session")
        case .unlistedJobOrAgent, .unknown: source
        }
    }

    static func conditionClauses(_ condition: String, note: String?) -> [String] {
        var condition = condition
        if let note {
            let clause = "note: \(note)"
            if condition == clause { return [] }
            if condition.hasPrefix("\(clause); ") {
                condition = String(condition.dropFirst(clause.count + 2))
            } else {
                condition = condition.replacingOccurrences(of: "; \(clause)", with: "")
            }
        }
        let separator = #/; (?=(?:after_seconds|repeat_seconds|progress_interval_ms|output_match|events|note):)/#
        return condition.split(separator: separator).map { clause in
            let parts = clause.split(separator: ":", maxSplits: 1)
            guard parts.count == 2 else { return String(clause) }
            let value = parts[1].trimmingCharacters(in: .whitespaces)
            if let seconds = Double(value), seconds > 0 {
                switch parts[0] {
                case "after_seconds":
                    if let words = MachineryWords.duration(seconds) { return String(localized: "After \(words)") }
                case "repeat_seconds":
                    if let words = MachineryWords.duration(seconds) { return String(localized: "Repeats every \(words)") }
                case "progress_interval_ms":
                    if let words = MachineryWords.duration(seconds / 1000) { return String(localized: "Progress every \(words)") }
                default: break
                }
            }
            switch parts[0] {
            case "output_match": return String(localized: "Output matches \(value)")
            case "events": return String(localized: "Events: \(value)")
            case "note": return value
            default: return String(clause)
            }
        }
    }
}

enum WatchToolWords {
    static func summary(operation: String, result: WatchToolResult?) -> String {
        let row = result?.rows.first
        switch operation {
        case "list":
            guard let result else { return String(localized: "List watches") }
            let watching = result.rows.filter { $0.state == .watching }.count
            let pending = result.rows.filter { $0.state == .pending }.count
            let ended = result.rows.filter { $0.state == .ended }.count
            var counts = [String(localized: "\(watching) active")]
            if pending > 0 { counts.append(String(localized: "\(pending) pending")) }
            if ended > 0 { counts.append(String(localized: "\(ended) ended")) }
            return String(localized: "Listed watches · \(counts.joined(separator: " · "))")
        case "inspect":
            guard let row else { return String(localized: "Inspect watch") }
            switch row.state {
            case .watching: return String(localized: "Inspected active watch")
            case .pending: return String(localized: "Inspected pending watch")
            case .ended: return String(localized: "Inspected ended watch")
            case .missing: return String(localized: "Watch not found")
            case .cleared: return String(localized: "Inspected watch")
            }
        case "clear":
            return row == nil ? String(localized: "Clear watch") : String(localized: "Cleared watch")
        case "create":
            if let row, row.terminalCatchup {
                return row.fired ? String(localized: "Watch fired on terminal output") : String(localized: "Watch ended before firing")
            }
            if let delay = row?.delay.flatMap(MachineryWords.duration) {
                return String(localized: "Set reminder for \(delay) from now")
            }
            if let interval = row?.repeatInterval.flatMap(MachineryWords.duration) {
                return String(localized: "Set reminder every \(interval)")
            }
            if row?.outputMatch != nil {
                return String(localized: "Set an output watch")
            }
            if let interval = row?.progressInterval.flatMap(MachineryWords.duration) {
                return String(localized: "Watching for progress every \(interval)")
            }
            return row?.state == .watching ? String(localized: "Started watching") : String(localized: "Create watch")
        default:
            return String(localized: "Job watch")
        }
    }
}
