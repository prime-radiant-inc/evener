import EvenerCore
import EvenerDesign
import SwiftUI

/// The current activity or the Board's reason for waiting.
///
/// The line reads each streaming frame and wakes itself only when
/// its words would change with the clock.
struct LivenessLine: View {
    let scope: SessionScope

    /// Counts the clock's wakes, so a silence that grows is read again.
    @State private var wakes = 0

    var body: some View {
        // `wakes` is read so that a wake re-evaluates the line.
        let _ = wakes
        if let facts {
            // The thread stamps its last frame with the wall clock, so a
            // silence is measured against the wall clock.
            let now = Date()
            let liveness = facts.liveness(at: now)
            LivenessPill(words: words(for: liveness, agents: facts.inlineAgents), scope: scope)
                // Restarted when the line changes or starts to depend on the
                // clock; a frame that leaves both alone lets it sleep on.
                .task(id: ClockPlan(liveness: liveness, ticks: facts.nextChange(after: now) != nil)) {
                    // Sleeps until the words would next change by
                    // themselves: a quiet count, or a step turning stuck. It
                    // asks the facts as they are then, so waking early costs
                    // one look and waking late cannot happen.
                    while let next = self.facts?.nextChange(after: Date()) {
                        let wait = max(next.timeIntervalSinceNow, 0.05)
                        do { try await Task.sleep(for: .seconds(wait)) } catch { return }
                        wakes &+= 1
                    }
                }
        } else if let words = LivenessWords(board: scope.boardRow, live: nil, threadLoaded: scope.thread.model != nil) {
            LivenessPill(words: words, scope: scope)
        }
    }

    private var facts: LivenessFacts? {
        guard let thread = scope.thread.model else { return nil }
        return LivenessFacts(
            thread: thread,
            timeline: scope.transcript.timeline,
            activity: scope.activity.summary,
            rowRunningAgents: scope.boardRow?.summary.subagents?.running)
    }

    private func words(for liveness: Liveness, agents: [InlineAgent]) -> LivenessWords {
        var words = LivenessWords(board: scope.boardRow, live: liveness) ?? LivenessWords(liveness)
        if case .evidence = words.destination {
            if agents.count == 1 { words.destination = .agent(agents[0]) }
        }
        return words
    }

    private struct ClockPlan: Hashable {
        var liveness: Liveness
        var ticks: Bool
    }
}

/// The glass pill: the mark and the line, floating over the transcript.
private struct LivenessPill: View {
    let words: LivenessWords
    let scope: SessionScope

    @Environment(AppModel.self) private var app

    var body: some View {
        let line = LivenessLabel(words: words)
        let pill = Group {
            if let destination = words.destination {
                Button {
                    switch destination {
                    case .evidence(let rowKey): app.router.push(.evidence(ref: scope.ref, rowKey: rowKey))
                    case .agent(let agent): Task { await app.router.open(agent, from: scope) }
                    case .agents: app.router.present(.overview(ref: scope.ref, section: .agents))
                    }
                } label: {
                    line
                        .glassEffect(.regular.interactive(), in: Capsule())
                        .frame(minHeight: Metrics.minimumTarget, alignment: .top)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityHint(destination.hint)
            } else {
                line.glassEffect(.regular, in: Capsule())
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.top, -Space.m)
        .padding(.bottom, 6)
        .accessibilityIdentifier("conversation.status")

        if words.isVisible(following: scope.presentation.isFollowing) {
            pill
        } else {
            // Keep the top inset stable while the reader scrolls.
            pill.hidden()
        }
    }
}

struct LivenessLabel: View {
    let words: LivenessWords

    @Environment(\.dynamicTypeSize) private var typeSize

    private var lineLimit: Int? {
        // A stuck warning ends with the duration, even during a retry.
        if words.signal == .needsYou { return nil }
        return typeSize.isAccessibilitySize ? 2 : 1
    }

    var body: some View {
        HStack(alignment: .center, spacing: 8) {
            if let signal = words.signal { StatusMark(signal) }
            words.line
                .textStyle(.supporting)
                .foregroundStyle(Theme.ink)
                .lineLimit(lineLimit)
                .truncationMode(.tail)
            if words.destination != nil {
                Image(systemName: "chevron.forward")
                    .textStyle(.mark)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 7)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(words.spoken)
    }
}

/// The words for what a working session is doing.
struct LivenessWords {
    enum Destination {
        case evidence(String), agent(InlineAgent), agents

        var hint: Text {
            switch self {
            case .evidence: Text("Shows what the call did")
            case .agent: Text("Opens the agent’s conversation")
            case .agents: Text("Shows the session’s agents")
            }
        }
    }

    var destination: Destination?
    /// The line as shown.
    var line: Text
    /// The line as VoiceOver says it: the state first, durations in full.
    var spoken: Text
    var signal: Signal? = .working

    func isVisible(following: Bool) -> Bool {
        following || signal == .needsYou
    }

    init?(board row: BoardRow?, live: Liveness?, threadLoaded: Bool = true) {
        guard let row, row.state == .working || row.state == .waiting,
              let reason = row.reason, let shown = row.secondLine() else { return nil }
        // The Board keeps the generation's last intent even after the call ends.
        switch (reason, live) {
        case (.intent, nil), (.quiet, nil), (.stuck, nil), (.working, nil):
            if threadLoaded { return nil }
        case (.intent, .intent), (.intent, .step), (.intent, .stuck), (.quiet, .stuck),
             (.intent, .waitingOnAgents), (.quiet, .waitingOnAgents), (.stuck, .waitingOnAgents), (.working, .waitingOnAgents),
             (.intent, .retrying), (.quiet, .retrying), (.jobIntent, .retrying), (.jobCommand, .retrying): return nil
        // The Board stops polling offscreen, but its silence can predate this connection.
        case (.stuck(let saved), .retrying(var retry)):
            retry.stuckFor = max(saved, retry.stuckFor ?? .zero)
            self = Self(.retrying(retry))
            return
        case (.quiet(let saved), .quiet(let elapsed)), (.stuck(let saved), .stuck(let elapsed)):
            if elapsed > saved { return nil }
        case (.runningSubagents, _): destination = .agents
        case (.quiet, let current?): destination = Self(current).destination
        default: break
        }
        signal = reason.asksForALook ? .needsYou : row.signal
        line = shown
        spoken = row.secondLine(spoken: true) ?? shown
    }

    init(_ liveness: Liveness) {
        switch liveness {
        case .intent(let intent, let rowKey):
            destination = .evidence(rowKey)
            line = Text(verbatim: intent)
            spoken = Text("Working: \(intent)", comment: "VoiceOver: a working session and what it set out to do.")
        case .retrying(let retry):
            let cause = Self.cause(retry.cause)
            let attempt = Self.attempt(retry)
            if let silence = retry.stuckFor {
                signal = .needsYou
                line = Text(
                    "Retrying · \(cause) · \(attempt) · no updates for \(SilenceWords.shown(silence))",
                    comment: "Liveness line: a model call is being retried and nothing has arrived for a long time. Placeholders: the cause, the attempt, a duration like 12m.")
                spoken = Text(
                    "Retrying, \(cause), \(attempt). No updates for \(SilenceWords.spoken(silence)).",
                    comment: "VoiceOver for the same line. The last placeholder is a duration in full.")
            } else {
                line = Text(
                    "Retrying · \(cause) · \(attempt)",
                    comment: "Liveness line: a model call is being retried. Placeholders: the cause, the attempt.")
                spoken = Text("Retrying, \(cause), \(attempt).", comment: "VoiceOver for the same line.")
            }
        case .stuck(let silence):
            signal = .needsYou
            line = Text(
                "May be stuck · no updates for \(SilenceWords.shown(silence))",
                comment: "Liveness line: nothing has arrived for a long time. The placeholder is a duration like 12m.")
            spoken = Text(
                "May be stuck. No updates for \(SilenceWords.spoken(silence)).",
                comment: "VoiceOver for the same line. The placeholder is a duration in full.")
        case .waitingOnAgents(let count):
            destination = .agents
            line = Text(
                "Waiting on ^[\(count) agent](inflect: true)",
                comment: "Liveness line: the session waits on agents it started.")
            spoken = line
        case .step(let step, _):
            if case .tool(_, let rowKey) = step { destination = .evidence(rowKey) }
            let doing = Self.doing(step)
            line = Text("Working · \(doing)", comment: "Liveness line. The placeholder says what, such as reading retry.go.")
            spoken = Text("Working, \(doing)", comment: "VoiceOver for the same line.")
        case .quiet(let silence):
            line = Text(
                "Quiet for \(SilenceWords.shown(silence))",
                comment: "Liveness line: the session works and nothing has arrived for a while. The placeholder is a duration like 40s.")
            spoken = Text(
                "Working. Quiet for \(SilenceWords.spoken(silence)).",
                comment: "VoiceOver for the same line. The placeholder is a duration in full.")
        case .working:
            line = Text("Working", comment: "Liveness line: the agent is working, with nothing more to say.")
            spoken = line
        }
    }

    private static func cause(_ cause: Liveness.Retry.Cause) -> Text {
        switch cause {
        case .rateLimited: Text("rate limited", comment: "Why a model call is retried, inside a longer line.")
        case .providerError: Text("provider error", comment: "Why a model call is retried, inside a longer line.")
        }
    }

    private static func attempt(_ retry: Liveness.Retry) -> Text {
        if let cap = retry.attemptCap {
            return Text(
                "attempt \(retry.attempt) of \(cap)", comment: "Which retry this is, of how many, inside a longer line.")
        }
        return Text("attempt \(retry.attempt)", comment: "Which retry this is, inside a longer line.")
    }

    /// What the step in progress is doing, as the end of "Working · …".
    private static func doing(_ step: LiveStep) -> Text {
        switch step {
        case .thinking:
            return Text("thinking", comment: "What a working agent is doing, after \"Working ·\".")
        case .writing:
            return Text("writing a reply", comment: "What a working agent is doing, after \"Working ·\".")
        case .tool(let summary, _):
            return tool(summary)
        }
    }

    private static func tool(_ summary: ToolSummary?) -> Text {
        let comment: StaticString = "What a working agent is doing, after \"Working ·\"."
        switch summary {
        case .readFile(let path, _):
            if let name = fileName(path) { return Text("reading \(mono(name))", comment: comment) }
            return Text("reading a file", comment: comment)
        case .grep(let pattern, _, _, _):
            if let pattern { return Text("searching for \(mono(pattern))", comment: comment) }
            return Text("searching", comment: comment)
        case .glob, .listDir:
            return Text("looking through files", comment: comment)
        case .editFile(let path, _), .writeFile(let path):
            if let name = fileName(path) { return Text("editing \(mono(name))", comment: comment) }
            return Text("editing a file", comment: comment)
        case .applyPatch(let files, _):
            if files.count == 1, let name = fileName(files[0]) { return Text("editing \(mono(name))", comment: comment) }
            return Text("editing files", comment: comment)
        case .shell(let command):
            if let command { return Text("running \(mono(command))", comment: comment) }
            return Text("running a command", comment: comment)
        case .webFetch(let url, _):
            if let host = url.flatMap({ URL(string: $0)?.host() }) { return Text("fetching \(mono(host))", comment: comment) }
            return Text("fetching a page", comment: comment)
        case .webSearch:
            return Text("searching the web", comment: comment)
        case .useSkill(let name):
            if let name { return Text("using \(name)", comment: comment) }
            return Text("using a skill", comment: comment)
        case .taskList:
            return Text("updating its tasks", comment: comment)
        case .askUser:
            return Text("asking you a question", comment: comment)
        case .jobStatus, .jobList, .jobWatch, .job:
            return Text("checking on a job", comment: comment)
        case .jobStop:
            return Text("stopping a job", comment: comment)
        case .delegate(let intent, _):
            if let intent { return Text(verbatim: intent) }
            return Text("starting an agent", comment: comment)
        case .message(let to):
            if let to { return Text("messaging \(to)", comment: comment) }
            return Text("sending a message", comment: comment)
        case .mcp(let name):
            return Text("using \(name.tool)", comment: comment)
        case .other(let toolName):
            return Text("using \(toolNameWords(toolName))", comment: comment)
        case .housekeeping(let action, _):
            return Text(action.words.running)
        case nil:
            return Text("running a tool", comment: comment)
        }
    }

    private static func fileName(_ path: String?) -> String? {
        guard let path, !path.isEmpty else { return nil }
        let name = (path as NSString).lastPathComponent
        return name.isEmpty ? path : name
    }

    /// A path, a pattern or a command, set in SF Mono inside the line.
    private static func mono(_ value: String) -> Text {
        Text(verbatim: value).font(.system(.footnote, design: .monospaced))
    }
}

/// A silence in words: whole seconds under a minute and whole minutes
/// after, which is the grid `LivenessFacts.nextChange(after:)` wakes on.
enum SilenceWords {
    static func shown(_ silence: Duration) -> String {
        format(silence, width: .narrow)
    }

    static func spoken(_ silence: Duration) -> String {
        format(silence, width: .wide)
    }

    private static func format(_ silence: Duration, width: Duration.UnitsFormatStyle.UnitWidth) -> String {
        let seconds = max(0, silence.components.seconds)
        if silence < LivenessFacts.secondsShownFor {
            return Duration.seconds(seconds).formatted(.units(allowed: [.seconds], width: width))
        }
        return Duration.seconds(seconds - seconds % 60)
            .formatted(.units(allowed: [.hours, .minutes], width: width, maximumUnitCount: 2))
    }
}
