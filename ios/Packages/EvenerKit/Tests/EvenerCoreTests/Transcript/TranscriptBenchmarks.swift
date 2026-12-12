import Foundation
import Testing
@testable import EvenerCore

/// Wall-clock cost of one frame of a long conversation whose last turn is
/// streaming, printed for a person to read. They assert nothing and are
/// skipped unless `EVENER_TRANSCRIPT_BENCHMARKS=1` is set, because a time
/// depends on the machine and its load.
///
///     EVENER_TRANSCRIPT_BENCHMARKS=1 swift test --package-path ios/Packages/EvenerKit \
///         -c release --filter TranscriptBenchmarks
@Suite(.enabled(if: ProcessInfo.processInfo.environment["EVENER_TRANSCRIPT_BENCHMARKS"] == "1"), .serialized)
struct TranscriptBenchmarks {
    static let turnCount = 100
    static let frames = 15

    @Test func longTranscriptWithAStreamingLastTurn() throws {
        let corpus = try BenchmarkCorpus(turns: Self.turnCount)
        measure("uncached", corpus) { TranscriptRows.timeline(turns: $0) }
        let cache = TranscriptTimelineCache()
        measure("cached", corpus) { cache.timeline(turns: $0) }
    }

    /// Times each frame's rows (`timeline` then `session`) and the check a
    /// view makes of whether they changed since the last frame.
    private func measure(_ name: String, _ corpus: BenchmarkCorpus, timeline: ([TurnModel]) -> [TranscriptRow]) {
        let calendar = Calendar(identifier: .gregorian)
        let clock = ContinuousClock()
        var project: [Duration] = []
        var compare: [Duration] = []
        var previous: [TranscriptRow] = []
        for frame in 0..<Self.frames {
            let turns = corpus.turns(streamed: frame)
            var rows: [TranscriptRow] = []
            project.append(clock.measure {
                rows = TranscriptRows.session(timeline(turns), turns: turns, calendar: calendar)
            })
            compare.append(clock.measure { _ = rows == previous })
            previous = rows
        }
        report(name, corpus: corpus, rows: previous.count, project: project, compare: compare)
    }

    private func report(_ name: String, corpus: BenchmarkCorpus, rows: Int, project: [Duration], compare: [Duration]) {
        // The first frame warms every cache; the rest are steady state.
        let steady = Array(project.dropFirst()).sorted()
        let equality = Array(compare.dropFirst()).sorted()
        print(
            "BENCHMARK transcript \(name): \(corpus.turnCount) turns, \(corpus.itemCount) items, \(rows) rows; "
                + "first frame \(project[0]), median frame \(steady[steady.count / 2]), "
                + "median equality check \(equality[equality.count / 2])"
        )
    }
}

/// A long conversation built from the Go-recorded fixtures: every turn has
/// a message, a thought, one call of every recorded tool, the recorded
/// steering notifications and a reply.
struct BenchmarkCorpus {
    let turnCount: Int
    private let settled: [TurnModel]
    private let lastTemplate: [ItemModel]

    var itemCount: Int { settled.reduce(0) { $0 + $1.items.count } + lastTemplate.count + 1 }

    init(turns: Int) throws {
        turnCount = turns
        let tools = try ToolWire.load().folded
        let notifications = try notificationWire().items.map { ItemModel(wire: $0.item) }
        let reply = String(repeating: "The change keeps **every** test green and the `drain` path simple. ", count: 30)
        func items(_ turnId: String) -> [ItemModel] {
            var items: [ItemModel] = []
            items.append(makeItem("\(turnId)-user", "userMessage", turnId: turnId, text: "Please fix the race in drain."))
            items.append(makeItem("\(turnId)-think", "reasoning", turnId: turnId, text: "Looking at the drain path."))
            for (index, tool) in tools.enumerated() {
                var step = tool
                step.id = "\(turnId)-tool-\(index)"
                step.turnId = turnId
                step.callId = tool.callId.map { "\(turnId)-\($0)" }
                items.append(step)
            }
            for (index, notification) in notifications.enumerated() {
                var steer = notification
                steer.id = "\(turnId)-steer-\(index)"
                steer.turnId = turnId
                items.append(steer)
            }
            items.append(makeItem("\(turnId)-reply", "agentMessage", turnId: turnId, text: reply))
            return items
        }
        settled = (0..<(turns - 1)).map { makeTurn(items("turn-\($0)"), id: "turn-\($0)") }
        lastTemplate = Array(items("turn-last").dropLast())
    }

    /// The conversation after `frame` streamed chunks of the last reply.
    func turns(streamed frame: Int) -> [TurnModel] {
        var reply = makeItem("turn-last-reply", "agentMessage", turnId: "turn-last", status: "inProgress")
        reply.pendingText = (0...frame).map { "chunk \($0) of the reply, " }
        return settled + [makeTurn(lastTemplate + [reply], id: "turn-last", status: "inProgress")]
    }
}
