import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import Observation
import Synchronization
import Testing

/// A scripted hub for the New session form whose answers the test gives one
/// at a time, so a test controls the order replies land in.
@MainActor
@Observable
final class LaunchHub {
    /// One request the form sent and the hub has not answered.
    struct Request {
        let frame: SentFrame
        let socket: ScriptedTransport

        var method: String { frame.method ?? "" }
        /// The method an `evener/host/request` carries; nil for a plain call.
        var forwarded: String? {
            method == "evener/host/request" ? frame.object["params"]?["method"]?.stringValue : nil
        }
        /// The params the hub's handler would see: a forwarded call's own.
        var handlerParams: JSONValue {
            forwarded == nil ? frame.object["params"] ?? .null : frame.object["params"]?["params"] ?? .null
        }
        var host: String? { frame.object["params"]?["host"]?.stringValue }

        func params<P: Decodable>(as type: P.Type) throws -> P {
            try handlerParams.decode(P.self)
        }
    }

    private(set) var pending: [Request] = []
    private(set) var sent: [Request] = []

    @ObservationIgnored let clock = ManualClock()
    @ObservationIgnored let session: HubSession
    @ObservationIgnored private let scripted: ScriptedHub
    @ObservationIgnored private let autoMethods: Set<String>
    @ObservationIgnored private var follower: Task<Void, Never>?

    /// A hub whose handshake declares `features` and that answers the
    /// methods in `auto` at once, by method name.
    init(features: String = "{}", auto: [String: String] = [:]) throws {
        let auto = auto.merging(["thread/unsubscribe": "{}"]) { mine, _ in mine }
        scripted = scriptedHub(initialize: initializeAnswer(features: features), results: auto)
        autoMethods = Set(auto.keys)
        session = try HubSession(
            hub: savedHub(),
            client: ClientInfo(name: "evener-ios", version: "0.1.0"),
            dial: scripted.dialer,
            http: RecordingHTTPClient(),
            clock: clock
        )
    }

    /// Connects and waits for the first handshake.
    func connect() async {
        if follower == nil {
            follower = Task { [weak self] in await self?.followConnections() }
        }
        await session.start()
        await eventually { self.session.generation >= 1 }
    }

    /// Drops the socket from the hub's side and reconnects, for a new
    /// generation.
    func reconnect() async throws {
        let before = session.generation
        try #require(scriptedSockets.last).dropFromHub()
        await eventually {
            if case .waitingToRetry = self.session.connectionState { return true }
            return self.session.generation > before
        }
        await session.resume()
        await eventually { self.session.generation > before }
    }

    func shutDown() async {
        await session.close()
        follower?.cancel()
    }

    private var scriptedSockets: [ScriptedTransport] { scripted.acceptedConnections }

    /// The socket the session dialed last.
    var newestSocket: ScriptedTransport? { scriptedSockets.last }

    private func followConnections() async {
        while let socket = try? await scripted.nextConnection() {
            Task { [weak self] in
                while let text = await socket.nextSent() {
                    guard let frame = SentFrame(text), frame.id != nil, let method = frame.method,
                          method != "initialize", !(self?.autoMethods.contains(method) ?? true)
                    else { continue }
                    self?.record(Request(frame: frame, socket: socket))
                }
            }
        }
    }

    private func record(_ request: Request) {
        pending.append(request)
        sent.append(request)
    }

    /// The oldest unanswered request for `method` (and `forwarded`, for a
    /// forwarded call), waiting for the form to send it. Throws when the
    /// test's time limit ends the wait first, so only that test fails.
    func request(_ method: String, forwarded: String? = nil) async throws -> Request {
        let matches = { (request: Request) in request.method == method && request.forwarded == forwarded }
        await eventually { self.pending.contains(where: matches) }
        let index = try #require(pending.firstIndex(where: matches))
        return pending.remove(at: index)
    }

    func reply(_ request: Request, _ result: String) {
        request.socket.deliver(#"{"id":\#(request.frame.id!),"result":\#(result)}"#)
    }

    func fail(_ request: Request, code: Int = -32000, message: String = "refused", data: String? = nil) {
        let dataMember = data.map { #","data":\#($0)"# } ?? ""
        request.socket.deliver(
            #"{"id":\#(request.frame.id!),"error":{"code":\#(code),"message":"\#(message)"\#(dataMember)}}"#
        )
    }

    /// Answers the oldest request for `method` with `result`.
    func answer(_ method: String, forwarded: String? = nil, _ result: String) async throws {
        reply(try await request(method, forwarded: forwarded), result)
    }

    /// Every request sent so far for `method` (and `forwarded`).
    func sentCount(_ method: String, forwarded: String? = nil) -> Int {
        sent.filter { $0.method == method && $0.forwarded == forwarded }.count
    }

    /// Returns once every request the form had queued by now has reached
    /// the hub: a probe goes out on the same socket after them.
    func settle() async throws {
        for _ in 0..<3 { await Task.yield() }
        _ = try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "probe"))
        for _ in 0..<3 { await Task.yield() }
    }
}

/// The composer's encoding as far as these tests need it: the text as one
/// item when it has any, then the attachments.
@MainActor
func testFirstMessage(_ text: String, _ attachments: [InputItem]) -> [InputItem] {
    let textItems = text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? [] : [InputItem(type: "text", text: text)]
    return textItems + attachments
}

/// Persistence that fails on demand.
final class FlakyPersistence: Persistence {
    struct Failure: Error {}

    private let inner = InMemoryPersistence()
    private let failing = Mutex<(load: Bool, save: Bool, remove: Bool)>((false, false, false))
    private let refuseSave: @Sendable (any Encodable) -> Bool

    init(refuseSave: @escaping @Sendable (any Encodable) -> Bool = { _ in false }) {
        self.refuseSave = refuseSave
    }

    func failLoads(_ fail: Bool) { failing.withLock { $0.load = fail } }
    func failSaves(_ fail: Bool) { failing.withLock { $0.save = fail } }
    func failRemoves(_ fail: Bool) { failing.withLock { $0.remove = fail } }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        if failing.withLock({ $0.load }) { throw Failure() }
        return try inner.load(type, forKey: key)
    }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        if failing.withLock({ $0.save }) || refuseSave(value) { throw Failure() }
        try inner.save(value, forKey: key)
    }

    func remove(forKey key: String) throws {
        if failing.withLock({ $0.remove }) { throw Failure() }
        try inner.remove(forKey: key)
    }
}

/// A model with efforts low and high.
let modelA = ModelDescriptor(provider: "p", model: "a", reasoningEffortLevels: ["low", "high"])
let modelB = ModelDescriptor(provider: "q", model: "b")

func modelList(_ models: [ModelDescriptor], recent: [ModelDescriptor] = []) throws -> String {
    String(decoding: try JSONEncoder().encode(ModelListResponse(data: models, recent: recent)), as: UTF8.self)
}

func projectList(_ paths: [String]) -> String {
    let quoted = paths.map { "\"\($0)\"" }.joined(separator: ",")
    return #"{"data":[\#(quoted)]}"#
}

func startedThread(_ ref: String = "local:t") -> String {
    #"{"thread":{"id":"t","evener":{"ref":"\#(ref)"}},"turn":{"id":"turn_1"}}"#
}

let idempotentHub = #"{"threadStartIdempotency":true}"#
