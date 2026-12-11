import EvenerCore
import EvenerDesign
import SwiftUI

/// Shows content for a session other than the one selected: a delegate's
/// transcript, a job's log, an Overview sheet.
///
/// It takes a share of the session's scope while it is on screen and gives
/// it up when it goes, so the screens inside it are handed a scope and never
/// think about its lifetime. The share is the same scope every other holder
/// of that session has.
struct SessionScopeReader<Content: View>: View {
    let hub: HubScope
    let ref: String
    @ViewBuilder let content: (SessionScope) -> Content

    @State private var handle: SessionScopeHandle?

    var body: some View {
        ZStack {
            Theme.paper.ignoresSafeArea(edges: .all)
            // A handle for another ref is one this view is about to replace.
            if let scope = handle?.scope, scope.ref == ref {
                content(scope)
            }
        }
        .onChange(of: ref, initial: true) {
            // Dropping the old handle releases its share.
            handle = hub.open(ref)
        }
    }
}
