import AppWire
import AppWireTypes
import Foundation
import HubPairing

/// A hub that lives in the app and speaks AppWire from memory.
///
/// Each dial opens a new socket that answers exactly as a real hub would:
/// the handshake, the Board's navigation reads, conversations and their live
/// streams, mutations, session activity and the new-session form. Every
/// connection to one DemoHub sees the same world, and what a person does in
/// it lasts as long as the hub does.
///
/// Time comes from `clock`: working sessions stream and settle as it moves,
/// so a test can step it by hand and the app can let it run.
public actor DemoHub {
    /// The origin the demo presents as its address. It is never dialed: the
    /// `.invalid` top-level domain cannot resolve.
    public nonisolated let origin: HubOrigin
    /// The name the demo presents for itself.
    public nonisolated let name: String
    /// The demo as a saved hub, for a `HubSession` to connect to: one
    /// identity for the life of this hub.
    public nonisolated let savedHub: SavedHub

    /// The bearer token the demo's HTTP route asks for. It guards nothing: it
    /// is here so the app authenticates to the demo as it does to a real hub.
    public static let token = "demo"

    private let world: DemoWorld
    private let clock: any ConnectionClock
    private var sockets: [Int: DemoSocket] = [:]
    private var nextConnection = 1
    private var driver: Task<Void, Never>?
    private var driverDeadline: Duration?
    private var driverToken = 0
    /// Whether conversation reads wait for `answerHeldConversationRead()`.
    private var holdsConversationReads: Bool
    /// Conversation reads that arrived while held, oldest first.
    private var heldReads: [(frame: DemoIncomingFrame, connection: Int)] = []

    /// - Parameters:
    ///   - speaking: the protocol the hub speaks, set against this app's own.
    ///     A hub on another version refuses the handshake as a real one does
    ///     (internal/appserver/server.go:382-390), which is how the app's
    ///     "needs an update" states are reached without a second build.
    ///   - holdingConversationReads: conversation reads go unanswered, as on
    ///     a slow hub, until `answerHeldConversationRead()` or
    ///     `stopHoldingConversationReads()`.
    public init(
        scenario: DemoScenario = .standard,
        clock: any ConnectionClock = ContinuousConnectionClock(),
        speaking: DemoProtocol = .same,
        holdingConversationReads: Bool = false
    ) {
        holdsConversationReads = holdingConversationReads
        self.clock = clock
        let (seconds, attoseconds) = clock.now().components
        let elapsedMs = Int(seconds) * 1000 + Int(attoseconds / 1_000_000_000_000_000)
        world = DemoWorld(clock: clock, wallOrigin: Int(Date().timeIntervalSince1970 * 1000) - elapsedMs)
        world.protocolVersion = speaking.version
        scenario.build(in: world)
        world.seedNavigation()
        // A constant, valid origin; parsing it cannot fail.
        let origin = try! HubOrigin("https://demo.evener.invalid")
        self.origin = origin
        name = "Demo"
        // The demo's own constant origin, token and name; none can be refused.
        savedHub = try! SavedHub(
            name: "Demo", credential: HubCredential(address: origin.serialized, token: Self.token))
    }

    deinit {
        driver?.cancel()
    }

    /// Opens a new connection to this hub, as dialing a real hub would.
    public nonisolated var dialer: WireDialer {
        { [self] in await self.open() }
    }

    /// Answers the hub's HTTP reads from memory, for a `HubSession` to load
    /// transcript images through.
    public nonisolated var http: any HubHTTPClient {
        DemoHTTPClient(hub: self)
    }

    // MARK: HTTP

    /// Working files and images use the same token as the demo's wire connection.
    func answer(_ request: HubHTTPRequest, responseLimit: Int) throws(HubHTTPError) -> HubHTTPResponse {
        guard request.method == .get, request.url.host(percentEncoded: false) == origin.host else {
            return HubHTTPResponse(status: 404, body: Data())
        }
        if request.url.path == "/api/health" {
            let data = (try? JSONEncoder().encode(world.maintenance.health)) ?? Data()
            guard data.count <= responseLimit else { throw .responseTooLarge }
            return HubHTTPResponse(status: 200, body: data, mediaType: "application/json")
        }
        guard request.headers["Authorization"] == "Bearer \(Self.token)" else {
            return HubHTTPResponse(status: 401, body: Data())
        }
        if request.url.path == "/doc/file" || request.url.path == "/doc/image" {
            let query = URLComponents(url: request.url, resolvingAgainstBaseURL: false)?.queryItems ?? []
            func value(_ name: String) -> String? { query.first(where: { $0.name == name })?.value }
            guard let ref = value("session"), let session = try? world.session(ref: ref), let path = value("path")
            else { return HubHTTPResponse(status: 404, body: Data()) }
            // A working-tree image is registered under its absolute path.
            if request.url.path == "/doc/image" {
                guard path.hasPrefix(session.cwd + "/"), let bytes = world.image(at: path) else {
                    return HubHTTPResponse(status: 404, body: Data())
                }
                guard bytes.count <= responseLimit else { throw .responseTooLarge }
                return HubHTTPResponse(status: 200, body: bytes)
            }
            guard let data = world.workingFile(path, in: session) else { return HubHTTPResponse(status: 404, body: Data()) }
            guard data.count <= responseLimit else { throw .responseTooLarge }
            return HubHTTPResponse(status: 200, body: data, mediaType: "text/plain")
        }
        guard let bytes = world.image(at: request.url.path(percentEncoded: true)) else {
            return HubHTTPResponse(status: 404, body: Data())
        }
        if bytes.count > responseLimit { throw .responseTooLarge }
        return HubHTTPResponse(status: 200, body: bytes)
    }

    // MARK: Connections

    private func open() -> any WireTransport {
        let id = nextConnection
        nextConnection += 1
        let socket = DemoSocket()
        sockets[id] = socket
        world.open(id)
        Task { [weak self] in
            while let frame = await socket.nextSent() {
                await self?.receive(frame, from: id)
            }
            await self?.closed(id)
        }
        reschedule()
        return socket
    }

    private func closed(_ id: Int) {
        sockets.removeValue(forKey: id)
        world.close(id)
    }

    private func receive(_ text: String, from id: Int) {
        guard let frame = try? JSONDecoder().decode(DemoIncomingFrame.self, from: Data(text.utf8)) else { return }
        if holdsConversationReads, frame.method == WireMethod.evenerThreadHistoryRead.name
            || frame.method == WireMethod.threadRead.name {
            heldReads.append((frame, id))
            return
        }
        answer(frame, from: id)
    }

    // MARK: Slow conversation reads

    /// Holds every conversation read that arrives from now on unanswered.
    public func holdConversationReads() {
        holdsConversationReads = true
    }

    /// How many conversation reads wait for an answer.
    public var heldConversationReads: Int { heldReads.count }

    /// Answers the oldest held conversation read, as of now; false when none
    /// waits. A read whose connection has closed is dropped unanswered.
    @discardableResult
    public func answerHeldConversationRead() -> Bool {
        guard !heldReads.isEmpty else { return false }
        let (frame, id) = heldReads.removeFirst()
        if sockets[id] != nil { answer(frame, from: id) }
        return true
    }

    /// Answers every held conversation read in order, and holds no more.
    public func stopHoldingConversationReads() {
        holdsConversationReads = false
        while answerHeldConversationRead() {}
    }

    private func answer(_ frame: DemoIncomingFrame, from id: Int) {
        // Catch the world up to now first, so the answer reflects the clock.
        world.advance()
        flush()
        if let answer = world.receive(frame, from: id) { sockets[id]?.deliver(answer) }
        world.publish()
        flush()
        reschedule()
    }

    private func flush() {
        for (id, text) in world.takeOutbox() { sockets[id]?.deliver(text) }
    }

    // MARK: Time

    /// Keeps one task asleep until the world's next due event.
    private func reschedule() {
        guard let due = world.nextDue() else {
            driver?.cancel()
            driver = nil
            driverDeadline = nil
            return
        }
        if driver != nil, driverDeadline == due { return }
        driver?.cancel()
        driverToken += 1
        let token = driverToken
        driverDeadline = due
        driver = Task { [weak self, clock] in
            do { try await clock.sleep(until: due) } catch { return }
            await self?.tick(token)
        }
    }

    private func tick(_ token: Int) {
        guard token == driverToken else { return }
        driver = nil
        driverDeadline = nil
        world.advance()
        flush()
        reschedule()
    }
}

/// The demo's sessions worth opening by name. Each exists in the standard
/// and busy scenarios; `working` and `long` exist in the idle one too.
public enum DemoSessionAlias: String, Sendable, CaseIterable {
    /// Working toward a goal, with tasks, delegates, a job, a watch and notes.
    case working
    /// Its turn ended while the two delegates it started still run.
    case waiting
    /// Waiting on a question with three options.
    case question
    /// Waiting on approval of a write outside its project.
    case approval
    /// Its last turn failed; retrying it works, then asks for an approval.
    case failed
    /// A long conversation that shows everything a transcript can hold.
    case long
    /// A stopped top-level conversation in the project's recent history.
    case ended
    /// A reply with a mermaid flowchart that draws.
    case diagram
    /// A reply with a mermaid diagram that does not parse.
    case brokenDiagram

    /// The project and title the session is created with, which make its id.
    var identity: (project: DemoProject, title: String) {
        switch self {
        case .working: (DemoProjects.harbor, "Add a retry budget to the webhook dispatcher")
        case .waiting: (DemoProjects.tidewater, "Profile cold start on older phones")
        case .question: (DemoProjects.tidewater, "Add offline support for tide tables")
        case .approval: (DemoProjects.ledgerline, "Regenerate the billing API client")
        case .failed: (DemoProjects.orchard, "Move the scheduler onto the new job queue")
        case .long: (DemoProjects.harbor, "Fix dead-letter replays that drop signatures")
        case .ended: (DemoProjects.harbor, "Write the receiver signing guide")
        case .diagram: (DemoProjects.harbor, "Chart the webhook retry flow")
        case .brokenDiagram: (DemoProjects.harbor, "Chart the signing handshake")
        }
    }
}

extension DemoHub {
    /// The ref of one of the demo's named sessions, the same in every run.
    public nonisolated static func ref(of alias: DemoSessionAlias) -> String {
        let identity = alias.identity
        return "\(DemoValue.localSource):\(DemoWorld.sessionID(title: identity.title, in: identity.project))"
    }
}

/// The protocol a DemoHub speaks, set against the one this app speaks.
public enum DemoProtocol: Sendable {
    /// This app's own: the handshake succeeds.
    case same
    /// One version behind: the hub refuses this app as incompatible, and it
    /// is the hub that needs an update.
    case older
    /// One version ahead: the hub tells this app to upgrade.
    case newer

    var version: String {
        let number = DemoWorld.protocolNumber(WireProtocol.version)
        let prefix = WireProtocol.version.dropLast(String(number).count)
        switch self {
        case .same: return WireProtocol.version
        case .older: return "\(prefix)\(number - 1)"
        case .newer: return "\(prefix)\(number + 1)"
        }
    }
}

/// The worlds a DemoHub can start with.
public enum DemoScenario: Sendable, CaseIterable {
    /// A morning's work: sessions working, sessions that need the person, a
    /// failed turn, and recent sessions across a handful of projects.
    case standard
    /// A hub with no sessions and no projects yet.
    case empty
    /// More of everything that moves: several sessions working at once and a
    /// deck of sessions that need the person.
    case busy
    /// The standard projects and history with nothing running and nothing
    /// waiting.
    case idle
    /// Holds a working turn and has a conversation with simultaneous approvals.
    case approvalTesting
    /// The standard demo with every session holding its Board band for at least
    /// twelve minutes of demo time: no session's own turn cycles, and the working
    /// session never reads stuck while its delegate `backoff-load-test` runs.
    /// That delegate still cycles, and has no Board row of its own.
    case steadyBands
    /// A pending approval with follow-ups waiting behind the current turn.
    case queuedApproval
    /// Two Managers, on different hosts, sending work to one session.
    case managerMessages
    /// An idle conversation with its delegates split across pages.
    case pagedActivity
    /// An ended parent with two ended children: a tree delete removes one
    /// child and returns the other child and the parent as skipped.
    case partialDelete
    /// The idle demo plus three sessions: one whose transcript has the uneven
    /// rows a real hub's has (`DemoHub.transcriptRowsRef`), one most of whose
    /// many calls failed, and one that ends in an error too long for one line.
    case transcriptRows
}
