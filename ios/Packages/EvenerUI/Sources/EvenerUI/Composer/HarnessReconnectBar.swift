import EvenerCore
import EvenerDesign
import SwiftUI

/// The composer's-place notice for a saved foreign harness: its transcript is
/// read-only until the person resumes the harness, and the parked draft
/// waits. Resume is its own action; it sends nothing, so a draft held here is
/// never dispatched by the recovery itself.
struct HarnessReconnectBar: View {
    let scope: SessionScope

    @State private var resuming = false
    @State private var failed = false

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
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(16)
            .dockCardSurface(.details)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.harness.reconnect")
        }
    }

    private func resume() {
        resuming = true
        failed = false
        Task {
            do {
                try await scope.resumeHarness()
                resuming = false
            } catch {
                resuming = false
                failed = true
            }
        }
    }
}
