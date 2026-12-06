import AppWireTypes
import Foundation

/// The part of the initialize result the connection itself checks.
public protocol HandshakeResult: Decodable, Sendable {
    var protocolVersion: String { get }
}

/// The initialize request a connection sends on every new socket, and the
/// protocol version the hub must answer with exactly.
public struct Handshake<Result: HandshakeResult>: Sendable {
    let method: String
    let params: Data
    let protocolVersion: String
    /// The initialized notification that follows an accepted initialize, with
    /// the empty params the reference client sends.
    let initialized: Data

    public init<Params>(method: WireMethod<Params, Result>, params: Params, protocolVersion: String) throws {
        self.method = method.name
        self.params = try WireEncoding.encode(params)
        self.protocolVersion = protocolVersion
        self.initialized = try WireEncoding.notification(
            WireNotification<NoParams>.initialized.name, params: WireEncoding.encode(NoParams()))
    }
}

public enum ConnectionState<InitializeResult: Sendable>: Sendable {
    /// Not connected and not trying to be: new, or the app is in the
    /// background. `resume()` connects.
    case suspended
    /// Dialing or running the handshake.
    case connecting
    /// Calls go straight out. `generation` counts successful handshakes and
    /// grows by one with each; subscriptions belong to one generation.
    case ready(InitializeResult, generation: Int)
    /// The last attempt failed or the socket dropped; another attempt is
    /// scheduled. `attempt` counts consecutive failures.
    case waitingToRetry(attempt: Int)
    /// Terminal: the hub refused the credentials.
    case unauthorized
    /// Terminal: the hub refused this app's protocol as too old.
    case upgradeRequired
    /// Terminal: the hub refused or answered the handshake with a protocol
    /// this app does not speak.
    case hubIncompatible
    /// Terminal: `close()` was called.
    case closed
}

extension ConnectionState: Equatable where InitializeResult: Equatable {}

/// Reconnect delays: doubling from 250 ms to a 5 s cap, with equal jitter so
/// clients dropped by the same outage spread out. A delay lands in
/// [full / 2, full]. Ported from the reference client's scheduleReconnect.
enum ReconnectBackoff {
    static let base: Duration = .milliseconds(250)
    static let cap: Duration = .seconds(5)

    static func delay(attempt: Int, random: Double) -> Duration {
        let full = min(base * (1 << min(attempt, 16)), cap)
        let half = full / 2
        return half + half * random
    }
}

/// One AppWire connection to a hub: the socket, the handshake, calls and
/// their answers, notifications, keepalive, and reconnecting.
///
/// A connection starts suspended; `resume()` connects. From then on it keeps
/// itself connected until `suspend()` or a terminal state, and nobody has to
/// ask it to retry. A request in flight when the socket drops fails with
/// `HubConnectionError.connectionLost` and is never resent, because only the
/// caller knows whether repeating it is safe. A call made while not ready
/// waits, up to its own timeout, for the connection to become ready.
///
/// Call `close()` when done with a connection: its socket tasks keep it alive
/// until then.
public actor HubConnection<InitializeResult: HandshakeResult> {
    public private(set) var state: ConnectionState<InitializeResult> = .suspended

    /// The reference client's heartbeat: ping after 20 s without any frame,
    /// and give the ping 10 s.
    static var heartbeatInterval: Duration { .seconds(20) }
    static var heartbeatTimeout: Duration { .seconds(10) }
    /// The reference client's default request timeout. It also bounds each
    /// connection attempt, opening the socket and the handshake together.
    public static var defaultTimeout: Duration { .seconds(30) }

    private let handshake: Handshake<InitializeResult>
    private let dial: WireDialer
    private let clock: any ConnectionClock
    private let random: @Sendable () -> Double
    /// Where every state change, every notification, and the outcome of
    /// every call begun with `begin` go, in the order they happened.
    private let inbox: ConnectionInbox<InitializeResult>?

    /// Where a call's outcome goes.
    private enum Completion {
        /// Back to the caller suspended in `request`.
        case caller(CheckedContinuation<WireFrame, any Error>)
        /// Into the inbox as `.answer(call:)`, decoded on the way.
        case inbox(call: Int, decode: @Sendable (WireFrame) throws -> any Sendable)
    }

    private struct PendingCall {
        let completion: Completion
        let timeout: Duration
        var sent: Bool
        var deadline: Task<Void, Never>?
    }

    private struct OutgoingFrame {
        let id: Int?
        let data: Data
    }

    private struct Socket {
        let serial: Int
        let transport: any WireTransport
        let outbox: AsyncStream<OutgoingFrame>.Continuation
        let reader: Task<Void, Never>
        let writer: Task<Void, Never>
    }

    private var nextRequestID = 1
    private var pending: [Int: PendingCall] = [:]
    /// Requests waiting for a ready connection, in the order they were made.
    private var unsent: [(id: Int, frame: Data)] = []
    private var socket: Socket?
    /// Identifies the current connection attempt; anything a retired attempt
    /// or socket reports after it was replaced is ignored.
    private var serial = 0
    private var generation = 0
    private var failedAttempts = 0
    private var lastFrameAt: Duration = .zero
    private var connectTask: Task<Void, Never>?
    /// Abandons the current attempt if it is still connecting at its deadline.
    private var attemptBound: Task<Void, Never>?
    /// Notifications the current socket delivered before the state turned
    /// ready, in arrival order. They go out right after `.connected`.
    private var earlyNotifications: [(method: String, frame: WireFrame)] = []
    /// Inbox calls a closing socket failed, waiting for the state change that
    /// follows in the same turn.
    private var failuresBehindNextState: [(call: Int, error: any Error)] = []
    private var retryTask: Task<Void, Never>?
    private var keepaliveTask: Task<Void, Never>?
    private var listeners = ConnectionListeners()
    private var stateListeners: [Int: AsyncStream<ConnectionState<InitializeResult>>.Continuation] = [:]
    private var nextStateListenerID = 0

    /// A connection that also reports to `inbox`, when given one: the one
    /// ordered account of what it hears, for the consumer that must apply
    /// answers and notifications in the hub's order.
    public init(
        handshake: Handshake<InitializeResult>,
        dial: @escaping WireDialer,
        clock: any ConnectionClock = ContinuousConnectionClock(),
        random: @escaping @Sendable () -> Double = { Double.random(in: 0..<1) },
        inbox: ConnectionInbox<InitializeResult>? = nil
    ) {
        self.handshake = handshake
        self.dial = dial
        self.clock = clock
        self.random = random
        self.inbox = inbox
    }

    // MARK: Calls

    /// Sends `method` and returns its decoded result. Throws `WireCallError`
    /// when the hub answers with an error, and `HubConnectionError` when no
    /// answer arrives.
    ///
    /// The caller resumes on its own path, in no promised order against the
    /// notifications around the answer. A caller that applies the result to
    /// state notifications also change uses `begin` and the inbox instead.
    public func call<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        timeout: Duration = defaultTimeout
    ) async throws -> R {
        let frame = try await request(method.name, params: WireEncoding.encode(params), timeout: timeout)
        return try Self.result(R.self, of: frame)
    }

    /// Sends `method` without waiting. The call's outcome arrives in the
    /// inbox as an `.answer` naming `call`, in the hub's order against the
    /// notifications around it, carrying the decoded `R` or the error that
    /// `call(_:_:timeout:)` would have thrown. `call` is the caller's own
    /// name for the request; it must not repeat while one is outstanding.
    ///
    /// Throws, and queues nothing, when the request can never be made: the
    /// connection is in a terminal state, the params do not encode, or the
    /// calling task is already cancelled.
    public func begin<P, R>(
        _ call: Int,
        _ method: WireMethod<P, R>,
        _ params: P,
        timeout: Duration = defaultTimeout
    ) throws {
        precondition(inbox != nil, "begin(_:_:_:timeout:) needs a connection made with an inbox")
        // A caller that gave up before asking must not have its request
        // reach the hub.
        try Task.checkCancellation()
        try enqueue(
            reserveRequest(),
            method.name,
            params: WireEncoding.encode(params),
            timeout: timeout,
            isHandshake: false,
            completion: .inbox(call: call, decode: { frame in try Self.result(R.self, of: frame) })
        )
    }

    /// Gives up on the call begun as `call`: its outcome arrives in the
    /// inbox as a `CancellationError`, unless its answer already has.
    public func cancel(call: Int) {
        let match = pending.first { _, pending in
            if case .inbox(let begun, _) = pending.completion { return begun == call }
            return false
        }
        if let match { finishCall(match.key, throwing: CancellationError()) }
    }

    private static func result<R: Decodable>(_ type: R.Type, of frame: WireFrame) throws -> R {
        if frame.hasValue(.error) {
            throw try frame.decode(WireCallError.self, from: .error)
        }
        return try frame.decode(R.self, from: .result)
    }

    private func request(
        _ method: String,
        params: Data,
        timeout: Duration,
        isHandshake: Bool = false
    ) async throws -> WireFrame {
        // The id is reserved before suspending so a cancellation can name it.
        let id = try reserveRequest()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<WireFrame, any Error>) in
                // A caller that gave up before asking must not have its
                // request reach the hub.
                if Task.isCancelled {
                    continuation.resume(throwing: CancellationError())
                    return
                }
                do {
                    try enqueue(
                        id, method, params: params, timeout: timeout, isHandshake: isHandshake,
                        completion: .caller(continuation))
                } catch {
                    continuation.resume(throwing: error)
                }
            }
        } onCancel: {
            Task { await self.finishCall(id, throwing: CancellationError()) }
        }
    }

    private func reserveRequest() throws -> Int {
        if let error = terminalError { throw error }
        let id = nextRequestID
        nextRequestID += 1
        return id
    }

    /// Records the call and sends its frame, now when ready and otherwise
    /// when the connection next is.
    private func enqueue(
        _ id: Int,
        _ method: String,
        params: Data,
        timeout: Duration,
        isHandshake: Bool,
        completion: Completion
    ) throws {
        let frame = try WireEncoding.request(id: id, method: method, params: params)
        pending[id] = PendingCall(completion: completion, timeout: timeout, sent: false)
        if isHandshake || isReady {
            transmit(id, frame)
        } else {
            unsent.append((id, frame))
            armDeadline(id)
        }
    }

    private var isReady: Bool {
        if case .ready = state { return true }
        return false
    }

    private var terminalError: HubConnectionError? {
        switch state {
        case .unauthorized: .unauthorized
        case .upgradeRequired: .upgradeRequired
        case .hubIncompatible: .hubIncompatible
        case .closed: .closed
        case .suspended, .connecting, .ready, .waitingToRetry: nil
        }
    }

    private func transmit(_ id: Int, _ frame: Data) {
        guard let socket else { return }
        pending[id]?.sent = true
        pending[id]?.deadline?.cancel()
        pending[id]?.deadline = nil
        socket.outbox.yield(OutgoingFrame(id: id, data: frame))
    }

    private func armDeadline(_ id: Int) {
        guard let call = pending[id] else { return }
        let deadline = clock.now() + call.timeout
        let error: HubConnectionError = call.sent ? .timedOut : .notConnected
        pending[id]?.deadline = Task { [clock] in
            do { try await clock.sleep(until: deadline) } catch { return }
            guard !Task.isCancelled else { return }
            self.finishCall(id, throwing: error)
        }
    }

    /// Ends the call with `error`. With `behindNextState`, an inbox call's
    /// failure waits for the state change the caller is about to make, so the
    /// inbox's consumer learns the connection went away before it learns
    /// what that cost.
    private func finishCall(_ id: Int, throwing error: any Error, behindNextState: Bool = false) {
        guard let call = pending.removeValue(forKey: id) else { return }
        unsent.removeAll { $0.id == id }
        call.deadline?.cancel()
        switch call.completion {
        case .caller(let continuation):
            continuation.resume(throwing: error)
        case .inbox(let begun, _):
            if behindNextState {
                failuresBehindNextState.append((begun, error))
            } else {
                inbox?.offer(.answer(call: begun, .failure(error)))
            }
        }
    }

    private func releaseFailuresBehindState() {
        for (call, error) in failuresBehindNextState { inbox?.offer(.answer(call: call, .failure(error))) }
        failuresBehindNextState.removeAll()
    }

    private func answer(_ id: Int, with frame: WireFrame) {
        guard let call = pending.removeValue(forKey: id) else { return }
        call.deadline?.cancel()
        switch call.completion {
        case .caller(let continuation):
            continuation.resume(returning: frame)
        case .inbox(let begun, let decode):
            // Decoded here, in the frame's own turn, so the answer takes its
            // place in the inbox before the next frame is looked at.
            inbox?.offer(.answer(call: begun, Result { try decode(frame) }))
        }
    }

    /// Fails calls that went out on the socket that just closed, and, when
    /// `unsentError` is given, the calls still waiting to go out. Every
    /// caller changes the state next, and the inbox hears of that first.
    private func failCalls(sent sentError: HubConnectionError, unsent unsentError: HubConnectionError?) {
        for (id, call) in pending where call.sent || unsentError != nil {
            finishCall(id, throwing: call.sent ? sentError : unsentError!, behindNextState: true)
        }
    }

    // MARK: Notifications and state

    /// A new stream of everything this connection hears, for one listener.
    /// A listener that joins a ready connection first hears `.connected`.
    /// See `NotificationMailbox` for what happens when a listener falls more
    /// than `bufferLimit` notifications or `byteLimit` bytes behind.
    public func notifications(bufferLimit: Int = 4096, byteLimit: Int = 16 << 20) -> AsyncStream<ConnectionEvent> {
        var joining: ConnectionEvent?
        if case .ready(_, let generation) = state { joining = .connected(generation: generation) }
        return listeners.join(first: joining, bufferLimit: bufferLimit, byteLimit: byteLimit)
    }

    /// The current state, then each change. A slow reader skips to the latest.
    public func states() -> AsyncStream<ConnectionState<InitializeResult>> {
        let (stream, continuation) = AsyncStream.makeStream(
            of: ConnectionState<InitializeResult>.self, bufferingPolicy: .bufferingNewest(1))
        continuation.yield(state)
        if case .closed = state {
            continuation.finish()
            return stream
        }
        let id = nextStateListenerID
        nextStateListenerID += 1
        stateListeners[id] = continuation
        continuation.onTermination = { _ in Task { await self.removeStateListener(id) } }
        return stream
    }

    private func removeStateListener(_ id: Int) {
        stateListeners.removeValue(forKey: id)
    }

    private func setState(_ next: ConnectionState<InitializeResult>) {
        state = next
        inbox?.offer(.state(next))
        releaseFailuresBehindState()
        for continuation in stateListeners.values { continuation.yield(next) }
    }

    private func deliver(_ notification: HubNotification) {
        inbox?.offer(.notification(notification))
        listeners.broadcast(.notification(notification))
    }

    // MARK: Lifecycle

    /// An explicit recovery request must originate on a socket opened after
    /// the session was fenced. A backgrounded connection stays suspended.
    public func refreshForRecovery() throws {
        guard case .ready = state else { throw HubConnectionError.notConnected }
        suspend()
        resume()
    }

    /// Connects when suspended, and dials at once when waiting to retry.
    /// Does nothing when connecting, ready, or terminal.
    public func resume() {
        switch state {
        case .suspended:
            failedAttempts = 0
            startConnecting()
        case .waitingToRetry:
            retryTask?.cancel()
            retryTask = nil
            startConnecting()
        case .connecting, .ready, .unauthorized, .upgradeRequired, .hubIncompatible, .closed:
            return
        }
    }

    /// Closes the socket and stops retrying, for an app going to the
    /// background. Calls in flight fail with `connectionLost`; calls not yet
    /// sent keep waiting, up to their timeouts, for `resume()`.
    public func suspend() {
        switch state {
        case .connecting, .ready, .waitingToRetry:
            stopConnecting()
            setState(.suspended)
        case .suspended, .unauthorized, .upgradeRequired, .hubIncompatible, .closed:
            return
        }
    }

    /// Closes the connection for good and ends every stream it handed out.
    public func close() {
        guard terminalError != .closed else { return }
        enterTerminal(.closed, error: .closed)
        inbox?.finish()
        listeners.finish()
        for continuation in stateListeners.values { continuation.finish() }
        stateListeners.removeAll()
    }

    private func startConnecting() {
        serial += 1
        let attempt = serial
        let deadline = clock.now() + Self.defaultTimeout
        setState(.connecting)
        connectTask = Task { await self.connect(attempt) }
        attemptBound = Task { [clock] in
            do { try await clock.sleep(until: deadline) } catch { return }
            self.abandon(attempt)
        }
    }

    /// A hub that accepts the TCP connection but never answers the upgrade or
    /// the handshake must not hold the connection in `.connecting`: the
    /// attempt is retired and retried like any failed dial.
    private func abandon(_ attempt: Int) {
        guard isCurrentAttempt(attempt) else { return }
        stopConnecting()
        scheduleRetry()
    }

    private func stopConnecting() {
        serial += 1
        connectTask?.cancel()
        connectTask = nil
        endAttemptBound()
        retryTask?.cancel()
        retryTask = nil
        dropSocket()
    }

    private func endAttemptBound() {
        attemptBound?.cancel()
        attemptBound = nil
    }

    private func enterTerminal(_ next: ConnectionState<InitializeResult>, error: HubConnectionError) {
        stopConnecting()
        failCalls(sent: .connectionLost, unsent: error)
        setState(next)
    }

    private func isCurrentAttempt(_ attempt: Int) -> Bool {
        guard attempt == serial, case .connecting = state else { return false }
        return true
    }

    private func connect(_ attempt: Int) async {
        let transport: any WireTransport
        do {
            transport = try await dial()
        } catch {
            guard isCurrentAttempt(attempt) else { return }
            if error as? WireTransportError == .unauthorized {
                enterTerminal(.unauthorized, error: .unauthorized)
            } else {
                scheduleRetry()
            }
            return
        }
        guard isCurrentAttempt(attempt) else {
            await transport.close()
            return
        }
        install(transport, serial: attempt)

        let result: InitializeResult
        do {
            let frame = try await request(
                handshake.method, params: handshake.params, timeout: Self.defaultTimeout, isHandshake: true)
            guard isCurrentAttempt(attempt) else { return }
            result = try Self.result(InitializeResult.self, of: frame)
        } catch let error as WireCallError where error.code == WireCallError.invalidRequestCode {
            // The hub refuses an initialize it can never accept with
            // InvalidRequest; resending the same frame cannot change that.
            guard isCurrentAttempt(attempt) else { return }
            if error.evenerErrorInfo == ErrorInfo.upgradeRequired.rawValue {
                enterTerminal(.upgradeRequired, error: .upgradeRequired)
            } else {
                enterTerminal(.hubIncompatible, error: .hubIncompatible)
            }
            return
        } catch is DecodingError {
            guard isCurrentAttempt(attempt) else { return }
            enterTerminal(.hubIncompatible, error: .hubIncompatible)
            return
        } catch {
            guard isCurrentAttempt(attempt) else { return }
            dropSocket()
            scheduleRetry()
            return
        }
        guard result.protocolVersion == handshake.protocolVersion else {
            enterTerminal(.hubIncompatible, error: .hubIncompatible)
            return
        }
        guard let socket else {
            // The socket dropped after the hub answered but before this
            // attempt resumed; socketLost left the retry to this attempt.
            scheduleRetry()
            return
        }

        // initialized goes into the outbox before the state turns ready, so
        // it reaches the hub ahead of every call that was waiting.
        socket.outbox.yield(OutgoingFrame(id: nil, data: handshake.initialized))
        endAttemptBound()
        generation += 1
        failedAttempts = 0
        setState(.ready(result, generation: generation))
        listeners.broadcast(.connected(generation: generation))
        let early = earlyNotifications
        earlyNotifications.removeAll()
        for (method, frame) in early {
            deliver(HubNotification(method: method, generation: generation, frame: frame))
        }
        let waiting = unsent
        unsent.removeAll()
        for (id, frame) in waiting { transmit(id, frame) }
        keepaliveTask = Task { await self.keepalive(attempt) }
    }

    private func scheduleRetry() {
        endAttemptBound()
        let delay = ReconnectBackoff.delay(attempt: failedAttempts, random: random())
        failedAttempts += 1
        let deadline = clock.now() + delay
        setState(.waitingToRetry(attempt: failedAttempts))
        retryTask = Task { [clock] in
            do { try await clock.sleep(until: deadline) } catch { return }
            self.retryAfterBackoff()
        }
    }

    private func retryAfterBackoff() {
        guard case .waitingToRetry = state else { return }
        retryTask = nil
        startConnecting()
    }

    // MARK: Socket

    private func install(_ transport: any WireTransport, serial: Int) {
        let (frames, outbox) = AsyncStream.makeStream(of: OutgoingFrame.self)
        let writer = Task { await self.write(frames, to: transport, serial: serial) }
        let reader = Task { await self.read(from: transport, serial: serial) }
        lastFrameAt = clock.now()
        socket = Socket(serial: serial, transport: transport, outbox: outbox, reader: reader, writer: writer)
    }

    private func write(_ frames: AsyncStream<OutgoingFrame>, to transport: any WireTransport, serial: Int) async {
        for await frame in frames {
            guard socket?.serial == serial else { return }
            if let id = frame.id, pending[id] == nil { continue }
            do {
                try await transport.send(frame.data)
                if let id = frame.id, socket?.serial == serial { armDeadline(id) }
            } catch {
                socketLost(serial)
                return
            }
        }
    }

    private func read(from transport: any WireTransport, serial: Int) async {
        while true {
            let data: Data
            do {
                data = try await transport.receive()
            } catch {
                socketLost(serial)
                return
            }
            receive(data, serial: serial)
        }
    }

    /// Closes the current socket and fails the calls that went out on it.
    private func dropSocket() {
        keepaliveTask?.cancel()
        keepaliveTask = nil
        earlyNotifications.removeAll()
        guard let socket else { return }
        self.socket = nil
        socket.outbox.finish()
        socket.reader.cancel()
        socket.writer.cancel()
        Task { await socket.transport.close() }
        failCalls(sent: .connectionLost, unsent: nil)
    }

    private func socketLost(_ serial: Int) {
        guard socket?.serial == serial else { return }
        let wasReady = isReady
        dropSocket()
        // While connecting, connect(_:) sees its initialize fail and
        // schedules the retry itself; no state change follows here.
        if wasReady { scheduleRetry() } else { releaseFailuresBehindState() }
    }

    private func receive(_ data: Data, serial: Int) {
        guard socket?.serial == serial else { return }
        lastFrameAt = clock.now()
        guard let frame = WireFrame(data) else { return }
        let isResponse =
            frame.raw(.result) != nil || frame.raw(.error) != nil
            || (frame.raw(.method) == nil && frame.hasValue(.id))
        if isResponse {
            if let id = frame.integerID { answer(id, with: frame) }
            return
        }
        // A frame with both a method and an id would be a request from the
        // hub, which AppWire does not send to clients.
        guard !frame.hasValue(.id), let method = frame.method else { return }
        switch state {
        case .ready:
            deliver(HubNotification(method: method, generation: generation, frame: frame))
        case .connecting:
            // The hub may push as soon as it has answered initialize, before
            // connect(_:) resumes and turns the state ready.
            earlyNotifications.append((method, frame))
        case .suspended, .waitingToRetry, .unauthorized, .upgradeRequired, .hubIncompatible, .closed:
            return
        }
    }

    private func keepalive(_ serial: Int) async {
        while socket?.serial == serial, isReady {
            do { try await clock.sleep(until: lastFrameAt + Self.heartbeatInterval) } catch { return }
            guard socket?.serial == serial, isReady else { return }
            if clock.now() - lastFrameAt < Self.heartbeatInterval { continue }
            do {
                // Any answer, even an error, shows the hub is still there.
                let ping: WireMethod<NoParams, EmptyResponse> = .ping
                _ = try await request(
                    ping.name, params: WireEncoding.encode(NoParams()), timeout: Self.heartbeatTimeout)
            } catch {
                guard socket?.serial == serial, isReady else { return }
                socketLost(serial)
                return
            }
        }
    }
}

/// Outgoing frames. The envelope has no `jsonrpc` member: AppWire rejects it.
enum WireEncoding {
    static func encode(_ value: some Encodable) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .withoutEscapingSlashes
        return try encoder.encode(value)
    }

    static func request(id: Int, method: String, params: Data) throws -> Data {
        try envelope(opening: #"{"id":\#(id),"#, method: method, params: params)
    }

    static func notification(_ method: String, params: Data) throws -> Data {
        try envelope(opening: "{", method: method, params: params)
    }

    private static func envelope(opening: String, method: String, params: Data) throws -> Data {
        var frame = Data(opening.utf8)
        frame.append(contentsOf: #""method":"#.utf8)
        frame.append(try encode(method))
        frame.append(contentsOf: #","params":"#.utf8)
        frame.append(params)
        frame.append(UInt8(ascii: "}"))
        return frame
    }
}
