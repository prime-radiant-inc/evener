import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/steeringNotifications.ts. A delegate's
// report, its quiet watchdog, a background job's completion and a watch's
// delivery reach a session as steering items whose text carries
// <delegate-notification> or <job-notification> markup. Reading that markup is
// parsing, not guessing from prose. The reference also composes each card's
// title and secondary line; this port keeps the facts those are made of
// (`headline`, `watchTrigger`, the ids, intent and statuses) and leaves the
// words to the views. The attribute names and payload keys are the daemon's
// (agent/internal/delivery/terminal.go, agent/delegate_delivery.go), carried
// over verbatim from the reference client.

/// A notification card's tone.
public enum NotificationTone: Hashable, Sendable {
    case success, warning, error, neutral
}

/// How a finished run ended.
public enum NotificationOutcome: String, Hashable, Sendable {
    case completed, failed, stopped
}

/// A span of a steer: a notification, or plain text between notifications,
/// in the order the steer carried them.
public enum SteeringFragment: Hashable, Sendable {
    case notification(SteeringNotification)
    case text(String)
}

/// One parsed notification.
public struct SteeringNotification: Hashable, Sendable {
    public enum Source: Hashable, Sendable {
        case delegate, job, watch, watchSend, observerCallback
        /// Another session's message.
        case session
    }

    /// What the card's head says, as facts.
    public enum Headline: Hashable, Sendable {
        /// A delegate's quiet watchdog.
        case delegateQuiet
        /// A delegate's mid-work update.
        case delegateUpdate
        /// A delegate's settled report; nil for an ending this build does not
        /// know, which still reported.
        case delegateOutcome(NotificationOutcome?)
        /// A legacy delegate frame's status attribute (nil when it had none).
        case delegateStatus(String?)
        case watchDelivered
        case longRunningJobs
        case watchEnded
        case watchAutoCleared
        case watchDeliveryFailed
        /// An output_match watch fired on `job` ("self" is this session).
        case outputMatched(job: String)
        case watchProgress(job: String?)
        case timerFired
        case watchEvent(job: String, event: String)
        case watchFired(job: String)
        case watchTriggered
        /// A job frame's terminal status; nil when the frame named none.
        case jobEnded(JobOutcome?)
        case observerCallback
        case sessionMessage
    }

    /// What a watch delivery fired on, read from its reason and prose.
    public enum WatchTrigger: Hashable, Sendable {
        case outputMatch(String)
        case event(String)
        case progressTick
        /// A timer, with its seconds and whether it repeats.
        case timer(seconds: Int, repeats: Bool)
        /// A teardown notice; the reason carries which watch and why.
        case ended(reason: String)
        case autoCleared(reason: String)
        case deliveryFailed(reason: String)
        /// Any other reason, verbatim.
        case other(String)
    }

    /// What a watch fire's card body says (the reference's watchProse). Most
    /// fire bodies are their own content; a job-targeted fire's body is only
    /// the producer's generic "Job <id> <event>." sentence, and the card
    /// writes a sentence from the trigger instead. Each case but `prose`
    /// replaces `prose`'s lead sentence; the view appends `watchNote` after
    /// it, as the reference does.
    public enum WatchBody: Hashable, Sendable {
        /// `prose` is the content: show it as sent.
        case prose
        /// The matched output bytes, when supplied, and the job that produced them.
        case outputMatched(text: String?, job: String)
        /// The watched `event` fired on `job`.
        case eventTriggered(event: String, job: String)
        /// A progress tick on `job`.
        case progressTick(job: String)
        /// A teardown whose body does not say why: its reason, verbatim.
        case teardown(reason: String)
        /// The generic sentence with a reason this build does not read: the
        /// reason, verbatim, is the honest stand-in ("" leaves only the note).
        case reason(String)
    }

    /// A delegate's quiet watchdog facts, as the daemon wrote them.
    public struct Quiet: Hashable, Sendable {
        public var silence: String
        public var lastActivityAt: String
    }

    public var source: Source
    public var headline: Headline
    public var tone: NotificationTone
    public var outcome: NotificationOutcome?
    public var jobId: String?
    public var jobType: String?
    public var delegateId: String?
    /// A delegate's display name.
    public var name: String?
    public var quiet: Quiet?
    public var watchId: String?
    public var watchTrigger: WatchTrigger?
    /// For a watch fire, what its body says; nil for every other frame.
    public var watchBody: WatchBody?
    /// The watch's own note a fire carried.
    public var watchNote: String?
    /// The caller's stated rationale for the run.
    public var intent: String?
    public var description: String?
    public var status: String?
    /// For a delegate packet, its reason code; for other frames the reason
    /// attribute as sent.
    public var reason: String?
    /// A failed delegate run's cause in words.
    public var error: String?
    public var outputBytes: Int?
    public var exitCode: Int?
    public var transcriptRef: String?
    /// The name of the hub that delivered a session's message to this one,
    /// when the delivering hub recorded one. A message from the viewing hub's
    /// own sessions carries none.
    public var fromHub: String?
    /// The body's excerpt, decoded.
    public var excerpt: String
    /// The body before any excerpt: a watch's or watchdog's own sentence.
    public var prose: String?
    /// A report's message (Markdown).
    public var message: String?
    /// The excerpt as it reads, cached while parsing so row facts and Find
    /// do not reparse terminal escapes. An empty string caches a blank excerpt.
    var plainExcerpt: String? = nil
    /// Find's bounded search text, computed once when the notification parses.
    var searchableText: String? = nil
    /// A reported run's validated result; `.null` is a present null.
    public var structuredResult: JSONValue?
    public var structuredResultValid: Bool?
    public var structuredResultReason: String?
    public var concerns: [String]
    /// The verbatim block.
    public var rawText: String

    init(source: Source, headline: Headline, tone: NotificationTone, rawText: String) {
        self.source = source
        self.headline = headline
        self.tone = tone
        self.excerpt = ""
        self.concerns = []
        self.rawText = rawText
    }
}

// MARK: - Parsing helpers

private func pattern(_ text: String) -> NSRegularExpression {
    // Literal patterns, exercised by the tests.
    try! NSRegularExpression(pattern: text)
}

private let quotedAttribute = pattern(#"([A-Za-z0-9_:-]+)="([^"]*)""#)
private let notificationBlock = pattern(#"<((?:job|delegate)-notification|agent-peer-message)\s+[^>]*>[\s\S]*?</\1>"#)
private let delegateFrame = pattern(#"^<delegate-notification\s+([^>]*)>([\s\S]*)</delegate-notification>$"#)
private let jobFrame = pattern(#"^<job-notification\s+([^>]*)>([\s\S]*)</job-notification>$"#)
private let sessionFrame = pattern(#"^<agent-peer-message\s+([^>]*)>([\s\S]*)</agent-peer-message>$"#)
private let quietSentence = pattern(#"^quiet for (\S+); last activity: (\S+)$"#)
private let notificationMarkup = pattern(#"</?(?:(?:job|delegate)-notification|agent-peer-message)\b"#)
private let timerProse = pattern(#"^Timer fired (?:after|\(every) (\d+)s"#)
private let signedInteger = pattern(#"^-?\d+$"#)
private let bodyEntities = pattern("&lt;|&amp;")
private let apostropheEntity = pattern(#"&#0*39;|&#[xX]0*27;"#)
private let trailingSpace = pattern(#"\s+$"#)

private func attributes(_ source: String) -> [String: String] {
    var result: [String: String] = [:]
    let ns = source as NSString
    for match in quotedAttribute.matches(in: source, range: NSRange(location: 0, length: ns.length)) {
        if let key = match.group(1, in: source), let value = match.group(2, in: source) { result[key] = value }
    }
    return result
}

/// Body entities pair with agent/job_notify.go's escapeNotificationBody; one
/// pass, so "&amp;lt;" becomes a literal "&lt;".
func decodeNotificationEntities(_ text: String) -> String {
    let ns = text as NSString
    var result = ""
    var cursor = 0
    for match in bodyEntities.matches(in: text, range: NSRange(location: 0, length: ns.length)) {
        result += ns.substring(with: NSRange(location: cursor, length: match.range.location - cursor))
        result += ns.substring(with: match.range) == "&lt;" ? "<" : "&"
        cursor = match.range.location + match.range.length
    }
    return result + ns.substring(from: cursor)
}

/// Attributes carry the full codec paired with escapeNotificationText.
private func decodeAttributeEntities(_ text: String) -> String {
    let partly = text.replacingOccurrences(of: "&lt;", with: "<")
        .replacingOccurrences(of: "&gt;", with: ">")
        .replacingOccurrences(of: "&quot;", with: "\"")
    return apostropheEntity.replacing(in: partly, with: "'").replacingOccurrences(of: "&amp;", with: "&")
}

/// The qualified source:thread ref grammar of appwire/refs.go; malformed
/// metadata never becomes a dead link.
private func validTranscriptRef(_ value: String?) -> String? {
    guard let value, isValidTranscriptRef(value) else { return nil }
    return value
}

private func optionalNonNegativeInteger(_ raw: String?) -> Int? {
    guard let raw = raw?.trimmed, !raw.isEmpty, let value = Int(raw), value >= 0 else { return nil }
    return value
}

private func optionalSignedInteger(_ raw: String?) -> Int? {
    let text = (raw ?? "").trimmed
    guard signedInteger.matches(text) else { return nil }
    return Int(text)
}

/// A value that trims to a "{"-opening string and parses to an object.
private func jsonRecord(_ text: String) -> [String: JSONValue]? {
    let raw = text.trimmed
    guard raw.hasPrefix("{") else { return nil }
    return parseJSONObject(raw)
}

private func jsonText(_ value: JSONValue) -> String {
    switch value {
    case .string(let text): text
    case .null: ""
    case .bool(let flag): flag ? "true" : "false"
    case .int(let number): String(number)
    case .double(let number): String(number)
    case .array, .object: ""
    }
}

private struct CommunicateEnvelope {
    var message: String
    var status: String
    var concerns: [String]
    /// The whole envelope as delivered, for Find to read decoded.
    var raw: JSONValue
}

/// A communicate result's envelope {message, data:{status, concerns, ...}}.
/// Another JSON object is ordinary output, not the envelope.
private func communicateEnvelope(_ text: String) -> CommunicateEnvelope? {
    guard let parsed = jsonRecord(text) else { return nil }
    let data = parsed["data"]?.objectMembers
    guard parsed["message"]?.stringValue != nil || data != nil else { return nil }
    let concerns = data?["concerns"]?.arrayElements?.map { jsonText($0).trimmed }.filter { !$0.isEmpty } ?? []
    return CommunicateEnvelope(
        message: parsed["message"]?.stringValue?.trimmed ?? "",
        status: data?["status"].map(jsonText)?.trimmed ?? "",
        concerns: concerns,
        raw: .object(parsed)
    )
}

/// A watch reason naming a failed delivery rather than a trigger.
private func isWatchDeliveryFailure(_ reason: String) -> Bool {
    reason.hasPrefix("watch send ") || reason.hasPrefix("watch notification dropped:") || reason.hasPrefix("output dropped:")
        || reason.hasPrefix("output_match attach scan skipped:") || reason.hasPrefix("child unreachable:")
}

private func notificationTone(_ attrs: [String: String], _ communicate: CommunicateEnvelope?) -> NotificationTone {
    let outerStatus = (attrs["status"] ?? "").lowercased()
    let outerEvent = (attrs["event"] ?? "").lowercased()
    let communicateStatus = (communicate?.status ?? "").lowercased()
    let exitCode = (attrs["exit_code"] ?? "").trimmed
    let concerns = !(communicate?.concerns.isEmpty ?? true)
    let failing: Set<String> = ["command_exited_nonzero", "command_killed", "error"]
    if outerStatus.contains("fail") || outerEvent.contains("fail") || failing.contains(outerStatus)
        || failing.contains(outerEvent) || outerStatus == "exhausted" || (!exitCode.isEmpty && exitCode != "0")
    {
        return .error
    }
    if isWatchDeliveryFailure(decodeAttributeEntities(attrs["reason"] ?? "").trimmed) { return .warning }
    if outerEvent == "watch" || outerEvent == "watch_send" || outerStatus == "watch" { return .neutral }
    let status = communicateStatus.isEmpty ? (outerStatus.isEmpty ? outerEvent : outerStatus) : communicateStatus
    if concerns || status == "cancelled" || status == "stopped" { return .warning }
    if status == "completed" || status == "done" { return .success }
    return .neutral
}

// MARK: - Delegate frames

private let delegateOutcomes: [String: NotificationOutcome] = [
    "completed": .completed, "failed": .failed, "exhausted": .failed, "cancelled": .stopped, "stopped": .stopped,
]

private let packetKindOutcomes = ["reported": "completed", "terminal_error": "failed"]

/// The stub messages a machinery ending writes; they restate the ending and
/// are not a report.
private let machineryPacketMessages: Set<String> = ["stopped by parent", "Stopped by the user.", "context canceled"]

private let canonicalEnvelopeKeys: Set<String> = ["message", "data", "artifacts", "decision"]
private let defaultEnvelopeKeys: Set<String> = ["message", "data", "artifacts"]
private let reasonCode = pattern(#"^[a-z0-9]+(?:_[a-z0-9]+)+$"#)

/// The first non-blank line, bounded to `max` characters.
private func firstLine(_ text: String, _ max: Int) -> String {
    guard let line = text.components(separatedBy: "\n").map(\.trimmed).first(where: { !$0.isEmpty }) else { return "" }
    if line.count <= max { return line }
    return trailingSpace.replacing(in: String(line.prefix(max))) + "…"
}

private struct TerminalPacket {
    var kind: String
    var outcome: String
    var message: String
    var reason: String
    var error: String
    var name: String
    var description: String
    var structuredResult: JSONValue?
    var structuredResultValid: Bool?
    var structuredResultReason: String?
    var structuredResultSource: String?
}

/// The daemon's TerminalPacket JSON (json.Marshal escapes <, > and &, so no
/// entities to decode).
private func terminalPacket(_ body: String) -> TerminalPacket? {
    guard let parsed = jsonRecord(body), let kind = parsed["kind"]?.stringValue else { return nil }
    let metadata = parsed["metadata"]?.objectMembers ?? [:]
    func text(_ value: JSONValue?) -> String { value?.stringValue?.trimmed ?? "" }
    let outcome = text(metadata["outcome"])
    return TerminalPacket(
        kind: kind,
        outcome: outcome.isEmpty ? packetKindOutcomes[kind] ?? "" : outcome,
        message: text(parsed["message"]),
        reason: text(metadata["reason"]),
        error: text(metadata["error"]),
        name: text(metadata["name"]),
        description: text(metadata["description"]),
        structuredResult: parsed["structured_result"],
        structuredResultValid: parsed["structured_result_valid"]?.boolValue,
        structuredResultReason: text(parsed["structured_result_reason"]).nonEmpty,
        structuredResultSource: text(parsed["structured_result_source"]).nonEmpty
    )
}

/// A reported packet's message: the plain message, or the canonical output
/// envelope {message, data, artifacts[, decision]}, whose message is the
/// report and whose data is the schema output.
private func packetEnvelope(_ text: String) -> (message: String, data: JSONValue?, raw: JSONValue)? {
    guard let parsed = jsonRecord(text), let message = parsed["message"]?.stringValue,
        parsed["data"] != nil, let artifacts = parsed["artifacts"]?.arrayElements,
        artifacts.allSatisfy({ $0.stringValue != nil }),
        parsed.keys.allSatisfy(canonicalEnvelopeKeys.contains)
    else { return nil }
    return (message.trimmed, parsed["data"], .object(parsed))
}

/// A no-schema delegate's capture of its whole default envelope, whose data
/// the card wants rather than the wrapper.
private func isDefaultEnvelopeCopy(_ result: [String: JSONValue], envelopeMessage: String?) -> Bool {
    guard let envelopeMessage, let captured = result["message"]?.stringValue else { return false }
    let captureMessage = captured.trimmed
    if !captureMessage.isEmpty && captureMessage != envelopeMessage { return false }
    guard result["data"]?.objectMembers != nil, let artifacts = result["artifacts"]?.arrayElements,
        artifacts.allSatisfy({ $0.stringValue != nil })
    else { return false }
    return result.keys.allSatisfy(defaultEnvelopeKeys.contains)
}

/// The ending a head line would show in the daemon's own words: a failed
/// run's error, else a reason that is already words rather than a code.
private func packetEndingWords(_ packet: TerminalPacket) -> String? {
    let error = firstLine(packet.error, 120)
    if !error.isEmpty { return error }
    guard !packet.reason.isEmpty, !reasonCode.matches(packet.reason) else { return nil }
    return firstLine(packet.reason, 120).nonEmpty
}

private func delegatePacketNotification(
    block: String, frameName: String, delegateId: String?, packet: TerminalPacket
) -> SteeringNotification {
    let tone = notificationTone(["status": packet.outcome], nil)
    let outcome = delegateOutcomes[packet.outcome]
    var notification = SteeringNotification(
        source: .delegate, headline: .delegateOutcome(outcome), tone: tone, rawText: block)
    let envelope = packetEnvelope(packet.message)
    let report = (envelope?.message ?? packet.message).trimmed.nonEmpty
    var message = report
    if let value = message, outcome == .failed || outcome == .stopped, machineryPacketMessages.contains(value) {
        message = nil
    }
    if let value = message, value == packetEndingWords(packet) { message = nil }
    let reported = packet.kind == "reported"
    let captured = packet.structuredResult ?? envelope?.data
    let unwraps =
        packet.structuredResultSource != "schema"
        && captured?.objectMembers.map { isDefaultEnvelopeCopy($0, envelopeMessage: envelope?.message) } == true
    notification.outcome = outcome
    notification.delegateId = delegateId
    notification.name = (frameName.isEmpty ? packet.name : frameName).nonEmpty
    notification.description = packet.description.nonEmpty
    notification.status = packet.outcome.nonEmpty
    notification.reason = packet.reason.nonEmpty
    notification.error = packet.error.nonEmpty
    notification.message = message
    if reported && packet.structuredResultValid != false {
        notification.structuredResult = unwraps ? captured?["data"] : captured
    }
    notification.structuredResultValid = reported ? packet.structuredResultValid : nil
    notification.structuredResultReason = reported ? packet.structuredResultReason : nil
    let payload = reported ? (packet.structuredResult ?? envelope?.raw) : nil
    return withSearchableText(notification, report: report, payload: payload)
}

private func parseDelegateNotification(_ block: String) -> SteeringNotification? {
    guard let match = delegateFrame.firstMatch(in: block) else { return nil }
    let attrs = attributes(match.group(1, in: block) ?? "")
    let body = (match.group(2, in: block) ?? "").trimmed
    let delegateId = attrs["delegate_id"]?.trimmed.nonEmpty
    let name = decodeAttributeEntities(attrs["name"] ?? "").trimmed
    if attrs["kind"] == "update" {
        var update = SteeringNotification(source: .delegate, headline: .delegateUpdate, tone: .neutral, rawText: block)
        update.delegateId = delegateId
        update.name = name.nonEmpty
        update.message = decodeNotificationEntities(body).nonEmpty
        return withSearchableText(update, report: update.message)
    }
    if let packet = terminalPacket(body) {
        return delegatePacketNotification(block: block, frameName: name, delegateId: delegateId, packet: packet)
    }
    let decodedBody = decodeNotificationEntities(body)
    if let quiet = quietSentence.firstMatch(in: decodedBody),
        let silence = quiet.group(1, in: decodedBody), let last = quiet.group(2, in: decodedBody)
    {
        var watchdog = SteeringNotification(source: .delegate, headline: .delegateQuiet, tone: .neutral, rawText: block)
        watchdog.delegateId = delegateId
        watchdog.name = name.nonEmpty
        watchdog.quiet = SteeringNotification.Quiet(silence: silence, lastActivityAt: last)
        watchdog.prose = decodedBody
        return withSearchableText(watchdog)
    }
    // A legacy frame: status attributes and an "excerpt:" body, or a body
    // kept whole so the card still says what came.
    let hasExcerpt = body.contains("\nexcerpt:\n")
    let split = hasExcerpt ? splitExcerpt(body) : (prose: "", excerpt: body)
    let excerpt = decodeNotificationEntities(split.excerpt)
    let prose = hasExcerpt ? decodeNotificationEntities(split.prose).nonBlank : nil
    let communicate = communicateEnvelope(excerpt)
    let tone = notificationTone(attrs, communicate)
    let statusAttribute = (attrs["status"]?.nonEmpty ?? attrs["event"]?.nonEmpty)?.trimmed
    var legacy = SteeringNotification(
        source: .delegate, headline: .delegateStatus(statusAttribute?.nonEmpty), tone: tone, rawText: block)
    legacy.outcome = statusAttribute.flatMap { delegateOutcomes[$0] } ?? (tone == .error ? .failed : nil)
    legacy.delegateId = delegateId
    legacy.name = name.nonEmpty
    legacy.description = decodeAttributeEntities(attrs["description"] ?? "").trimmed.nonEmpty
    legacy.status = attrs["status"]?.trimmed.nonEmpty
    legacy.reason = attrs["reason"]?.trimmed.nonEmpty
    legacy.transcriptRef = validTranscriptRef(attrs["transcript_ref"])
    legacy.excerpt = excerpt
    legacy.message = communicate?.message.nonEmpty
    legacy.concerns = communicate?.concerns ?? []
    return withSearchableText(
        legacy, report: communicate?.message.nonEmpty, payload: communicate?.raw, details: [prose])
}

private func splitExcerpt(_ body: String, preservingExcerpt: Bool = false) -> (prose: String, excerpt: String) {
    guard let marker = body.range(of: "\nexcerpt:\n") else { return (body.trimmed, "") }
    let excerpt = String(body[marker.upperBound...])
    return (String(body[..<marker.lowerBound]).trimmed, preservingExcerpt ? excerpt : excerpt.trimmed)
}

// MARK: - Job frames

private enum JobDisposition {
    case success, failure, cancelled, stopped, unknown
}

private func jobDisposition(_ attrs: [String: String], _ communicate: CommunicateEnvelope?) -> (
    JobDisposition, Int?
) {
    let outerStatus = (attrs["status"] ?? "").trimmed.lowercased()
    let outerEvent = (attrs["event"] ?? "").trimmed.lowercased()
    let communicateStatus = (communicate?.status ?? "").trimmed.lowercased()
    let status = outerStatus.nonEmpty ?? outerEvent.nonEmpty ?? communicateStatus
    let exitCode = optionalSignedInteger(attrs["exit_code"])
    let nonzero = exitCode.map { $0 != 0 } ?? false
    let disposition: JobDisposition
    if ["command_exited_nonzero", "command_killed", "error", "exhausted"].contains(status) || status.contains("fail") {
        disposition = .failure
    } else if status == "cancelled" {
        disposition = .cancelled
    } else if status == "stopped" {
        disposition = .stopped
    } else if status == "completed" || status == "done" {
        disposition = nonzero ? .failure : .success
    } else {
        disposition = nonzero ? .failure : .unknown
    }
    return (disposition, exitCode)
}

private func isLongRunningJobsReminder(_ attrs: [String: String], _ source: SteeringNotification.Source) -> Bool {
    source == .watch && (attrs["job_id"] ?? "").trimmed.isEmpty && (attrs["reason"] ?? "").trimmed == "long_running_jobs"
}

// A matched output can include indentation and span lines. Only the
// producer's delimiter belongs to the notification rather than the output.
private func outputMatchText(_ raw: String) -> String? {
    let reason = decodeAttributeEntities(raw)
    let prefix = "output_match: "
    guard reason.hasPrefix(prefix) else { return nil }
    return String(reason.dropFirst(prefix.count)).nonEmpty
}

private let eventReason = pattern(#"^event:\s*([\s\S]+)$"#)

private func capture(_ regex: NSRegularExpression, _ text: String) -> String? {
    regex.firstMatch(in: text)?.group(1, in: text)?.trimmed.nonEmpty
}

private func timerFromProse(_ prose: String) -> Int? {
    let text = prose.trimmed
    return timerProse.firstMatch(in: text)?.group(1, in: text).flatMap { Int($0) }
}

private func jobHeadline(
    _ attrs: [String: String], _ source: SteeringNotification.Source, bodyText: String
) -> SteeringNotification.Headline {
    if source == .watchSend {
        let trigger = decodeAttributeEntities(attrs["trigger"] ?? "").trimmed
        let job = (attrs["job_id"] ?? "").trimmed
        if trigger == "progress_tick" { return .watchProgress(job: job.nonEmpty) }
        if trigger.hasPrefix("output_match:"), !job.isEmpty { return .outputMatched(job: job) }
        return .watchDelivered
    }
    if isLongRunningJobsReminder(attrs, source) { return .longRunningJobs }
    // A watch delivering its job's completion carries the job's own status,
    // which says how the job ended.
    let watchCompletion = attrs["event"] != "watch" && attrs["status"] != "watch"
        && !decodeAttributeEntities(attrs["reason"] ?? "").trimmed.hasPrefix("output_match:")
    if source == .watch, !watchCompletion {
        let reason = decodeAttributeEntities(attrs["reason"] ?? "").trimmed
        if reason.hasPrefix("watch ended:") { return .watchEnded }
        if reason.hasPrefix("watch cleared:") { return .watchAutoCleared }
        if isWatchDeliveryFailure(reason) { return .watchDeliveryFailed }
        let job = (attrs["job_id"] ?? "").trimmed
        if reason == "progress_tick" { return .watchProgress(job: job.nonEmpty) }
        if reason.hasPrefix("output_match:"), !job.isEmpty { return .outputMatched(job: job) }
        if bodyText.range(of: "timer fired", options: [.anchored, .caseInsensitive]) != nil {
            return .timerFired
        }
        if let event = capture(eventReason, reason), !job.isEmpty {
            return .watchEvent(job: job, event: event)
        }
        return job.isEmpty ? .watchTriggered : .watchFired(job: job)
    }
    let status = (attrs["status"]?.nonEmpty ?? attrs["event"]?.nonEmpty ?? "").trimmed
    guard !status.isEmpty else { return .jobEnded(nil) }
    let display = JobOutcome(status: status, reason: attrs["reason"] ?? "")
    if display != .other(status) { return .jobEnded(display) }
    // A real nonzero exit names the command's failure when the status has no
    // words of its own; -1 is the signalled-not-exited sentinel, and the job
    // system's own statuses keep theirs.
    if let exit = optionalSignedInteger(attrs["exit_code"]), exit != 0, exit != -1,
        !["failed", "stopped", "cancelled", "exhausted"].contains(status)
    {
        return .jobEnded(.commandFailed)
    }
    return .jobEnded(.other(status))
}

private func watchTrigger(_ attrs: [String: String], prose: String) -> SteeringNotification.WatchTrigger? {
    let reason = decodeAttributeEntities(attrs["reason"] ?? "").trimmed
    if reason.hasPrefix("watch ended:") { return .ended(reason: reason) }
    if reason.hasPrefix("watch cleared:") { return .autoCleared(reason: reason) }
    if isWatchDeliveryFailure(reason) { return .deliveryFailed(reason: reason) }
    if let match = outputMatchText(attrs["reason"] ?? "") { return .outputMatch(match) }
    if let event = capture(eventReason, reason) { return .event(event) }
    if reason == "progress_tick" { return .progressTick }
    if reason == "after" || reason == "repeat", let seconds = timerFromProse(prose) {
        return .timer(seconds: seconds, repeats: reason == "repeat")
    }
    return reason.isEmpty ? nil : .other(reason)
}

/// The watch's own note the producer appends to every fire body.
private func watchNote(_ decodedBody: String) -> String? {
    guard let head = decodedBody.range(of: "\nNote: ") else { return nil }
    return String(decodedBody[head.upperBound...]).trimmed.nonEmpty
}

/// The producer's generic "Job <id> <event>." sentence leads `body`
/// (formatJobNotificationBody's fallthrough; the reference's
/// /^Job <id> \S+\./).
private func leadsWithGenericJobSentence(_ body: String, jobId: String) -> Bool {
    let prefix = "Job \(jobId) "
    let text = body.trimmed
    guard text.hasPrefix(prefix) else { return false }
    let word = text.dropFirst(prefix.count).prefix { !$0.isWhitespace }
    return word.dropFirst().contains(".")
}

/// A watch fire's body, as the reference's watchProse reads it.
private func watchBody(_ attrs: [String: String], decodedBody: String) -> SteeringNotification.WatchBody {
    let jobId = (attrs["job_id"] ?? "").trimmed
    guard !jobId.isEmpty else { return .prose }
    let reason = decodeAttributeEntities(attrs["reason"] ?? "").trimmed
    if reason.hasPrefix("watch ended:") || reason.hasPrefix("watch cleared:") {
        return decodedBody.contains(reason) ? .prose : .teardown(reason: reason)
    }
    if decodedBody.range(of: "timer fired", options: [.anchored, .caseInsensitive]) != nil { return .prose }
    if reason.hasPrefix("output_match:") { return .outputMatched(text: outputMatchText(attrs["reason"] ?? ""), job: jobId) }
    if let event = capture(eventReason, reason) { return .eventTriggered(event: event, job: jobId) }
    if reason == "progress_tick" { return .progressTick(job: jobId) }
    // The reference falls back to the body only when the reason and the note
    // are both blank.
    if leadsWithGenericJobSentence(decodedBody, jobId: jobId), !reason.isEmpty || watchNote(decodedBody) != nil {
        return .reason(reason)
    }
    return .prose
}

private func jobTone(
    _ attrs: [String: String], _ communicate: CommunicateEnvelope?, _ disposition: JobDisposition,
    _ source: SteeringNotification.Source
) -> NotificationTone {
    if isWatchDeliveryFailure(decodeAttributeEntities(attrs["reason"] ?? "").trimmed) { return .warning }
    let event = (attrs["event"] ?? "").trimmed.lowercased()
    let status = (attrs["status"] ?? "").trimmed.lowercased()
    if source == .watch || event == "watch" || event == "watch_send" || status == "watch" { return .neutral }
    if disposition == .failure { return .error }
    if !(communicate?.concerns.isEmpty ?? true) || disposition == .stopped { return .warning }
    if disposition == .success { return .success }
    return .neutral
}

private func parseJobNotification(_ block: String) -> SteeringNotification? {
    guard let match = jobFrame.firstMatch(in: block) else { return nil }
    let attrs = attributes(match.group(1, in: block) ?? "")
    let rawBody = match.group(2, in: block) ?? ""
    let bodyText = rawBody.trimmed
    var source: SteeringNotification.Source = .job
    if attrs["event"] == "watch" || attrs["status"] == "watch" { source = .watch }
    if attrs["event"] == "watch_send" { source = .watchSend }
    // A watch delivers the completed job's identity with the originating
    // watch's id; a watch_id on anything but the send rail makes it a watch.
    if source != .watchSend, !(attrs["watch_id"] ?? "").trimmed.isEmpty { source = .watch }
    let headline = jobHeadline(attrs, source, bodyText: source == .watch ? bodyText : "")
    let watchCompletion = source == .watch && attrs["event"] != "watch" && attrs["status"] != "watch"
    let watchMatch: Bool = if case .outputMatched = headline { true } else { false }
    var prose = ""
    var excerpt = ""
    if source == .watch && !watchCompletion && !watchMatch {
        prose = decodeNotificationEntities(bodyText)
    } else {
        // The producer adds one line break before the closing tag. A match
        // excerpt can end in significant whitespace of its own.
        let matchBody = rawBody.last?.isNewline == true ? String(rawBody.dropLast()) : rawBody
        let split = splitExcerpt(watchMatch ? matchBody : bodyText, preservingExcerpt: watchMatch)
        prose = decodeNotificationEntities(split.prose)
        excerpt = decodeNotificationEntities(split.excerpt)
    }
    // Only a delegate's report can carry a communicate envelope; shell output
    // that looks like one is still output.
    let communicate = attrs["job_type"] == "delegate" ? communicateEnvelope(excerpt) : nil
    let (disposition, exitCode) = jobDisposition(attrs, communicate)
    let tone = jobTone(attrs, communicate, disposition, source)
    var notification = SteeringNotification(
        source: source, headline: headline, tone: tone,
        rawText: block)
    if source == .job {
        switch disposition {
        case .success: notification.outcome = .completed
        case .failure: notification.outcome = .failed
        case .cancelled, .stopped: notification.outcome = .stopped
        case .unknown: notification.outcome = nil
        }
    }
    notification.jobId = attrs["job_id"]?.trimmed.nonEmpty
    notification.jobType = attrs["job_type"]?.trimmed.nonEmpty
    notification.watchId = attrs["watch_id"]?.trimmed.nonEmpty
    if source == .watch, !isLongRunningJobsReminder(attrs, source) {
        notification.watchTrigger = watchTrigger(attrs, prose: bodyText)
        notification.watchNote = watchNote(prose)
        if !watchCompletion { notification.watchBody = watchBody(attrs, decodedBody: prose) }
    } else if source == .watchSend {
        if case .outputMatched(let job) = headline {
            notification.watchBody = .outputMatched(text: outputMatchText(attrs["trigger"] ?? ""), job: job)
        }
        let frameHeader = "Watch frame\n"
        if prose.hasPrefix(frameHeader) {
            let firstField = prose.dropFirst(frameHeader.count).prefix(while: { $0 != "\n" })
            if notification.watchId == nil, firstField.hasPrefix("watch_id: ") {
                notification.watchId = String(firstField.dropFirst("watch_id: ".count)).trimmed.nonEmpty
            }
            notification.watchNote = watchFrameField(prose, prefix: "note: ", continuedWith: "  ")
            if let event = prose.range(of: "\nevent:\n") {
                let details = String(prose[event.upperBound...])
                if details.hasPrefix("  kind: communicate\n") {
                    notification.message = watchFrameField(details, prefix: "  message: ", continuedWith: "    ")
                } else if details.hasPrefix("  kind: assistant.message\n") {
                    notification.message = watchFrameField(details, prefix: "  text: ", continuedWith: "    ")
                }
            }
        } else {
            notification.message = prose.nonEmpty
        }
    }
    notification.intent = decodeAttributeEntities(attrs["intent"] ?? "").trimmed.nonEmpty
    notification.description = decodeAttributeEntities(attrs["description"] ?? "").trimmed.nonEmpty
    notification.status = attrs["status"]?.trimmed.nonEmpty
    notification.reason = attrs["reason"]?.trimmed.nonEmpty
    notification.outputBytes = optionalNonNegativeInteger(attrs["output_bytes"])
    notification.exitCode = exitCode
    notification.transcriptRef = validTranscriptRef(attrs["transcript_ref"])
    notification.excerpt = excerpt
    // A watch's body is its content; every other job's body only repeats the
    // head.
    notification.prose = source == .watch ? prose.nonEmpty : nil
    notification.message = communicate?.message.nonEmpty ?? notification.message
    notification.concerns = communicate?.concerns ?? []
    let details = source == .watchSend
        ? [watchSendSearchText(prose, hidesMessage: notification.message != nil)] : []
    return withSearchableText(
        notification, report: communicate?.message.nonEmpty ?? notification.message,
        payload: communicate?.raw, details: details)
}

/// A send frame indents continuation lines one level below the field.
private func watchFrameField(_ frame: String, prefix: String, continuedWith indent: String) -> String? {
    let lines = frame.split(separator: "\n", omittingEmptySubsequences: false)
    guard let field = lines.firstIndex(where: { $0.hasPrefix(prefix) }) else { return nil }
    let value = String(lines[field].dropFirst(prefix.count))
    let continuation = lines.dropFirst(field + 1).prefix(while: { $0.hasPrefix(indent) })
    return ([value] + continuation.map { String($0.dropFirst(indent.count)) }).joined(separator: "\n").trimmed.nonEmpty
}

/// A watch-send frame's searchable text: its decoded fields without the note
/// naming the row or a message the row already shows. Terminal styling is
/// read away so a match does not split on a style change. JSON-valued frame
/// fields are decoded for Find so wire escapes such as `\u0026` and `\"` do
/// not hide the text they stand for; a truncated or malformed value stays
/// searchable as sent.
private func watchSendSearchText(_ body: String, hidesMessage: Bool) -> String? {
    guard let plain = plainOutput(body) else { return nil }
    var lines = plain.split(separator: "\n", omittingEmptySubsequences: false)
    removeFrameField(in: &lines, prefix: "note: ", continuation: "  ")
    if hidesMessage {
        removeFrameField(in: &lines, prefix: "  message: ", continuation: "    ")
        removeFrameField(in: &lines, prefix: "  text: ", continuation: "    ")
    }
    var output: [String] = []
    var index = lines.startIndex
    while index < lines.endIndex {
        let line = lines[index]
        if let field = watchSearchJSONFields.first(where: { line.hasPrefix($0.prefix) }) {
            var end = index + 1
            while end < lines.endIndex, lines[end].hasPrefix(field.continuation) { end += 1 }
            var value = String(line.dropFirst(field.prefix.count))
            if end > index + 1 {
                let indent = field.continuation.count
                let continuation = lines[(index + 1)..<end].map { String($0.dropFirst(indent)) }
                value += "\n" + continuation.joined(separator: "\n")
            }
            if let decoded = decodedWatchJSON(value) {
                output.append(decoded)
                index = end
                continue
            }
        }
        output.append(String(line))
        index += 1
    }
    return output.joined(separator: "\n").nonBlank
}

private let watchSearchJSONFields: [(prefix: String, continuation: String)] = [
    ("roster_events: ", "  "),
    ("  arguments_json: ", "    "),
]

private func decodedWatchJSON(_ value: String) -> String? {
    guard let data = value.data(using: .utf8),
        let json = try? JSONDecoder().decode(JSONValue.self, from: data)
    else { return nil }
    return NotificationRowFacts.decodedSearchText(json, omittingMessageMatching: nil)
}

private func removeFrameField(in lines: inout [Substring], prefix: String, continuation: String) {
    guard let start = lines.firstIndex(where: { $0.hasPrefix(prefix) }) else { return }
    var end = start + 1
    while end < lines.count, lines[end].hasPrefix(continuation) { end += 1 }
    lines.removeSubrange(start..<end)
}

// MARK: - Session frames

/// Another session's message (agent/internal/admission/peer_message.go).
private func parseSessionNotification(_ block: String) -> SteeringNotification? {
    guard let match = sessionFrame.firstMatch(in: block) else { return nil }
    let attrs = attributes(match.group(1, in: block) ?? "")
    var notification = SteeringNotification(source: .session, headline: .sessionMessage, tone: .neutral, rawText: block)
    notification.name = decodeAttributeEntities(attrs["name"] ?? "").trimmed.nonEmpty
    notification.transcriptRef = validTranscriptRef(attrs["from"])
    notification.fromHub = decodeAttributeEntities(attrs["from_hub"] ?? "").trimmed.nonEmpty
    notification.message = decodeNotificationEntities((match.group(2, in: block) ?? "").trimmed).nonEmpty
    // The hub's name is part of what the row shows beside the sender.
    return withSearchableText(notification, report: notification.message, details: [notification.fromHub])
}

// MARK: - Observer callbacks

/// The historic "Observer callback:\n" header. Nothing emits it any more, but
/// recorded transcripts still replay it.
private func parseObserverCallback(_ stripped: String) -> SteeringNotification? {
    let header = "Observer callback:\n"
    guard stripped.hasPrefix(header) else { return nil }
    let withoutHeader = String(stripped.dropFirst(header.count))
    let marker = withoutHeader.range(of: "\noutput: ")
    let leading = marker.map { String(withoutHeader[..<$0.lowerBound]) } ?? ""
    let output = marker.map { String(withoutHeader[$0.upperBound...]).trimmed } ?? ""
    var proseOnly = ""
    if marker == nil {
        proseOnly = (withoutHeader.hasPrefix("message: ") ? String(withoutHeader.dropFirst(9)) : withoutHeader).trimmed
    }
    let leadingProse = marker != nil
        ? decodeNotificationEntities(
            (leading.hasPrefix("message: ") ? String(leading.dropFirst(9)) : leading).trimmed
        ).nonBlank
        : nil
    let communicate = communicateEnvelope(output)
    // A callback firing at all is worth noticing, so success reads as warning.
    let tone = notificationTone(["event": "observer_callback"], communicate)
    var notification = SteeringNotification(
        source: .observerCallback, headline: .observerCallback, tone: tone == .success ? .warning : tone,
        rawText: stripped)
    notification.excerpt = decodeNotificationEntities(output.isEmpty ? proseOnly : output)
    notification.message = communicate?.message.nonEmpty
    notification.concerns = communicate?.concerns ?? []
    return withSearchableText(
        notification, report: communicate?.message.nonEmpty, payload: communicate?.raw, details: [leadingProse])
}

// MARK: - Entry points

/// A steer's text as ordered fragments: notification blocks, and the text
/// between and around them.
public func parseSteeringNotifications(_ text: String) -> [SteeringFragment] {
    let stripped = strippingSystemReminder(text)
    let ns = stripped as NSString
    var fragments: [SteeringFragment] = []
    var sawNotification = false
    var cursor = 0
    func appendText(_ range: NSRange) {
        let span = ns.substring(with: range).trimmed
        if !span.isEmpty { fragments.append(.text(span)) }
    }
    for match in notificationBlock.matches(in: stripped, range: NSRange(location: 0, length: ns.length)) {
        appendText(NSRange(location: cursor, length: match.range.location - cursor))
        let block = ns.substring(with: match.range)
        let parsed =
            if block.hasPrefix("<delegate-notification") {
                parseDelegateNotification(block)
            } else if block.hasPrefix("<agent-peer-message") {
                parseSessionNotification(block)
            } else {
                parseJobNotification(block)
            }
        if let parsed {
            fragments.append(.notification(parsed))
            sawNotification = true
        }
        cursor = match.range.location + match.range.length
    }
    appendText(NSRange(location: cursor, length: ns.length - cursor))
    if sawNotification { return fragments }
    if let observer = parseObserverCallback(stripped) { return [.notification(observer)] }
    return stripped.isEmpty ? [] : [.text(stripped)]
}

/// Computes Find's search text once per parsed notification, so row bodies
/// and Find's repeated passes reuse the bounded result.
private func withSearchableText(
    _ notification: SteeringNotification,
    report: String? = nil,
    payload: JSONValue? = nil,
    details: [String?] = []
) -> SteeringNotification {
    var result = notification
    result.plainExcerpt = plainOutput(result.excerpt) ?? ""
    result.searchableText = NotificationRowFacts(result).makeSearchText(
        report: report, payload: payload, details: details)
    return result
}

/// A steer's fragments when its text carries notification markup, nil for
/// any other steer. Markup that did not parse still counts, and arrives as a
/// text fragment, so a view that must never show markup can tell it from
/// prose.
public func steeringNotificationFragments(_ text: String) -> [SteeringFragment]? {
    let fragments = parseSteeringNotifications(text)
    let carriesMarkup = fragments.contains { fragment in
        switch fragment {
        case .notification: true
        case .text(let span): notificationMarkup.matches(span)
        }
    }
    return carriesMarkup ? fragments : nil
}

/// Whether a text fragment is notification markup that did not parse.
public func isNotificationRemnant(_ text: String) -> Bool {
    notificationMarkup.matches(text)
}

/// Whether any notification reports a failed job or delegate.
public func hasFailedNotification(_ fragments: [SteeringFragment]?) -> Bool {
    fragments?.contains { fragment in
        guard case .notification(let notification) = fragment else { return false }
        return notification.outcome == .failed || notification.tone == .error
    } ?? false
}
