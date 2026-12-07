import EvenerCore
import EvenerDesign
import SwiftUI

/// The composer's-place notice for a harness generation that failed: the
/// owner serves this transcript read-only and names the reason in the
/// envelope's failure title — a restore failure or a mid-flight vendor exit
/// no transcript row explains. Nothing in this conversation can restart that
/// generation, so the notice carries the title alone and offers no action.
/// It shows while the state holds; a fresh read without the failure clears
/// it.
struct HarnessFailureBar: View {
    let scope: SessionScope

    var body: some View {
        if let title = scope.thread.model?.harnessFailedTitle {
            Text(verbatim: title)
                .textStyle(.supporting)
                .foregroundStyle(Theme.ink)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(16)
                .dockCardSurface(.details)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("dock.harness.failure")
        }
    }
}
