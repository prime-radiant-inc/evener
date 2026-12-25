import AppWire
import AppWireTypes
import Foundation

/// Where the chosen host stands.
public enum HostReach: Hashable, Sendable {
    case local
    case connected
    case offline
    case missing
    /// The hub has not listed its hosts yet. Pending never holds Start: the
    /// hub checks the host when the start arrives.
    case pending

    /// `host` as the hub's host list (nil before the first read) reports it.
    public init(host: String, rows: [HostRow]?) {
        if host == LaunchHost.local {
            self = .local
        } else if let rows {
            if let row = rows.first(where: { $0.name == host }) {
                self = row.attached ? .connected : .offline
            } else {
                self = .missing
            }
        } else {
            self = .pending
        }
    }
}

/// Whether the form's host has come back since it was last read, so its reads
/// are due again. The host list says a host was away only if a poll fell
/// while it was; a read it refused meanwhile says so too.
struct HostReturn {
    private var host: String
    /// The host list last showed the host away.
    private var away = false
    /// The reads refused as from an absent host since the last round.
    private var refused: Set<String> = []
    /// The refused reads already asked again. One refused twice while the
    /// host list shows its host attached waits until the host leaves, since
    /// the refusal is then the host's own answer, not its absence.
    private var retried: Set<String> = []

    init(host: String = LaunchHost.local) {
        self.host = host
    }

    /// A new connection, or a form shown again, reads everything itself.
    mutating func readAfresh() {
        away = false
        retried = []
    }

    mutating func answered(_ read: String, by host: String) {
        follow(host)
        refused.remove(read)
        retried.remove(read)
    }

    mutating func failed(_ read: String, on host: String, _ error: any Error) {
        guard let error = error as? WireCallError,
              error.hasInfo(.actionUnavailable) || error.hasInfo(.sessionUnavailable) else { return }
        follow(host)
        if !retried.contains(read) { refused.insert(read) }
    }

    /// Takes in the host list's word on the host, and returns whether its
    /// reads are due.
    mutating func listed(_ host: String, _ reach: HostReach) -> Bool {
        follow(host)
        switch reach {
        case .offline, .missing:
            away = true
            return false
        case .connected:
            return away || !refused.isEmpty
        case .local, .pending:
            return false
        }
    }

    /// The due reads are going out.
    mutating func reading() {
        retried = away ? [] : retried.union(refused)
        refused = []
        away = false
    }

    private mutating func follow(_ host: String) {
        if host != self.host { self = HostReturn(host: host) }
    }
}

/// The row a held Start blames.
public enum StartField: Hashable, Sendable {
    case host
    case project
    case prompt
    case model
    case access
}

/// Why Start is held. Only what the app itself checked blames a row; a hub
/// refusal after Start shows as `LaunchStore.problem` instead.
public enum StartBlock: Hashable, Sendable {
    /// Not connected, or the draft is loading, a start or model read is in
    /// flight, or a host change is still placing the project. Nothing to say.
    case waiting
    /// A start of this very draft may already exist. The store's `problem`
    /// already says why, so the gate adds nothing.
    case mayRepeat
    case hostOffline
    case hostMissing
    case needsProject
    case needsPrompt
    /// The host's model list failed to load, so this chosen model cannot be
    /// confirmed; the hub's default still starts.
    case modelUnconfirmed(ModelDescriptor)
    /// A confinement the draft remembers from a native launch that the
    /// chosen installed harness cannot honor; clearing the Access choice
    /// releases the hold.
    case harnessConfinement(AccessMode)

    /// The row the reason belongs to, or nil when no row is to blame.
    public var field: StartField? {
        switch self {
        case .waiting, .mayRepeat: nil
        case .hostOffline, .hostMissing: .host
        case .needsProject: .project
        case .needsPrompt: .prompt
        case .modelUnconfirmed: .model
        case .harnessConfinement: .access
        }
    }
}

/// What the start gate reads.
public struct StartGateInput: Hashable, Sendable {
    public var ready: Bool
    public var busy: Bool
    public var cwd: String
    /// The first message has text or an attachment.
    public var hasFirstMessage: Bool
    public var reach: HostReach
    /// A chosen model whose host's model list failed to load.
    public var unconfirmedModel: ModelDescriptor?
    public var startMayRepeat: Bool
    /// A confinement the chosen installed harness cannot honor; the store
    /// clears "off" before it gets here, so any value holds Start.
    public var acpConfinement: AccessMode?

    public init(
        ready: Bool,
        busy: Bool,
        cwd: String,
        hasFirstMessage: Bool,
        reach: HostReach,
        unconfirmedModel: ModelDescriptor?,
        startMayRepeat: Bool,
        acpConfinement: AccessMode? = nil
    ) {
        self.ready = ready
        self.busy = busy
        self.cwd = cwd
        self.hasFirstMessage = hasFirstMessage
        self.reach = reach
        self.unconfirmedModel = unconfirmedModel
        self.startMayRepeat = startMayRepeat
        self.acpConfinement = acpConfinement
    }
}

/// Why Start is disabled, or nil when it is enabled.
public func startBlock(_ input: StartGateInput) -> StartBlock? {
    if !input.ready || input.busy { return .waiting }
    if input.startMayRepeat { return .mayRepeat }
    if input.reach == .offline { return .hostOffline }
    if input.reach == .missing { return .hostMissing }
    if input.cwd.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return .needsProject }
    if !input.hasFirstMessage { return .needsPrompt }
    if let model = input.unconfirmedModel { return .modelUnconfirmed(model) }
    if let confinement = input.acpConfinement { return .harnessConfinement(confinement) }
    return nil
}
