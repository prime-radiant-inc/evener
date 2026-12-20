import AppWireTypes

/// A harness diagnostic with the hub's plain-text rendering of it.
struct ShownHarnessDiagnostic: Equatable {
    let diagnostic: HarnessDiagnostic
    let text: String?
}

/// Which composer bar shows which diagnostic. A thread waiting for Resume
/// shows one on the reconnect bar (a refused resume's, else the thread's own
/// saved failure); otherwise the failure bar shows the thread's. The two
/// bars never both show one.
struct HarnessBarDiagnostics: Equatable {
    var reconnect: ShownHarnessDiagnostic?
    var failure: ShownHarnessDiagnostic?

    static func choose(
        needsHarnessReconnect: Bool,
        resumeFailure: ShownHarnessDiagnostic?,
        threadFailure: ShownHarnessDiagnostic?
    ) -> HarnessBarDiagnostics {
        if needsHarnessReconnect {
            return HarnessBarDiagnostics(reconnect: resumeFailure ?? threadFailure, failure: nil)
        }
        return HarnessBarDiagnostics(reconnect: nil, failure: threadFailure)
    }
}
