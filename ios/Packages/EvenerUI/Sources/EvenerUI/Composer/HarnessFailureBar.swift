import EvenerCore
import EvenerDesign
import SwiftUI

/// The composer's-place notice for a harness generation that failed: the
/// owner serves this transcript read-only and names the reason in the
/// envelope's failure title — a restore failure or a mid-flight vendor exit
/// no transcript row explains. Nothing in this conversation can restart that
/// generation, so the notice carries the title and the thread's harness
/// diagnostic, and offers no action. It shows while the state holds; a fresh
/// read without the failure clears it. A native session's failed turn is
/// explained by its transcript instead.
struct HarnessFailureBar: View {
    let scope: SessionScope

    var body: some View {
        if let model = scope.thread.model, let title = model.harnessFailedTitle {
            VStack(alignment: .leading, spacing: 10) {
                Text(verbatim: title)
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                // While the harness waits for Resume, the reconnect bar
                // carries the diagnostic, so it shows once.
                if let failure = model.harnessFailure,
                    HarnessDiagnosticPlacement.choose(
                        needsHarnessReconnect: model.needsHarnessReconnect,
                        hasRefusedResume: false,
                        hasSavedFailure: true) == .failureBarSavedFailure
                {
                    HarnessDiagnosticView(diagnostic: failure, text: model.harnessFailureText)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(16)
            .dockCardSurface()
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.harness.failure")
        }
    }
}
