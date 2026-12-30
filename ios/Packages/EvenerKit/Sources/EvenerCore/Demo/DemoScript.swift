import AppWireTypes
import Foundation

/// One turn an agent plays out: what starts it, its rounds of prose and tool
/// calls, and how it ends.
struct DemoTurnScript {
    var input: DemoInput
    var rounds: [DemoRound]
    var ending: DemoEnding = .completed
}

enum DemoInput {
    /// The session starts the turn itself, as a goal continuation does.
    case none
    case user(String, images: [InputItem] = [], actor: SessionActor? = nil)
    case steering(String, kind: SteeringKind)
}

/// One model round: optional reasoning, prose, then tool calls.
struct DemoRound {
    /// Entries recorded as the round begins, each on its own: a steering
    /// notification or a system notice that arrived between rounds.
    var preface: [ThreadItem] = []
    var thinking: String?
    var prose: String?
    var tools: [DemoTool] = []
}

/// One tool call and what it produces.
struct DemoTool {
    var name: String
    /// The call's arguments as the model wrote them (`argumentsJson`).
    var arguments: String
    /// The model's stated intent, shown as the call's `description`.
    var intent: String
    var output: String = ""
    /// The images the call returned, as a hub records them once it ends.
    var outputImages: [OutputImage] = []
    var raw: JSONValue = .null
    var exitCode: Int?
    /// Set when the call fails; the item then carries `error` and no output.
    var error: String?
    /// The tool name a hub echoes as the call's target in its outline.
    var summaryTarget: String?
    /// A sandbox denial the person must approve before the call runs.
    var escalation: DemoEscalation?
    /// The question an `ask_user` call posts.
    var question: DemoQuestion?
    /// A background shell job the call starts.
    var job: DemoJobScript?
    /// What the call returns when the person denies its escalation.
    var deniedError = "The person denied this request."
    /// A call that has not returned: the hub records it as still in progress.
    var stillRunning = false
}

struct DemoEscalation {
    /// "file_tool" or "shell" (agent/sandbox/escalation.go:14-16).
    var kind: String
    var deniedPath: String = ""
    var command: String = ""
}

struct DemoQuestion {
    var header: String
    var question: String
    var options: [String]
    /// What each option means, by its place in `options`; a missing one is
    /// an option that explains itself.
    var details: [String] = []
    /// The person may choose several options (`multi_select`).
    var multiSelect = false
}

struct DemoJobScript {
    var command: String
    var intent: String
    var lines: [String]
    var interval: Duration
    var exitCode: Int
}

enum DemoEnding {
    case completed
    /// The turn ends waiting on the question its last `ask_user` call posted.
    case awaitingAnswer
    case failed(DemoFailure)
}

struct DemoFailure {
    var title: String
    var message: String
    var hint: String
    var provider: String
    var status: Int
}

/// The smallest steps a turn plays in, each after a delay.
enum DemoBeat {
    case beginTurn(DemoInput, clientMutationId: String)
    case beginRound(DemoRound)
    case prose(String)
    case recordAssistant
    case toolStart(Int)
    case escalate(Int)
    case toolOutput(Int, String)
    case toolEnd(Int)
    case recordResults
    case endRound
    case endTurn(DemoEnding)
}

/// A turn in progress: its beats, the next one, and when it is due.
struct DemoPlayback {
    var beats: [(delay: Duration, beat: DemoBeat)]
    var index = 0
    var nextDue: Duration
    /// The approval raised by the playing tool, distinct from other pending requests.
    var blockingApproval: (id: String, toolIndex: Int, denied: Bool)?
    var blocked: Bool { blockingApproval != nil }
    var round: DemoLiveRound?

    init(_ script: DemoTurnScript, clientMutationId: String = "", startingAt start: Duration) {
        beats = Self.beats(for: script, clientMutationId: clientMutationId)
        nextDue = start
    }

    var isFinished: Bool { index >= beats.count }

    /// Expands a script into beats paced like a real agent: prose arrives a
    /// few words at a time, tool output a line at a time.
    static func beats(for script: DemoTurnScript, clientMutationId: String) -> [(Duration, DemoBeat)] {
        var beats: [(Duration, DemoBeat)] = [(.zero, .beginTurn(script.input, clientMutationId: clientMutationId))]
        for round in script.rounds {
            beats.append((.milliseconds(1400), .beginRound(round)))
            for chunk in chunks(of: round.prose ?? "") {
                beats.append((.milliseconds(60), .prose(chunk)))
            }
            beats.append((.milliseconds(250), .recordAssistant))
            for (index, tool) in round.tools.enumerated() {
                beats.append((.milliseconds(350), .toolStart(index)))
                if tool.escalation != nil { beats.append((.milliseconds(300), .escalate(index))) }
                for line in lines(of: tool.output) {
                    beats.append((.milliseconds(180), .toolOutput(index, line)))
                }
                beats.append((.milliseconds(300), .toolEnd(index)))
            }
            beats.append((.milliseconds(200), .recordResults))
            beats.append((.milliseconds(100), .endRound))
        }
        beats.append((.milliseconds(500), .endTurn(script.ending)))
        return beats
    }

    /// Splits prose into chunks of a few words, keeping every character.
    static func chunks(of text: String) -> [String] {
        var chunks: [String] = []
        var current = ""
        for character in text {
            current.append(character)
            if current.count >= 18, character == " " || character == "\n" {
                chunks.append(current)
                current = ""
            }
        }
        if !current.isEmpty { chunks.append(current) }
        return chunks
    }

    static func lines(of text: String) -> [String] {
        var lines: [String] = []
        var current = ""
        for character in text {
            current.append(character)
            if character == "\n" {
                lines.append(current)
                current = ""
            }
        }
        if !current.isEmpty { lines.append(current) }
        return lines
    }
}

/// The round a playing turn is in.
struct DemoLiveRound {
    let round: DemoRound
    let roundID: String
    var streamText = ""
    var proseKey: String?
    var toolKeys: [String] = []
    var toolOutput: [String] = []
}
