import EvenerCore
import EvenerDesign
import SwiftUI

/// One quiet line while the hub is out of reach and the app is trying
/// again. Nothing is blocked: what is already loaded stays readable, and the
/// line goes when the hub answers. There is nothing for the person to do, so
/// it offers nothing.
///
/// This is the content of a safe-area bar. While there is nothing to say it
/// is empty and takes no room.
struct ConnectionLine: View {
    let app: AppModel
    let hub: HubScope

    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        ZStack {
            if hub.reach == .unreachable {
                Text(
                    "\(Text("Can't reach \(app.hubName ?? hub.hub.name)", comment: "Shown while the hub does not answer. The placeholder is the hub's name.").foregroundStyle(Theme.ink).fontWeight(.semibold))  \(Text("Trying again", comment: "Shown after the hub's name while the app keeps retrying it.").foregroundStyle(Theme.inkSecondary))",
                    comment: "The line shown while the hub is out of reach: what is wrong, then what the app is doing. The placeholders are those two parts.")
                    .textStyle(.caption)
                    .multilineTextAlignment(.center)
                    .padding(.horizontal, 16)
                    .padding(.vertical, 10)
                    .glassEffect(.regular, in: RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous))
                    .padding(.horizontal, Metrics.pageMargin)
                    .padding(.vertical, 8)
                    .frame(maxWidth: .infinity)
                    .transition(reduceMotion ? .opacity : .opacity.combined(with: .scale(scale: 0.96)))
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("connection.line")
            }
        }
        .animation(.easeOut(duration: 0.2), value: hub.reach == .unreachable)
    }
}

extension View {
    /// Tells VoiceOver once when the hub goes out of reach. The line itself
    /// may show in more than one column, and it appears without taking
    /// focus, so without this a person listening would not know.
    func unreachableAnnouncement(app: AppModel) -> some View {
        onChange(of: app.hub?.reach == .unreachable) { _, unreachable in
            guard unreachable, let hub = app.hub else { return }
            AccessibilityNotification.Announcement(
                String(
                    localized: "Can't reach \(app.hubName ?? hub.hub.name). Trying again.",
                    comment: "VoiceOver announcement when the hub stops answering and the app keeps retrying. The placeholder is the hub's name.")
            ).post()
        }
    }
}

/// The one screen that takes over: the app cannot talk to its hub, and
/// cannot fix that by itself. It says which hub, what is true, and the one
/// thing the person can do, if there is one.
struct HubTakeover: View {
    let app: AppModel
    let reach: HubReach

    var body: some View {
        PairingPage {
            VStack(alignment: .leading, spacing: 0) {
                TakeoverMark(reach: reach)
                PairingTitle(title)
                    .padding(.top, 28)
                PairingBody(explanation)
                    .padding(.top, 12)
                if let address = app.hub?.hub.origin.serialized {
                    HubAddressLine(address: address)
                        .padding(.top, 20)
                }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("takeover.\(identifier)")
        } primary: {
            if reach == .credentialRefused {
                Button {
                    app.router.present(.addHub)
                } label: {
                    Label {
                        Text("Pair again", comment: "Button that starts pairing after the hub refused this phone.")
                    } icon: {
                        Image(systemName: "qrcode.viewfinder")
                    }
                    .frame(maxWidth: .infinity)
                }
                .buttonStyle(.ink)
                .accessibilityIdentifier("takeover.pairAgain")
            }
        } secondary: {
            if app.hubs.hubs.count > 1 {
                Menu {
                    ForEach(app.hubs.hubs.filter { $0.id != app.hub?.hub.id }) { hub in
                        Button {
                            app.hubs.activate(hub.id)
                        } label: {
                            Text(verbatim: hub.name)
                            Text(verbatim: hub.origin.serialized)
                        }
                    }
                } label: {
                    Label {
                        Text("Use another hub", comment: "Menu that switches to another saved hub.")
                    } icon: {
                        Image(systemName: "arrow.left.arrow.right")
                    }
                    .frame(maxWidth: .infinity)
                }
                .menuStyle(.button)
                .buttonStyle(.quiet)
                .accessibilityIdentifier("takeover.otherHubs")
            }
        }
    }

    private var hubName: String {
        app.hubName ?? app.hub?.hub.name ?? ""
    }

    private var identifier: String {
        switch reach {
        case .credentialRefused: "credentialRefused"
        case .appNeedsUpdate: "appNeedsUpdate"
        default: "hubNeedsUpdate"
        }
    }

    /// What the person can do about it. The hub's name stays out of the
    /// title, where a large size would break an address across lines.
    private var title: LocalizedStringKey {
        switch reach {
        case .credentialRefused: "Pair this iPhone again"
        case .appNeedsUpdate: "Update Evener on this iPhone"
        default: "Update Evener on your computer"
        }
    }

    private var explanation: Text {
        switch reach {
        case .credentialRefused:
            Text("\(hubName) no longer accepts the credential this iPhone saved when you paired. Pair again to pick up where you left off.",
                 comment: "Shown when the hub refused this phone's saved credential. The placeholder is the hub's name.")
        case .appNeedsUpdate:
            Text("\(hubName) runs a newer Evener than this app can talk to. Your sessions keep running on your computer in the meantime.",
                 comment: "Shown when the hub needs a newer version of this app. The placeholder is the hub's name.")
        default:
            Text("\(hubName) runs an older Evener than this iPhone can talk to. Once it's updated, this iPhone connects by itself.",
                 comment: "Shown when the hub runs a version too old for this app; the app keeps checking. The placeholder is the hub's name.")
        }
    }
}

/// The app's mark, the two level bars of an equals sign, drawn to say what
/// went wrong: struck through when the hub refused this iPhone, and out of
/// step when the two sides run different versions. Ink only: nothing here is
/// an agent's state.
private struct TakeoverMark: View {
    let reach: HubReach

    // The mark stands over a large title and grows with it, as the pairing
    // screen's mark does.
    @ScaledMetric(relativeTo: .largeTitle) private var width: CGFloat = 56

    var body: some View {
        let bar = width * 116 / 548
        let gap = width * 108 / 548
        // Out of step: each bar gives up a fifth of its length and one
        // slides ahead of the other. The upper bar leads when the hub is the
        // one behind, the lower when this iPhone is.
        let step = reach == .credentialRefused ? 0 : width * 0.2
        let upperLeads = reach == .hubNeedsUpdate
        VStack(alignment: .leading, spacing: gap) {
            Capsule()
                .frame(width: width - step, height: bar)
                .offset(x: upperLeads ? step : 0)
            Capsule()
                .frame(width: width - step, height: bar)
                .offset(x: upperLeads ? 0 : step)
        }
        .frame(width: width, height: bar * 2 + gap, alignment: .leading)
        .overlay {
            if reach == .credentialRefused {
                // The stroke of "not equal", with a rim of paper so it
                // stands clear of the bars it crosses.
                Capsule()
                    .fill(Theme.ink)
                    .frame(width: bar, height: (bar * 2 + gap) * 1.55)
                    .padding(bar * 0.35)
                    .background(Theme.paper, in: Capsule())
                    .rotationEffect(.degrees(32))
            }
        }
        .foregroundStyle(Theme.ink)
        // Room for the stroke in every state, so the title below starts at
        // the same height whichever mark stands over it.
        .padding(.vertical, bar * 0.6)
        // A mark keeps its shape where text runs right to left.
        .environment(\.layoutDirection, .leftToRight)
        .accessibilityHidden(true)
    }
}

/// Shown when the Keychain cannot be read yet, which is where the saved
/// hubs are. The app reads it again by itself.
struct KeychainWaiting: View {
    var body: some View {
        Text("Waiting for this iPhone's Keychain to unlock.",
             comment: "Shown at launch while the saved hubs cannot be read yet.")
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .multilineTextAlignment(.center)
            .padding(.horizontal, 32)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .accessibilityIdentifier("launch.keychainWaiting")
    }
}
