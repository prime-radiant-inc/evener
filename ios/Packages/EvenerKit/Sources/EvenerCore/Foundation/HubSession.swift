import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Observation

extension InitializeResponse: HandshakeResult {}

/// One saved hub while the app talks to it: its AppWire connection, the
/// handshake's answer, and authenticated HTTP reads from the hub.
///
/// A session starts suspended. `start()` connects, and from then on the
/// connection keeps itself connected until `suspend()`, `close()`, or a
/// terminal refusal. Every successful handshake raises `generation`; the hub
/// forgets subscriptions across a reconnect, so stores reread and resubscribe
/// when it moves.
///
/// ## The hub's order
///
/// Everything the connection hears reaches the main actor through one queue
/// and one consumer, which finishes with each event before it takes the next:
/// a state change, a notification, or a call's answer. So, in the order the
/// hub sent them:
///
/// - `connectionState`, `generation` and `initializeResult` change;
/// - `listen(_:)` handlers run;
/// - the `apply` closure of `call(_:_:timeout:apply:)` runs.
///
/// A read whose result is applied in `apply` therefore lands after every
/// notification the hub sent before its answer and before every one it sent
/// after, as it does in the single-threaded reference client. Readiness is
/// the same ordered fact as the connected event: a listener hears
/// `.connected(generation:)` in the very turn `connectionState` turned ready
/// with that generation.
///
/// What runs later, at the main actor's leisure, carries no such promise: the
/// code after an `await` of either `call`, and readers of the
/// `notifications()` and `generations()` streams. They see events in order
/// among themselves, but not against each other.
///
/// Call `close()` when done with a session; dropping the last reference closes
/// it too.
@MainActor
@Observable
public final class HubSession {
    public let hub: SavedHub
    public let client: ClientInfo
    public let clock: any SessionClock

    /// The connection's state, as of the newest event this session has
    /// handled.
    public private(set) var connectionState: ConnectionState<InitializeResponse> = .suspended
    /// The newest successful handshake's answer. Kept while reconnecting, so
    /// features stay as the hub last declared them; nil before the first.
    public private(set) var initializeResult: InitializeResponse?
    /// Counts successful handshakes: 0 before the first, then the
    /// connection's generation. Only ever grows.
    public private(set) var generation = 0

    @ObservationIgnored private let connection: HubConnection<InitializeResponse>
    @ObservationIgnored private let inbox: ConnectionInbox<InitializeResponse>
    @ObservationIgnored private let http: any HubHTTPClient
    @ObservationIgnored private let dial: WireDialer
    @ObservationIgnored private let connectionClock: any ConnectionClock
    @ObservationIgnored private var consumer: Task<Void, Never>?
    @ObservationIgnored private var generationListeners: [Int: AsyncStream<Int>.Continuation] = [:]
    @ObservationIgnored private var nextListenerID = 0
    /// Calls whose answers have not come through the inbox yet, by the name
    /// each was begun under. Each entry applies the outcome and releases its
    /// caller.
    @ObservationIgnored private var outstanding: [Int: @MainActor (Result<any Sendable, any Error>) -> Void] = [:]
    @ObservationIgnored private var nextCall = 0
    @ObservationIgnored private var listeners: [(id: Int, handle: @MainActor (ConnectionEvent) -> Void)] = []
    @ObservationIgnored private var streams = ConnectionListeners()

    /// The navigation representation the Board reads (`representationVersion`).
    public static let navigationRepresentationVersion = 3

    /// A session that dials with `dial` and makes HTTP requests with `http`.
    /// Tests, previews, and demos pass a `ScriptedHub`'s dialer here.
    ///
    /// `connectionClock` times the connection's own work: its heartbeat, each
    /// call's deadline, and reconnect backoff. It defaults to `clock`. A test
    /// that moves `clock` by hand gives the connection another one, so the
    /// connection's sleepers are not on the timeline it is driving.
    public init(
        hub: SavedHub,
        client: ClientInfo,
        dial: @escaping WireDialer,
        http: any HubHTTPClient,
        clock: any SessionClock = SystemSessionClock(),
        connectionClock: (any ConnectionClock)? = nil
    ) throws {
        // Every real session passes this initializer, including AppModel's
        // explicit dialer and hubs saved by an earlier version, so the
        // credential's transport is checked before any socket exists.
        guard hub.origin.permitsCleartext else {
            throw InsecureHubTransportError(origin: hub.origin)
        }
        self.hub = hub
        self.client = client
        self.clock = clock
        self.http = http
        self.dial = dial
        self.connectionClock = connectionClock ?? clock
        let handshake = try Handshake(
            method: .initialize,
            params: InitializeParams(protocolVersion: WireProtocol.version, clientInfo: client),
            protocolVersion: WireProtocol.version
        )
        let inbox = ConnectionInbox<InitializeResponse>()
        self.inbox = inbox
        connection = HubConnection(handshake: handshake, dial: dial, clock: connectionClock ?? clock, inbox: inbox)
        // The one consumer of the inbox. It runs from the start, because a
        // call's outcome comes through it even before the first connection.
        // What it delivers drives the interface, whoever made the session.
        consumer = Task(priority: .userInitiated) { [weak self] in
            while let event = await inbox.next() {
                guard let self else { return }
                self.handle(event)
            }
        }
    }

    /// A session over a real WebSocket to the hub's origin, authenticated with
    /// the hub's token, and URLSession for HTTP.
    public convenience init(hub: SavedHub, client: ClientInfo) throws {
        try self.init(
            hub: hub,
            client: client,
            dial: URLSessionWireTransport.dialer(origin: hub.origin.root, token: hub.token),
            http: URLSessionHubHTTPClient()
        )
    }

    deinit {
        Task { [connection] in await connection.close() }
    }

    // MARK: Capabilities

    /// The features the hub declared in its newest handshake; none before the
    /// first.
    public var features: FeatureSet {
        initializeResult?.features ?? FeatureSet()
    }

    /// Whether the hub serves the Board's navigation reads: navigation
    /// envelope version 1 advertising the representation this app reads.
    public var servesNavigationReads: Bool {
        guard let navigation = initializeResult?.navigation else { return false }
        return navigation.version == 1 && navigation.readVersions.contains(Self.navigationRepresentationVersion)
    }

    // MARK: Lifecycle

    /// Connects.
    public func start() async {
        await connection.resume()
    }

    /// Closes the socket for an app going to the background. Calls already
    /// sent fail; calls not yet sent wait, up to their timeouts, for `resume()`.
    public func suspend() async {
        await connection.suspend()
    }

    /// Connects again after `suspend()`, or at once when waiting to retry.
    /// Before `start()`, this starts the session.
    public func resume() async {
        await connection.resume()
    }

    /// A wedged daemon call can hold the primary socket. Recovery gets a
    /// separate handshake and socket, leaving every healthy subscription alone.
    func forceShutdown(_ ref: String, expectedDaemon: DaemonIdentity? = nil) async throws {
        let recovery = try HubSession(hub: hub, client: client, dial: dial, http: http,
            clock: clock, connectionClock: connectionClock)
        await recovery.start()
        do {
            _ = try await recovery.call(.evenerThreadForceStop, ThreadForceStopParams(ref: ref, expectedDaemon: expectedDaemon))
        } catch {
            await recovery.close()
            throw error
        }
        await recovery.close()
    }

    public func resumeForSend(_ ref: String, whileRequested: @MainActor () -> Bool) async throws -> WireThread {
        try await connection.refreshForRecovery()
        let read = try await call(.threadRead, ThreadReadParams(ref: ref))
        guard whileRequested() else { throw CancellationError() }
        guard read.thread.evener.resumeRequired else { return read.thread }
        let thread = read.thread
        guard thread.status.type != ThreadStatusValue.restartRequired,
              thread.evener.mutationStateAuthoritative || thread.evener.parentRef.isEmpty
                || thread.status.type == ThreadStatusValue.notLoaded else { return thread }
        return try await call(.threadResume, ThreadResumeParams(ref: ref)).thread
    }

    /// Closes the connection for good and ends every stream it handed out.
    /// Returns once everything the connection had still queued was handled,
    /// in order: the session is closed and every call has ended.
    public func close() async {
        await connection.close()
        await consumer?.value
    }

    // MARK: The ordered consumer

    /// Handles one event to completion. Nothing here suspends, which is what
    /// keeps the hub's order: the next event is not taken until every
    /// handler of this one has returned.
    private func handle(_ event: ConnectionInbox<InitializeResponse>.Event) {
        switch event {
        case .state(let state):
            apply(state)
        case .notification(let notification):
            announce(.notification(notification))
        case .missed:
            announce(.missed)
        case .answer(let call, let outcome):
            outstanding.removeValue(forKey: call)?(outcome)
        }
    }

    private func apply(_ state: ConnectionState<InitializeResponse>) {
        connectionState = state
        switch state {
        case .ready(let result, let readyGeneration):
            initializeResult = result
            generation = readyGeneration
            for listener in generationListeners.values { listener.yield(readyGeneration) }
            // Readiness and its announcement are this one event: whoever
            // hears `.connected` finds the session ready with its generation.
            announce(.connected(generation: readyGeneration))
        case .closed:
            for listener in generationListeners.values { listener.finish() }
            generationListeners.removeAll()
            listeners.removeAll()
            streams.finish()
        case .suspended, .connecting, .waitingToRetry, .unauthorized, .upgradeRequired, .hubIncompatible:
            break
        }
    }

    private func announce(_ event: ConnectionEvent) {
        for listener in listeners {
            // A handler another one removed earlier in this turn hears no more.
            guard listeners.contains(where: { $0.id == listener.id }) else { continue }
            listener.handle(event)
        }
        streams.broadcast(event)
    }

    // MARK: Generations

    /// The current generation when one has connected, then each new one. A
    /// slow reader skips to the newest. Ends when the session closes.
    public func generations() -> AsyncStream<Int> {
        let (stream, continuation) = AsyncStream.makeStream(of: Int.self, bufferingPolicy: .bufferingNewest(1))
        if generation > 0 { continuation.yield(generation) }
        if case .closed = connectionState {
            continuation.finish()
            return stream
        }
        let id = nextListenerID
        nextListenerID += 1
        generationListeners[id] = continuation
        continuation.onTermination = { [weak self] _ in
            Task { @MainActor in self?.generationListeners[id] = nil }
        }
        return stream
    }

    // MARK: Calls and notifications

    /// Sends `method` and returns its decoded result. A call made while not
    /// ready waits, up to `timeout`, for the connection. Throws
    /// `WireCallError` when the hub answers with an error and
    /// `HubConnectionError` when no answer arrives.
    ///
    /// The caller resumes when the main actor next gets to it, which can be
    /// after notifications the hub sent later than the answer were handled.
    /// A result that is applied to state those notifications also change
    /// goes through `call(_:_:timeout:apply:)` instead.
    public func call<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        timeout: Duration = HubConnection<InitializeResponse>.defaultTimeout
    ) async throws -> R {
        try await call(method, params, timeout: timeout, apply: { _ in })
    }

    /// Sends `method`, and when the hub answers, runs `apply` with the decoded
    /// result in the hub's order: after the handlers of every notification
    /// the hub sent before the answer, and before those of any it sent after.
    /// Then returns the same result. `apply` does not run when the call
    /// fails; the error is thrown as from `call(_:_:timeout:)`. A failure
    /// caused by the connection going away is thrown only after
    /// `connectionState` shows it gone.
    @discardableResult
    public func call<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        timeout: Duration = HubConnection<InitializeResponse>.defaultTimeout,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        nextCall += 1
        let call = nextCall
        let waiter = CallWaiter<R>()
        outstanding[call] = { outcome in
            // The connection decodes an answer as its own method's result
            // type, so the value under this call's name is an `R`.
            let outcome = outcome.map { $0 as! R }
            if case .success(let result) = outcome { apply(result) }
            waiter.finish(outcome)
        }
        do {
            try await connection.begin(call, method, params, timeout: timeout)
        } catch {
            outstanding[call] = nil
            throw error
        }
        return try await withTaskCancellationHandler {
            try await waiter.value()
        } onCancel: { [connection] in
            Task { await connection.cancel(call: call) }
        }
    }

    /// Calls `handler` with everything the connection hears, in the hub's
    /// order, each event to completion before the next: see "The hub's
    /// order" above. A handler added while the session is ready first hears
    /// `.connected` with the current generation, before this returns.
    /// `.missed` means notifications were dropped unread; reread what you
    /// show.
    ///
    /// Calling the returned function removes the handler; later calls do
    /// nothing. The session holds the handler until then or until it closes.
    public func listen(_ handler: @escaping @MainActor (ConnectionEvent) -> Void) -> @MainActor () -> Void {
        let id = nextListenerID
        nextListenerID += 1
        listeners.append((id, handler))
        if case .ready(_, let generation) = connectionState { handler(.connected(generation: generation)) }
        return { [weak self] in self?.listeners.removeAll { $0.id == id } }
    }

    /// A new stream of everything the connection hears, for one listener that
    /// reads at its own pace: in order, and each `.connected` only after
    /// `connectionState` turned ready with its generation, but with no
    /// promise against the results of this listener's own calls. A store
    /// that folds notifications into state its reads also write uses
    /// `listen(_:)` and `call(_:_:timeout:apply:)` instead.
    public func notifications() async -> AsyncStream<ConnectionEvent> {
        var joining: ConnectionEvent?
        if case .ready(_, let generation) = connectionState { joining = .connected(generation: generation) }
        return streams.join(first: joining)
    }

    // MARK: HTTP

    /// GETs `url`. The hub's token rides along only when `url` has exactly
    /// the hub's origin (scheme, host, and port) and no user info, so a link
    /// or image elsewhere never sees it.
    public func get(_ url: URL, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        var headers: [String: String] = [:]
        if !hub.token.isEmpty, isHubOrigin(url) {
            headers["Authorization"] = "Bearer \(hub.token)"
        }
        return try await http.send(HubHTTPRequest(method: .get, url: url, headers: headers), responseLimit: responseLimit)
    }

    /// GETs `path` on the hub with `query`, escaped as `HubOrigin.url(path:query:)`
    /// does, with the hub's token.
    public func get(
        path: String,
        query: [(name: String, value: String)] = [],
        responseLimit: Int
    ) async throws(HubHTTPError) -> HubHTTPResponse {
        try await get(hub.origin.url(path: path, query: query), responseLimit: responseLimit)
    }

    func isHubOrigin(_ url: URL) -> Bool {
        let origin = hub.origin
        guard url.scheme?.lowercased() == origin.scheme.rawValue, url.user == nil, url.password == nil,
            url.host(percentEncoded: false)?.lowercased() == origin.host
        else { return false }
        let defaultPort = origin.scheme == .https ? 443 : 80
        return (url.port ?? defaultPort) == Int(origin.port)
    }

    func download(path: String, query: [(name: String, value: String)], to destination: URL) async throws -> HubHTTPResponse {
        let url = hub.origin.url(path: path, query: query)
        let headers = hub.token.isEmpty ? [:] : ["Authorization": "Bearer \(hub.token)"]
        return try await http.download(HubHTTPRequest(method: .get, url: url, headers: headers), to: destination)
    }
}

/// Holds one call's outcome for its caller, whichever of the two gets there
/// first: the outcome comes through the inbox, the caller from the connection.
@MainActor
private final class CallWaiter<R: Sendable> {
    private var outcome: Result<R, any Error>?
    private var continuation: CheckedContinuation<R, any Error>?

    func finish(_ outcome: Result<R, any Error>) {
        if let continuation {
            self.continuation = nil
            continuation.resume(with: outcome)
        } else {
            self.outcome = outcome
        }
    }

    func value() async throws -> R {
        if let outcome { return try outcome.get() }
        return try await withCheckedThrowingContinuation { continuation = $0 }
    }
}
