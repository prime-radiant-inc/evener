import AppWireTypes

/// Recorded watch state belongs to the tool call, even after the live watch changes.
public struct WatchToolResult: Hashable, Sendable {
    public struct Row: Hashable, Sendable {
        public enum State: Sendable { case watching, pending, ended, missing, cleared }

        public let id: String?
        public let source: String?
        public let condition: String?
        public let note: String?
        public let state: State
        public let endReason: String?
        public let deliveries: Int?
        public let outputMatch: String?
        public let events: [String]
        public let every: Double?
        public let filterTool: String?
        public let filterStatus: String?
        public let delay: Double?
        public let repeatInterval: Double?
        public let progressInterval: Double?
        public let terminalCatchup: Bool
        public let fired: Bool
        public let terminalStatus: String?

        fileprivate init(_ fields: [String: JSONValue], operation: String, recent: Bool = false) {
            id = fields.string("watch_id")?.nonEmpty
            source = fields.string("source")?.nonEmpty
            condition = fields.string("condition")?.nonEmpty
            note = fields.string("note")?.nonEmpty
            endReason = fields.string("end_reason")?.nonEmpty
            deliveries = fields["deliveries"]?.numberValue.flatMap(Int.init(exactly:))
            outputMatch = fields.string("output_match")?.nonEmpty
            events = fields["events"]?.arrayElements?.compactMap(\.stringValue) ?? []
            every = fields["every"]?.numberValue
            filterTool = fields["event_filter"]?["tool_name"]?.stringValue?.nonEmpty
            filterStatus = fields["event_filter"]?["status"]?.stringValue?.nonEmpty
            delay = Self.interval(fields["after_seconds"])
            repeatInterval = Self.interval(fields["repeat_seconds"])
            progressInterval = Self.interval(fields["progress_interval_ms"]).map { $0 / 1000 }
            terminalCatchup = fields["terminal_catchup"]?.boolValue == true
            fired = fields["fired"]?.boolValue == true
            terminalStatus = fields.string("status")?.nonEmpty
            if operation == "clear" {
                state = .cleared
            } else if recent || endReason != nil || terminalCatchup {
                state = .ended
            } else if fields["watching"]?.boolValue == true {
                state = .watching
            } else {
                state = source == nil ? .missing : .pending
            }
        }

        private static func interval(_ value: JSONValue?) -> Double? {
            guard let seconds = value?.numberValue, seconds > 0, seconds < Double(Int.max) else { return nil }
            return seconds
        }
    }

    public let operation: String
    public let rows: [Row]

    public init(operation: String, row: Row) {
        self.operation = operation
        rows = [row]
    }

    public init?(operation: String, state: JSONValue) {
        guard let fields = state.objectMembers else { return nil }
        self.operation = operation
        switch operation {
        case "list":
            let current = fields["watches"]?.arrayElements ?? []
            let recent = fields["recent_watches"]?.arrayElements ?? []
            rows = current.compactMap(\.objectMembers).map { Row($0, operation: operation) }
                + recent.compactMap(\.objectMembers).map { Row($0, operation: operation, recent: true) }
        case "create", "inspect", "clear":
            rows = [Row(fields, operation: operation)]
        default:
            return nil
        }
    }
}
