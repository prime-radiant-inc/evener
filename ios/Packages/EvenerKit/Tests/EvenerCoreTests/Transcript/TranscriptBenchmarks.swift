import AppWireTypes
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
    static let denseFindPhrase = "The request needs a response from the server before proceeding. "

    @Test func longTranscriptWithAStreamingLastTurn() throws {
        let corpus = try BenchmarkCorpus(turns: Self.turnCount)
        measure("uncached", corpus) { TranscriptRows.timeline(turns: $0) }
        let cache = TranscriptTimelineCache()
        measure("cached", corpus) { cache.timeline(turns: $0) }
    }

    @Test @MainActor func denseFind() async throws {
        let text = String(repeating: Self.denseFindPhrase, count: 8)
        let clock = ContinuousClock()
        for query in ["z", "the", "e"] {
            var hits = 0
            let elapsed = clock.measure {
                for index in 0..<64 {
                    hits += TranscriptMatch.occurrences(of: query, in: text, block: "block-\(index)").count
                }
            }
            print("BENCHMARK find occurrences \(query): \(hits) hits, \(elapsed)")
        }

        let wire = try BoardHarness()
        let storage = InMemoryPersistence()
        let hub = HubScope(
            hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
            settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(Kit.ref)
        defer { handle.release(); hub.shutDown() }
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try frame.params(as: ThreadReadParams.self)
        let items = (0..<64).map { ordinal in
            Kit.item("dense", UInt(ordinal)) {
                $0.type = "userMessage"
                $0.text = text
            }
        }
        wire.reply(frame, Kit.read([Kit.turn("dense", 31, items)], requestGeneration: params.requestGeneration))
        try await settled("the dense transcript is arranged") { handle.scope.presentation.isReady }
        let presentation = handle.scope.presentation
        presentation.beginFind()
        for query in ["z", "the", "e"] {
            let start = clock.now
            let call = clock.measure { presentation.setFindQuery(query, near: nil) }
            let immediate = presentation.find?.results.count ?? -1
            let expected = query == "e" ? 7168 : query == "the" ? 1024 : 0
            try await settled("the \(query) search lands") {
                presentation.find?.results.count == expected && !presentation.findPending
                    && !presentation.findSearching
            }
            let total = start.duration(to: clock.now)
            print(
                "BENCHMARK find presentation \(query): immediate \(immediate) of \(expected) hits, "
                    + "setFindQuery \(call), total \(total)")
        }
    }

    /// Times each frame's rows (`timeline` then `session`) and the check a
    /// view makes of whether they changed since the last frame.
    private func measure(_ name: String, _ corpus: BenchmarkCorpus, timeline: ([TurnModel]) -> [TranscriptRow]) {
        let clock = ContinuousClock()
        var project: [Duration] = []
        var compare: [Duration] = []
        var previous: [TranscriptRow] = []
        for frame in 0..<Self.frames {
            let turns = corpus.turns(streamed: frame)
            var rows: [TranscriptRow] = []
            project.append(clock.measure {
                rows = TranscriptRows.session(timeline(turns))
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
