import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

/// The Board's masthead: the hub's name, set as a front page sets its own.
/// It is the first thing in the Board's content in every pose, and tapping
/// it opens the hub menu.
struct BoardMasthead: View {
    let hub: HubScope
    let name: String

    var body: some View {
        HStack(spacing: Space.s) {
            title
            Spacer(minLength: 0)
            liveOrder.fixedSize()
        }
        .padding(.horizontal, Metrics.pageMargin)
    }

    private var title: some View {
        Menu {
            BoardHubMenu(hub: hub, name: name)
        } label: {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(verbatim: name)
                    .textStyle(.largeTitle)
                    .foregroundStyle(Theme.ink)
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .minimumScaleFactor(0.75)
                Image(systemName: "chevron.down")
                    .font(.system(.title3, design: .default, weight: .semibold))
                    .foregroundStyle(Theme.inkTertiary)
                    .fixedSize()
                    .accessibilityHidden(true)
            }
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(Text(verbatim: name))
        .accessibilityHint(Text("Shows the hub menu", comment: "Accessibility hint of the Board's title, which opens the hub menu."))
        .accessibilityAddTraits(.isHeader)
        .accessibilityIdentifier("board.title")
    }

    private var liveOrder: some View {
        let board = hub.board
        let newest = Text("Newest created", comment: "Order live sessions by when each was created, newest first.")
        let recent = Text("Recent activity", comment: "Order live sessions by the most recent activity first.")
        return Menu {
            Picker("Live order", selection: Binding(get: { board.liveOrder }, set: board.selectLiveOrder)) {
                newest.tag(ProjectSessionOrder.created)
                recent.tag(ProjectSessionOrder.lastActivity)
            }
        } label: {
            Label("Live order", systemImage: "arrow.up.arrow.down")
                .labelStyle(.iconOnly)
                .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
        }
        .menuOrder(.fixed)
        .accessibilityValue(board.liveOrder == .created ? newest : recent)
        .accessibilityIdentifier("board.liveOrder")
    }
}

/// The hub menu: which hub this is, the other saved hubs to switch to, and
/// pairing another.
private struct BoardHubMenu: View {
    let hub: HubScope
    let name: String

    @Environment(AppModel.self) private var app

    var body: some View {
        let others = app.hubs.hubs.filter { $0.id != hub.hub.id }
        Section {
            ForEach(others) { saved in
                Button {
                    use(saved)
                } label: {
                    Label {
                        Text(verbatim: saved.name)
                        Text(verbatim: saved.origin.serialized)
                    } icon: {
                        Image(systemName: "arrow.left.arrow.right")
                    }
                }
            }
            Button {
                app.router.present(.addHub)
            } label: {
                Label {
                    Text("Add a hub", comment: "Hub menu action that pairs another hub.")
                } icon: {
                    Image(systemName: "plus")
                }
            }
            .accessibilityIdentifier("board.hubMenu.add")
            if hub.isDemo {
                Button {
                    app.leaveDemo()
                } label: {
                    Label {
                        Text("Leave the demo", comment: "Hub menu action that ends the demo.")
                    } icon: {
                        Image(systemName: "rectangle.portrait.and.arrow.right")
                    }
                }
                .accessibilityIdentifier("board.hubMenu.leaveDemo")
            }
        } header: {
            Text("\(name)\n\(details)", comment: "The full hub name, followed by its address and version or demo details.")
        }
    }

    /// The hub in use: where it is and what it runs.
    private var details: Text {
        if hub.isDemo {
            return Text("A demo hub inside this app", comment: "Hub menu heading while the app runs on its built-in demo.")
        }
        let address = hub.hub.origin.serialized
        if let version = hub.session.initializeResult?.serverInfo.version, !version.isEmpty {
            return Text(
                "\(address) · Evener \(version)",
                comment: "Hub menu heading. The placeholders are the hub's address and its version.")
        }
        return Text(verbatim: address)
    }

    /// Switches to a saved hub. The demo is not a saved hub, so the hub that
    /// was in use before it is still the active one, and leaving the demo is
    /// what returns to it.
    private func use(_ saved: SavedHub) {
        if hub.isDemo, app.hubs.activeHub?.id == saved.id {
            app.leaveDemo()
        } else {
            app.hubs.activate(saved.id)
        }
    }
}
