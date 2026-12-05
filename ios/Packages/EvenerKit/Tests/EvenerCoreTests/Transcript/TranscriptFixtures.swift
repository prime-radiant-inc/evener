import AppWireTypes
import Foundation
@testable import EvenerCore

// The Go-recorded transcript fixtures under agent/testdata, read in place.
// Each is produced and re-verified by an agent test (TestToolCallWireFixtures,
// TestSteeringNotificationWireFixtures, TestSystemEventWireFixtures, ...).

/// agent/testdata/toolwire/calls.json: one call and its result per tool. The
/// subagentwire calls share its shape, less the cwd.
struct ToolWire {
    let cwd: String
    let items: [ThreadItem]

    static func load(path: String = "agent/testdata/toolwire/calls.json") throws -> ToolWire {
        let value = try JSONDecoder().decode(JSONValue.self, from: RepositoryFiles.data(path))
        guard let items = value["items"] else { throw FixtureError.malformed(path) }
        return ToolWire(cwd: value["cwd"]?.stringValue ?? "", items: try decodeWire(items))
    }

    /// The items as a client holds them: each call with its result folded in
    /// by call id. The fixture's turn hydrates without a snapshot, so the
    /// reference client folds calls and results the same way
    /// (turnHistoryMerge.ts mergeToolCallsByCallId); the result's tool fields
    /// win.
    var folded: [ItemModel] {
        let models = items.map { ItemModel(wire: $0) }
        var results: [String: ItemModel] = [:]
        for model in models where model.id.contains("tool_result") {
            if let callId = model.callId { results[callId] = model }
        }
        return models.compactMap { model in
            if model.id.contains("tool_result"), let callId = model.callId,
                models.contains(where: { $0.callId == callId && !$0.id.contains("tool_result") })
            {
                return nil
            }
            guard let callId = model.callId, let result = results[callId], !model.id.contains("tool_result") else {
                return model
            }
            var merged = model
            merged.output = result.output ?? model.output
            merged.error = result.error ?? model.error
            merged.prevalOnly = result.prevalOnly ?? model.prevalOnly
            merged.exitCode = result.exitCode ?? model.exitCode
            merged.completedAt = result.completedAt ?? model.completedAt
            merged.status = result.status ?? model.status
            merged.outputImages = result.outputImages ?? model.outputImages
            merged.raw = result.raw ?? model.raw
            return merged
        }
    }

    /// One settled step, call and result folded.
    func step(_ callId: String) throws -> ItemModel {
        guard let step = folded.first(where: { $0.callId == callId }) else { throw FixtureError.malformed(callId) }
        return step
    }
}

/// A fixture whose records are {case, note, item}.
struct CaseFixture {
    let items: [(name: String, item: ThreadItem)]

    static func load(_ path: String, key: String? = nil) throws -> CaseFixture {
        var value = try JSONDecoder().decode(JSONValue.self, from: RepositoryFiles.data(path))
        if let key { value = value[key] ?? .null }
        guard let records = value.arrayElements else { throw FixtureError.malformed(path) }
        return CaseFixture(
            items: try records.map { record in
                guard let name = record["case"]?.stringValue, let item = record["item"] else {
                    throw FixtureError.malformed(path)
                }
                return (name, try decodeWire(item))
            })
    }

    func item(_ name: String) throws -> ItemModel {
        guard let found = items.first(where: { $0.name == name }) else { throw FixtureError.malformed(name) }
        return ItemModel(wire: found.item)
    }
}

func notificationWire() throws -> CaseFixture {
    try CaseFixture.load("agent/testdata/notificationwire/steering.json")
}

func systemEventWire() throws -> CaseFixture {
    try CaseFixture.load("agent/testdata/systemeventwire/events.json", key: "items")
}

func systemEventWireTurn(_ key: String) throws -> TurnModel {
    let value = try JSONDecoder().decode(
        JSONValue.self, from: RepositoryFiles.data("agent/testdata/systemeventwire/events.json"))
    guard let turn = value[key] else { throw FixtureError.malformed(key) }
    return TurnModel(wire: try decodeWire(turn))
}

func memoryContextWire() throws -> CaseFixture {
    try CaseFixture.load("agent/testdata/memorycontextwire/events.json")
}

// MARK: - Hand-built items

func makeItem(
    _ id: String, _ type: String, turnId: String = "turn-1", text: String = "", status: String? = "completed",
    configure: (inout ItemModel) -> Void = { _ in }
) -> ItemModel {
    var item = ItemModel(id: id, turnId: turnId, type: type, text: text, textProvided: !text.isEmpty)
    item.status = status
    configure(&item)
    return item
}

func makeTurn(_ items: [ItemModel], id: String = "turn-1", status: String = "completed", error: TurnError? = nil)
    -> TurnModel
{
    var turn = TurnModel(id: id, status: status, items: items)
    turn.error = error
    return turn
}

func makeThread(_ turns: [TurnModel]) -> ThreadModel {
    var thread = ThreadModel(ref: "local:test", threadId: "thread-test", lastFrameAt: Date(timeIntervalSince1970: 0))
    thread.turns = turns
    return thread
}

func entries(_ turns: [TurnModel]) -> [ProjectedEntry] {
    projectTranscript(turns).flatMap(\.entries)
}

extension ProjectedEntry.Kind {
    var name: String {
        switch self {
        case .item: "item"
        case .intent: "intent"
        case .thinking(let live): live ? "thinking-live" : "thinking"
        case .critical(let redacted): redacted ? "critical-redacted" : "critical"
        }
    }
}
