import AppWireTypes
import Foundation

/// The recorded reference-client fixtures in
/// appwire-client/typescript/fixtures: line 1 is `{hydrate, ref}`, each later
/// line one notification.
struct RecordedThread {
    let name: String
    let ref: String
    let hydrate: ThreadReadResponse
    let notifications: [(method: String, params: JSONValue)]

    static func all() throws -> [RecordedThread] {
        try RepositoryFiles.files(in: "appwire-client/typescript/fixtures", endingWith: ".jsonl").map(load)
    }

    static func named(_ name: String) throws -> RecordedThread {
        try load(RepositoryFiles.url("appwire-client/typescript/fixtures/\(name).jsonl"))
    }

    private static func load(_ file: URL) throws -> RecordedThread {
        let lines = try String(contentsOf: file, encoding: .utf8).split(separator: "\n").map {
            try JSONDecoder().decode(JSONValue.self, from: Data($0.utf8))
        }
        guard let first = lines.first, let hydrate = first["hydrate"], let ref = first["ref"]?.stringValue else {
            throw FixtureError.malformed(file.lastPathComponent)
        }
        return RecordedThread(
            name: file.deletingPathExtension().lastPathComponent,
            ref: ref,
            hydrate: try decodeWire(hydrate),
            notifications: try lines.dropFirst().map { line in
                guard let method = line["method"]?.stringValue, let params = line["params"] else {
                    throw FixtureError.malformed(file.lastPathComponent)
                }
                return (method, params)
            }
        )
    }

    /// Every wire item the recording carries: the hydrate's turns, each
    /// history/updated's items, and each overlay/upserted's item, in order.
    func wireItems() throws -> [ThreadItem] {
        var items = hydrate.thread.turns.flatMap(\.items)
        for (method, params) in notifications {
            switch method {
            case "history/updated":
                items += try decodeWire(params, as: HistoryUpdatedParams.self).items
            case "overlay/upserted":
                items.append(try decodeWire(params, as: OverlayUpsertedParams.self).item.item)
            default:
                continue
            }
        }
        return items
    }
}

/// A wire thread recorded by the Go tests, appwire/testdata/<name>-thread.json.
func recordedGoThread(_ name: String) throws -> WireThread {
    try JSONDecoder().decode(WireThread.self, from: RepositoryFiles.data("appwire/testdata/\(name)-thread.json"))
}

func decodeWire<T: Decodable>(_ value: JSONValue, as type: T.Type = T.self) throws -> T {
    try JSONDecoder().decode(T.self, from: JSONEncoder().encode(value))
}

enum FixtureError: Error {
    case malformed(String)
}
