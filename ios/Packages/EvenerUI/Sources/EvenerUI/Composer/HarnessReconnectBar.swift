import AppWire
import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The composer's-place notice for a saved foreign harness: its transcript is
/// read-only until the person resumes the harness, and the parked draft
/// waits. Resume is its own action; it sends nothing, so a draft held here is
/// never dispatched by the recovery itself. It shows why the last failed
/// Resume could not launch the harness when the hub said, and otherwise the
/// thread's own harness failure.
struct HarnessReconnectBar: View {
    let scope: SessionScope

    @State private var resuming = false
    @State private var failed = false
    /// Why the harness failed to launch on the last failed resume, when the
    /// hub said, and the hub's rendering of it.
    @State private var diagnostic: HarnessDiagnostic?
    @State private var diagnosticText: String?

    var body: some View {
        if scope.thread.model?.needsHarnessReconnect == true {
            VStack(alignment: .leading, spacing: 10) {
                Text(
                    "This harness stopped. Resume it to continue; your draft waits.",
                    comment: "In the composer's place: a stopped foreign harness must be resumed before it can take a message, and what is typed stays put.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                Button {
                    resume()
                } label: {
                    Text("Resume harness", comment: "Button that reconnects a stopped foreign harness.")
                }
                .buttonStyle(.ink)
                .disabled(resuming || !scope.hubConnected)
                .accessibilityIdentifier("dock.harness.resume")
                if failed {
                    Text(
                        "Couldn't resume this harness. Try again.",
                        comment: "In the composer's place: resuming the harness did not go through.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                }
                // Each diagnostic source gets its own disclosure, so a newly
                // shown report starts closed.
                if let model = scope.thread.model {
                    switch HarnessDiagnosticPlacement.choose(
                        needsHarnessReconnect: model.needsHarnessReconnect,
                        hasRefusedResume: diagnostic != nil,
                        hasSavedFailure: model.harnessFailure != nil)
                    {
                    case .reconnectBarRefusedResume:
                        if let diagnostic {
                            HarnessDiagnosticView(diagnostic: diagnostic, text: diagnosticText)
                                .id(true)
                        }
                    case .reconnectBarSavedFailure:
                        if let failure = model.harnessFailure {
                            HarnessDiagnosticView(diagnostic: failure, text: model.harnessFailureText)
                                .id(false)
                        }
                    case .failureBarSavedFailure, .none:
                        EmptyView()
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(16)
            .dockCardSurface()
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.harness.reconnect")
        }
    }

    private func resume() {
        resuming = true
        failed = false
        diagnostic = nil
        diagnosticText = nil
        Task {
            do {
                try await scope.resumeHarness()
                resuming = false
            } catch {
                let wire = error as? WireCallError
                resuming = false
                failed = true
                diagnostic = wire?.harnessDiagnostic
                diagnosticText = wire?.harnessDiagnosticText
            }
        }
    }
}
