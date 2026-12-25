import AppWireTypes

// Ported from appwire-client/typescript/transcriptHistory.ts: the one
// generation state machine every history read, update, resync and page goes
// through.

/// The read identity a history update, resync or page names. A resync the hub
/// pushes itself names no boot generation or epoch.
struct HistorySignal: Hashable, Sendable {
    var bootGeneration: String?
    var epoch: UInt?
    var incarnation: String?
}

enum SignalAction: Hashable, Sendable {
    case ignore, apply, invalidate
}

/// The identity a read or page reports: boot generation, epoch, incarnation
/// and recorded length. An omitted boot generation reads as "" and an
/// omitted epoch as 0, as the wire's `omitempty` sends them.
struct ReadIdentity: Hashable, Sendable {
    var bootGeneration: String
    var epoch: UInt
    var incarnation: String?
    var length: UInt

    init(bootGeneration: String, epoch: UInt, snapshot: SnapshotIdentity?) {
        self.bootGeneration = bootGeneration
        self.epoch = epoch
        self.incarnation = snapshot?.incarnation
        self.length = UInt(max(0, snapshot?.length ?? 0))
    }

    init(_ response: ThreadHistoryReadResponse) {
        self.init(bootGeneration: response.bootGeneration, epoch: response.epoch, snapshot: response.snapshot)
    }

    init(_ page: ThreadHistoryTurnsListResponse) {
        self.init(bootGeneration: page.bootGeneration, epoch: page.epoch, snapshot: page.snapshot)
    }

    init(held history: HistoryState) {
        bootGeneration = history.bootGeneration
        epoch = history.epoch
        incarnation = history.incarnation
        length = history.length
    }

    var signal: HistorySignal {
        HistorySignal(bootGeneration: bootGeneration, epoch: epoch, incarnation: incarnation)
    }
}

extension HistoryState {
    /// History built from one read's identity.
    init(identity: ReadIdentity, appliedGeneration: UInt, issuedGeneration: UInt, turns: [TurnModel]) {
        self.init(
            bootGeneration: identity.bootGeneration,
            epoch: identity.epoch,
            length: identity.length,
            appliedGeneration: appliedGeneration,
            issuedGeneration: issuedGeneration,
            turns: turns
        )
        incarnation = identity.incarnation
    }

    /// Whether history merges: present and not awaiting a replacement.
    var isLive: Bool { invalidatedAtGeneration == nil }

    mutating func awaitReadAfterResync() {
        unansweredResync = .init(generation: issuedGeneration, updatedLength: unansweredResync?.updatedLength ?? 0)
    }

    /// The resync still unanswered once `response` applies: a saved fallback,
    /// a read issued before the resync, or one cut before an update already
    /// shown does not prove what the updates skipped.
    func resyncLeft(by response: ThreadHistoryReadResponse, _ disposition: ReadDisposition) -> UnansweredResync? {
        guard var resync = unansweredResync else { return nil }
        // A replacement drops the rows the updates showed.
        if disposition == .replace { resync.updatedLength = 0 }
        let answered = !response.isHistoryFallback && response.requestGeneration > resync.generation
            && ReadIdentity(response).length >= resync.updatedLength
        return answered ? nil : resync
    }
}

/// What a signal does to held history. It compares against what an invalid
/// thread awaits, so a signal re-arms an invalid thread only when newer
/// still. "apply" on an invalid thread still means nothing merges.
func classifySignal(_ held: HistoryState, _ signal: HistorySignal) -> SignalAction {
    let awaited = held.awaited ?? .init(bootGeneration: held.bootGeneration, epoch: held.epoch)
    if let bootGeneration = signal.bootGeneration {
        switch BootGeneration.compare(held: awaited.bootGeneration, incoming: bootGeneration) {
        case .ignore: return .ignore
        case .replace: return .invalidate
        case .apply: break
        }
    }
    guard let epoch = signal.epoch, epoch <= awaited.epoch else { return .invalidate }
    if epoch < awaited.epoch { return .ignore }
    // Another incarnation invalidates a live thread. An invalid thread already
    // awaits a replacement.
    if held.isLive, let incarnation = signal.incarnation, incarnation != held.incarnation { return .invalidate }
    return .apply
}

/// Marks history invalid, or re-arms invalid history: nothing merges until a
/// latest-window answer to a generation issued after this point replaces it
/// all. The threshold moves to the newest issued generation, so a read in
/// flight across a second resync is dropped too.
func invalidated(_ history: HistoryState, _ signal: HistorySignal = HistorySignal()) -> HistoryState {
    let awaited = history.awaited ?? .init(bootGeneration: history.bootGeneration, epoch: history.epoch)
    let bootGeneration = signal.bootGeneration ?? awaited.bootGeneration
    // Epochs count again from zero in each boot generation.
    let sameBoot = BootGeneration.compare(held: awaited.bootGeneration, incoming: bootGeneration) == .apply
    var next = history
    next.invalidatedAtGeneration = history.issuedGeneration
    next.awaited = .init(bootGeneration: bootGeneration, epoch: signal.epoch ?? (sameBoot ? awaited.epoch : 0))
    if let incarnation = signal.incarnation, incarnation != history.incarnation {
        next.pendingIncarnation = incarnation
    }
    return next
}

/// Whether an identity is stale against what held history has, or awaits. The
/// boot-generation verdict runs first; only an applied boot compares epochs.
///
/// Two absent boot generations compare equal without naming a boot. Within one
/// boot epochs only grow, and request generations have already dropped every
/// answer that a newer read or an invalidation superseded, so a lower epoch
/// between them is a restarted count, not an old read. A read that names no
/// record proves neither. A push has no request to order it, so
/// `classifySignal` keeps ordering live updates and pages by epoch.
private func staleRead(_ held: HistoryState, _ identity: ReadIdentity) -> Bool {
    let awaited = held.awaited ?? .init(bootGeneration: held.bootGeneration, epoch: held.epoch)
    switch BootGeneration.compare(held: awaited.bootGeneration, incoming: identity.bootGeneration) {
    case .ignore: return true
    case .replace: return false
    case .apply: break
    }
    if identity.epoch >= awaited.epoch { return false }
    let bootsNamed = !awaited.bootGeneration.isEmpty || !identity.bootGeneration.isEmpty
    return bootsNamed || identity.incarnation == nil
}

/// What a latest-window read does to held history.
enum ReadDisposition: Hashable, Sendable {
    case discard, replace, merge, delta
}

/// The identity half of a read's disposition.
private func identityDisposition(_ held: HistoryState, _ identity: ReadIdentity) -> ReadDisposition {
    if staleRead(held, identity) { return .discard }
    if !held.isLive { return .replace }
    if BootGeneration.compare(held: held.bootGeneration, incoming: identity.bootGeneration) != .apply {
        return .replace
    }
    // A restarted daemon can have lost the unsynced end of the same record, so
    // held rows and lengths count only within one epoch.
    if identity.epoch != held.epoch || identity.incarnation != held.incarnation { return .replace }
    return identity.length < held.length ? .discard : .merge
}

/// A latest-window read's disposition, in order: a stale request generation
/// is discarded; a saved-index fallback merges; `replacedHeldHistory`
/// replaces unless stale; otherwise boot generation, epoch and incarnation
/// decide, and a shorter answer of the same incarnation and epoch is discarded.
func readDisposition(_ held: HistoryState, _ response: ThreadHistoryReadResponse) -> ReadDisposition {
    let generation = response.requestGeneration
    if generation < held.issuedGeneration { return .discard }
    if let threshold = held.invalidatedAtGeneration, generation <= threshold { return .discard }
    let identity = ReadIdentity(response)
    if response.deltaOnly {
        return held.isLive && identity.bootGeneration == held.bootGeneration && identity.epoch == held.epoch
            && identity.incarnation == held.incarnation && identity.length >= held.length ? .delta : .discard
    }
    if response.isHistoryFallback { return .merge }
    if response.replacedHeldHistory { return staleRead(held, identity) ? .discard : .replace }
    return identityDisposition(held, identity)
}

/// What a backfill page does to held history. Pages carry no request
/// generation: they accumulate within their snapshot in any order and never
/// replace history.
enum PageDisposition: Hashable, Sendable {
    case discard, deferUntilLatest, invalidate, merge
}

func pageDisposition(_ held: HistoryState, _ page: ThreadHistoryTurnsListResponse) -> PageDisposition {
    if held.failed != nil { return .discard }
    if page.isHistoryFallback { return .merge }
    let identity = ReadIdentity(page)
    switch classifySignal(held, identity.signal) {
    case .ignore: return .discard
    case .invalidate: return .invalidate
    case .apply: break
    }
    if !held.isLive { return identity.incarnation == held.pendingIncarnation ? .deferUntilLatest : .discard }
    return identity.length < (held.readLength ?? held.length) ? .discard : .merge
}
