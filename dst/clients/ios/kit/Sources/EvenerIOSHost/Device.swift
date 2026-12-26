import AppWire
import EvenerCore
import Foundation
import Glibc
import HubPairing

// The phone under one running app: its clock, radio, Keychain, user defaults
// and disk. Everything the app does to the outside world leaves through here
// as an effect, and everything the simulator does to the app arrives here.
//
// The host runs on one thread, which is what the unchecked conformances rest
// on.

/// What a phone keeps while the app is not running.
final class Profile {
    let folder: String
    var keychain: [SavedHub] = []
    var defaults: [String: String] = [:]
    var fault = StorageFault.none
    /// How many writes still succeed before the fault applies.
    var writesBeforeFault = 0
    /// Whether the fault has refused something.
    var struck = false
    /// The app instance that has this storage open.
    var owner: Device?

    init(folder: String) {
        self.folder = folder
    }
}

enum StorageFault: String {
    case none
    /// Every write and removal fails until the fault is cleared.
    case quota
    /// The next write fails, and only that one.
    case abortNext = "abort-next-tx"
}

final class Device: @unchecked Sendable {
    let id: String
    let boot: Int
    let profile: Profile
    /// Where this app instance sees its files. It moves back to the
    /// profile's folder when the app dies, so nothing the dead instance
    /// still does can reach what survives it.
    let root: String
    private let started: Int
    /// Microseconds since 1970.
    private(set) var time: Int

    private(set) var alive = true
    private(set) var offline = false
    var frozen = false {
        didSet {
            guard oldValue, !frozen else { return }
            let waiting = held
            held = []
            for event in waiting { event() }
        }
    }
    /// What arrived while the app was frozen.
    private var held: [() -> Void] = []

    private struct Timer {
        let id: Int
        let due: Int
        let fire: () -> Void
    }
    private var timers: [Timer] = []
    private var serial = 0
    private var sockets: [String: Socket] = [:]
    private var requests: [String: Request] = [:]

    /// Dies after this many more changes to the disk have landed.
    var writesBeforeCrash: Int?
    private let emitted: (JSON) -> Void

    init(id: String, boot: Int, profile: Profile, root: String, now: Int, emitted: @escaping (JSON) -> Void) {
        self.id = id
        self.boot = boot
        self.profile = profile
        self.root = root
        time = now
        started = now
        self.emitted = emitted
        profile.owner = self
        if Glibc.rename(profile.folder, root) != 0 { mkdir(root, 0o700) }
    }

    fileprivate func nextSerial() -> Int {
        serial += 1
        return serial
    }

    fileprivate func emit(_ effect: JSON) {
        if alive { emitted(effect) }
    }

    /// The app is gone. What it wrote is the profile's again; its waits are
    /// cancelled so its tasks can end, and nothing they do is seen.
    func die() {
        guard alive else { return }
        alive = false
        frozen = false
        profile.owner = nil
        _ = Glibc.rename(root, profile.folder)
        cancelWaits()
    }

    /// Ends every wait a dead app's tasks are still in.
    func cancelWaits() {
        let timers = timers, sockets = sockets.values.sorted { $0.serial < $1.serial }
        let requests = requests.values.sorted { $0.serial < $1.serial }
        self.timers = []
        self.sockets = [:]
        self.requests = [:]
        held = []
        for timer in timers { timer.fire() }
        for socket in sockets { socket.lost(status: nil) }
        for request in requests { request.finish(.failure(.unreachable)) }
    }

    // MARK: Time

    /// Moves the clock. Time never runs back.
    func advance(to next: Int) {
        time = max(time, next)
    }

    /// Fires every timer due at the current time. Returns whether any was.
    func fireDueTimers() -> Bool {
        guard !frozen else { return false }
        let due = timers.filter { $0.due <= time }.sorted { ($0.due, $0.id) < ($1.due, $1.id) }
        guard !due.isEmpty else { return false }
        timers.removeAll { $0.due <= time }
        for timer in due { timer.fire() }
        return true
    }

    var nextTimer: Int? { frozen ? nil : timers.map(\.due).min() }

    /// Runs `fire` at `due`, or at once when that has passed.
    @discardableResult
    func at(_ due: Int, _ fire: @escaping () -> Void) -> Int {
        let id = nextSerial()
        timers.append(Timer(id: id, due: due, fire: fire))
        return id
    }

    func cancelTimer(_ id: Int) {
        timers.removeAll { $0.id == id }
    }

    // MARK: Disk

    func admitsChange(to path: String) throws -> Bool {
        guard alive else { return false }
        switch profile.fault {
        case .none: break
        case _ where profile.writesBeforeFault > 0: profile.writesBeforeFault -= 1
        case .quota:
            profile.struck = true
            throw CocoaError(.fileWriteOutOfSpace)
        case .abortNext:
            profile.struck = true
            profile.fault = .none
            throw CocoaError(.fileWriteUnknown)
        }
        if let left = writesBeforeCrash {
            if left == 0 {
                die()
                return false
            }
            writesBeforeCrash = left - 1
        }
        return true
    }

    // MARK: Radio

    /// Whether this app still knows the connection or request an event is for.
    func deliver(socketEvent event: String, conn: String, data: String?, status: Int?) -> Bool {
        guard let socket = sockets[conn] else { return false }
        whenAwake {
            switch event {
            case "open": socket.opened()
            case "message": socket.received(Data((data ?? "").utf8))
            default:
                self.sockets[conn] = nil
                socket.lost(status: status)
            }
        }
        return true
    }

    func deliver(response: Result<Response, HubHTTPError>, req: String) -> Bool {
        guard let request = requests.removeValue(forKey: req) else { return false }
        whenAwake { request.finish(response) }
        return true
    }

    func setOffline(_ offline: Bool) {
        self.offline = offline
        guard offline else { return }
        let open = sockets.values.sorted { $0.serial < $1.serial }
        let out = requests.values.sorted { $0.serial < $1.serial }
        sockets = [:]
        requests = [:]
        for socket in open {
            emit(["t": "ws.close", "conn": .string(socket.conn), "code": .int(1006), "reason": "offline"])
            whenAwake { socket.lost(status: nil) }
        }
        for request in out {
            emit(["t": "http.abort", "req": .string(request.req)])
            whenAwake { request.finish(.failure(.unreachable)) }
        }
    }

    private func whenAwake(_ event: @escaping () -> Void) {
        if frozen { held.append(event) } else { event() }
    }

    func dialer(for hub: SavedHub) throws -> WireDialer {
        let endpoint = try URLSessionWireTransport.dialedEndpoint(forOrigin: hub.origin.root)
        return { try await self.dial(endpoint, token: hub.token) }
    }

    private func dial(_ endpoint: URL, token: String) async throws -> any WireTransport {
        guard alive, !offline else { throw URLError(.notConnectedToInternet) }
        try Task.checkCancellation()
        let socket = Socket(device: self, serial: nextSerial())
        sockets[socket.conn] = socket
        emit([
            "t": "ws.connect", "conn": .string(socket.conn), "url": .string(endpoint.absoluteString), "protocols": [],
            "token": .string(token),
        ])
        do {
            try await socket.waitForOpen()
        } catch {
            await socket.close()
            throw error
        }
        return socket
    }

    fileprivate func closed(_ socket: Socket) {
        guard sockets.removeValue(forKey: socket.conn) != nil else { return }
        emit(["t": "ws.close", "conn": .string(socket.conn), "code": .int(1000), "reason": ""])
    }

    fileprivate func abandoned(_ request: Request) {
        guard requests.removeValue(forKey: request.req) != nil else { return }
        emit(["t": "http.abort", "req": .string(request.req)])
        request.finish(.failure(.unreachable))
    }
}

// MARK: The clock

extension Device: SessionClock {
    func now() -> Duration { .microseconds(time - started) }

    func wallTime() -> Date { Date(timeIntervalSince1970: Double(time) / 1_000_000) }

    func sleep(until deadline: Duration) async throws {
        try Task.checkCancellation()
        let (seconds, attoseconds) = deadline.components
        // Rounded up to the simulator's microseconds: never early.
        let due = started + Int(seconds) * 1_000_000 + Int((attoseconds + 999_999_999_999) / 1_000_000_000_000)
        guard due > time else {
            await Task.yield()
            return
        }
        let wait = Wait()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                guard alive, !wait.cancelled else {
                    continuation.resume(throwing: CancellationError())
                    return
                }
                wait.continuation = continuation
                wait.timer = at(due) { [self] in
                    wait.end(alive ? .success(()) : .failure(CancellationError()))
                }
            }
        } onCancel: {
            wait.cancelled = true
            if let timer = wait.timer { self.cancelTimer(timer) }
            wait.end(.failure(CancellationError()))
        }
    }

    private final class Wait: @unchecked Sendable {
        var continuation: CheckedContinuation<Void, any Error>?
        var timer: Int?
        var cancelled = false

        func end(_ result: Result<Void, any Error>) {
            let continuation = continuation
            self.continuation = nil
            continuation?.resume(with: result)
        }
    }
}

// MARK: The WebSocket

/// Stands in for `URLSessionWireTransport`: the same promises to the
/// connection above it, with the frames carried by the simulator.
private final class Socket: WireTransport, @unchecked Sendable {
    let serial: Int
    let conn: String
    private let device: Device
    private var open = false
    private var ended: (any Error)?
    private var opener: CheckedContinuation<Void, any Error>?
    private var frames: [Data] = []
    private var reader: CheckedContinuation<Data, any Error>?

    init(device: Device, serial: Int) {
        self.device = device
        self.serial = serial
        conn = "\(device.boot).\(serial)"
    }

    func waitForOpen() async throws {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                if let ended { continuation.resume(throwing: ended) } else { opener = continuation }
            }
        } onCancel: {
            self.device.closed(self)
            self.lost(status: nil)
        }
    }

    func opened() {
        open = true
        let opener = opener
        self.opener = nil
        opener?.resume()
    }

    func received(_ frame: Data) {
        if let reader {
            self.reader = nil
            reader.resume(returning: frame)
        } else {
            frames.append(frame)
        }
    }

    /// The connection is gone. Frames that came before it went are still read.
    func lost(status: Int?) {
        guard ended == nil else { return }
        let error: any Error = status == 401 ? WireTransportError.unauthorized : WireTransportError.closed
        ended = error
        let opener = opener, reader = reader
        self.opener = nil
        self.reader = nil
        opener?.resume(throwing: error)
        reader?.resume(throwing: error)
    }

    func send(_ frame: Data) async throws {
        guard ended == nil else { throw WireTransportError.closed }
        device.emit(["t": "ws.send", "conn": .string(conn), "data": .string(String(decoding: frame, as: UTF8.self))])
    }

    func receive() async throws -> Data {
        if !frames.isEmpty { return frames.removeFirst() }
        if let ended { throw ended }
        return try await withCheckedThrowingContinuation { reader = $0 }
    }

    func close() async {
        device.closed(self)
        frames = []
        lost(status: nil)
    }
}

// MARK: HTTP

struct Response {
    var status: Int
    var headers: [String: String]
    var body: Data
}

private final class Request: @unchecked Sendable {
    let serial: Int
    let req: String
    var continuation: CheckedContinuation<Result<Response, HubHTTPError>, Never>?
    var timer: Int?

    init(device: Device, serial: Int) {
        self.serial = serial
        req = "\(device.boot).\(serial)"
    }

    func finish(_ result: Result<Response, HubHTTPError>) {
        let continuation = continuation
        self.continuation = nil
        continuation?.resume(returning: result)
    }
}

/// Stands in for `URLSessionHubHTTPClient`, with its ten second bound on the
/// whole exchange and its reading of the reply.
extension Device: HubHTTPClient {
    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        guard alive, !offline, !Task.isCancelled else { throw .unreachable }
        let out = Request(device: self, serial: nextSerial())
        let result = await reply(to: request, out)
        if let timer = out.timer { cancelTimer(timer) }
        let response = try result.get()
        guard (200..<300).contains(response.status) else { return HubHTTPResponse(status: response.status, body: Data()) }
        guard response.body.count <= responseLimit else { throw .responseTooLarge }
        let type = response.headers["content-type"]?.split(separator: ";").first
            .map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
        return HubHTTPResponse(
            status: response.status, body: response.body, mediaType: type,
            truncated: response.headers["x-doc-truncated"] == "true",
            documentSize: response.headers["x-doc-total-size"].flatMap { Int64($0) })
    }

    private func reply(to request: HubHTTPRequest, _ out: Request) async -> Result<Response, HubHTTPError> {
        let headers = request.headers.sorted { $0.key < $1.key }.map { ($0.key, JSON.string($0.value)) }
        return await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<Result<Response, HubHTTPError>, Never>) in
                out.continuation = continuation
                requests[out.req] = out
                out.timer = at(time + 10_000_000) { [self] in abandoned(out) }
                emit([
                    "t": "http", "req": .string(out.req), "method": .string(request.method.rawValue),
                    "url": .string(request.url.absoluteString), "headers": .object(headers),
                    "body": .string(request.body?.base64EncodedString() ?? ""),
                ])
            }
        } onCancel: {
            self.abandoned(out)
        }
    }
}

// MARK: The Keychain and user defaults

extension Device: HubCredentialStore {
    // A dead app's Keychain holds nothing, so what is left of the app lets
    // go of its hub.
    func hubs() async throws(HubCredentialStoreError) -> [SavedHub] { alive ? profile.keychain : [] }

    func save(_ hub: SavedHub) async throws(HubCredentialStoreError) {
        guard alive else { return }
        if let index = profile.keychain.firstIndex(where: { $0.id == hub.id }) {
            profile.keychain[index] = hub
        } else {
            profile.keychain.append(hub)
        }
    }

    func rename(_ id: UUID, to name: String) async throws(HubCredentialStoreError) -> SavedHub {
        guard let index = profile.keychain.firstIndex(where: { $0.id == id }) else { throw .notFound }
        let renamed = try SavedHub(id: id, name: name, credential: profile.keychain[index].credential)
        if alive { profile.keychain[index] = renamed }
        return renamed
    }

    func remove(_ id: UUID) async throws(HubCredentialStoreError) {
        if alive { profile.keychain.removeAll { $0.id == id } }
    }
}

extension Device: KeyValueStore {
    func string(forKey key: String) -> String? { profile.defaults[key] }

    func set(_ value: String?, forKey key: String) {
        if alive { profile.defaults[key] = value }
    }
}
