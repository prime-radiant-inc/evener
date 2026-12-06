import EvenerCore
import EvenerDesign
import SwiftUI

/// The unselected conversation column. Layout changes own recent-session
/// restoration.
struct SessionLanding: View {
    let router: AppRouter

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                Text("Select a session").textStyle(.largeTitle)
                Text("Open a conversation from the Board, or start work on a new one.")
                    .textStyle(.message)
                    .foregroundStyle(Theme.inkSecondary)
                action("New session") { router.present(.newSession) }
                    .accessibilityIdentifier("conversation.landing.newSession")
            }
            .foregroundStyle(Theme.ink)
            .frame(maxWidth: 440, alignment: .leading)
            .padding(2 * Metrics.pageMargin)
            .frame(maxWidth: .infinity)
        }
        .defaultScrollAnchor(.center, for: .alignment)
        .scrollBounceBehavior(.basedOnSize)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("conversation.empty")
    }

    private func action(_ title: LocalizedStringResource, perform: @escaping () -> Void) -> some View {
        Button(action: perform) {
            Text(title)
                .font(.body.weight(.semibold))
                .foregroundStyle(Theme.onAccent)
                .fixedSize(horizontal: false, vertical: true)
        }
        .buttonStyle(.borderedProminent)
        .buttonBorderShape(.capsule)
        .controlSize(.large)
        .tint(Theme.accent)
        .fixedSize(horizontal: false, vertical: true)
    }
}
