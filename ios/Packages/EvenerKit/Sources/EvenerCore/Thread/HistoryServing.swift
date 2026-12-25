import AppWireTypes

// Ported from appwire-client/typescript/historyServing.ts: how a history read
// or page was served decides whether it may replace what it covers.

/// The serving-fact members a history read and a history page share. Empty
/// strings are absent, as on the wire.
protocol HistoryServed {
    var servedFrom: String { get }
    var fallbackReason: String { get }
    var authoritative: Bool { get }
}

extension ThreadHistoryReadResponse: HistoryServed {}
extension ThreadHistoryTurnsListResponse: HistoryServed {}

private let savedIndex = ThreadWireValues.ServedFrom.savedIndex
private let liveDaemon = ThreadWireValues.ServedFrom.liveDaemon

extension HistoryServed {
    /// Served from the saved index because the live read failed or was
    /// empty: additive only, never speaking for the live history.
    var isHistoryFallback: Bool {
        servedFrom == savedIndex && !fallbackReason.isEmpty
    }

    /// Whether the response replaces the window it covers. A response with no
    /// serving source keeps the legacy `authoritative` meaning.
    var replacesHistoryWindow: Bool {
        if servedFrom.isEmpty { return authoritative }
        return servedFrom == liveDaemon || (servedFrom == savedIndex && fallbackReason.isEmpty)
    }
}

extension ThreadHistoryReadResponse {
    /// Whether the hub established that no daemon runs the session it
    /// answered for. The status alone cannot say so: a saved view that stands
    /// in for a failed live read reads `notLoaded` too, and names its
    /// fallback. A hub that sends no serving facts establishes nothing.
    var servedWithoutDaemon: Bool {
        thread.status.type == ThreadStatusValue.notLoaded && servedFrom == savedIndex && fallbackReason.isEmpty
    }

    /// Whether this answer of a live daemon shows that `turnId` is over. A
    /// daemon that has just started runs nothing yet, but its answer names the
    /// turn it is about to run again: unfinished in the history, or by its
    /// pending input.
    func showsEnd(ofTurn turnId: String) -> Bool {
        let running = thread.evener.activeTurnId
        guard running.isEmpty else { return running != turnId }
        if thread.evener.pendingMutations.contains(where: { $0.turnId == turnId }) { return false }
        // An answer that carries changes alone leaves out a turn that has none.
        guard let recorded = (thread.turns + (changes?.turns ?? [])).first(where: { $0.id == turnId }) else {
            return !deltaOnly
        }
        return !isInProgressStatus(recorded.status)
    }
}

extension HistoryServingFacts {
    /// The facts a history page carried, or nil when it carried neither a
    /// serving source nor a reason for lacking one.
    init?(page: ThreadHistoryTurnsListResponse) {
        guard !page.servedFrom.isEmpty || !page.servingFactsUnavailableReason.isEmpty else { return nil }
        self.init(
            servedFrom: page.servedFrom,
            fallbackReason: page.fallbackReason,
            asOf: page.asOf,
            instanceId: page.instanceId,
            servingFactsUnavailableReason: page.servingFactsUnavailableReason,
            latestExecutionTurnId: page.latestExecutionTurnId
        )
    }

    var isHistoryFallback: Bool {
        servedFrom == savedIndex && !fallbackReason.isEmpty
    }
}
