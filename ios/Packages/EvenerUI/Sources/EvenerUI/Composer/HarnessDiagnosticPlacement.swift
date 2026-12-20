/// Where a harness diagnostic belongs on the composer's bars. A thread waiting
/// for Resume shows one on the reconnect bar (a refused resume's, else the
/// thread's own saved failure); otherwise the failure bar shows the thread's.
/// The two bars never both show one.
enum HarnessDiagnosticPlacement: Equatable {
    case none
    case reconnectBarRefusedResume
    case reconnectBarSavedFailure
    case failureBarSavedFailure

    static func choose(
        needsHarnessReconnect: Bool,
        hasRefusedResume: Bool,
        hasSavedFailure: Bool
    ) -> HarnessDiagnosticPlacement {
        if needsHarnessReconnect {
            if hasRefusedResume { return .reconnectBarRefusedResume }
            return hasSavedFailure ? .reconnectBarSavedFailure : .none
        }
        return hasSavedFailure ? .failureBarSavedFailure : .none
    }
}
