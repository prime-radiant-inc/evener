import AppWireTypes

/// Polls `evener/activity/read` for every live top-level session: the pulse
/// counts, running subagents, quiet time, latest intent, and last motion.
/// Port of `mobile-native/src/board/activityPoll.ts` and the staleness rule
/// of `useActivityPoll.ts`.
///
/// An answer applies only when it answers the newest poll, so a slow answer
/// never overwrites a fresher one, and stopping retires the poll in flight.
/// A method-not-found answer means the hub predates the read: polling stops
/// for good. Any other failure waits for the next tick.
@MainActor
final class ActivityPoll {
    typealias Read = @MainActor () async throws -> ActivityReadResponse

    static let interval: Duration = .seconds(10)
    /// A read older than two intervals counts as no read, so a hub that has
    /// stopped answering never reads as quiet or stuck from staleness alone.
    static let staleAfter: Duration = interval * 2

    private var bySession: [String: SessionActivity] = [:]
    private var readAt: Duration?
    /// False once the hub answered method-not-found.
    private(set) var supported = true
    private var loop: Task<Void, Never>?
    private var latestRequest = 0
    private let read: Read
    private let clock: any SessionClock
    private let onChange: @MainActor () -> Void

    init(read: @escaping Read, clock: any SessionClock, onChange: @escaping @MainActor () -> Void) {
        self.read = read
        self.clock = clock
        self.onChange = onChange
    }

    /// How long ago the current read landed, while it is fresh; nil before
    /// the first read and once it has aged past `staleAfter`.
    var sinceFreshRead: Duration? {
        guard let readAt else { return nil }
        let since = max(.zero, clock.now() - readAt)
        return since < Self.staleAfter ? since : nil
    }

    /// The fresh read's entry for `ref`; nil without a fresh read, or when
    /// the hub withheld the session.
    func activity(_ ref: String) -> SessionActivity? {
        sinceFreshRead == nil ? nil : bySession[ref]
    }

    /// Between `start()` and `stop()`.
    var polling: Bool { loop != nil }

    /// Polls now and then every interval, unless already polling or the hub
    /// lacks the read. Each tick also tells the owner, so what it derives
    /// from elapsed time (quiet, stuck, staleness) moves on.
    func start() {
        guard supported, loop == nil else { return }
        loop = Task { [weak self, clock] in
            while !Task.isCancelled {
                self?.poll()
                do { try await clock.sleep(for: Self.interval) } catch { return }
                self?.onChange()
            }
        }
    }

    /// Stops polling and drops the answer of the poll in flight. The last
    /// read is kept, and ages out by the staleness rule.
    func stop() {
        guard let loop else { return }
        loop.cancel()
        self.loop = nil
        latestRequest += 1
    }

    private func poll() {
        latestRequest += 1
        let request = latestRequest
        Task { [weak self] in
            guard let self else { return }
            let response: ActivityReadResponse
            do {
                response = try await read()
            } catch {
                guard request == latestRequest else { return }
                if WireErrorCodes.isMethodNotFound(error) {
                    supported = false
                    stop()
                    onChange()
                }
                return
            }
            guard request == latestRequest else { return }
            bySession = Dictionary(
                SessionActivityRules.validSessions(response).map { ($0.ref, $0) }, uniquingKeysWith: { _, last in last })
            readAt = clock.now()
            onChange()
        }
    }
}
