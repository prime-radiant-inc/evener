import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

// MARK: First run

/// What the first screen says: what this is, and where the code is found.
struct WelcomeReading: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            EvenerMark()
            PairingTitle("Pair with your hub")
                .padding(.top, 28)
            PairingBody("Evener runs on your computer. Pair this iPhone with it to see what your agents need and answer them from anywhere.")
                .padding(.top, 12)
            WhereTheCodeIs()
                .padding(.top, 28)
        }
    }
}

/// The way to the pairing code in the hub's web interface: Settings, then
/// Clients, then the card headed "Pair a phone"
/// (cmd/evener-hub/frontend/src/panes/settings/sections/clients.tsx).
private struct WhereTheCodeIs: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Hairline()
            PairingStep(1, Text("On your computer, open Evener.", comment: "First step to find the pairing code."))
            Hairline()
            PairingStep(2, Text(
                "Open \(placeName("Settings")), then \(placeName("Clients")).",
                comment: "Second step to find the pairing code. The placeholders are the names of two places in Evener's web interface."))
            Hairline()
            PairingStep(3, Text(
                "Under \(placeName("Pair a phone")), scan the code.",
                comment: "Third step to find the pairing code. The placeholder is the heading of a card in Evener's web interface."))
            Hairline()
        }
    }

    /// The name of a place in the hub's web interface, set apart from the
    /// sentence around it.
    private func placeName(_ name: LocalizedStringKey) -> Text {
        Text(name).fontWeight(.semibold).foregroundStyle(Theme.ink)
    }
}

private struct PairingStep: View {
    private let number: Int
    private let text: Text

    // Wide enough for one numeral at every text size, so the steps share an edge.
    @ScaledMetric(relativeTo: .body) private var numberWidth: CGFloat = 26

    init(_ number: Int, _ text: Text) {
        self.number = number
        self.text = text
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 0) {
            Text(number, format: .number)
                .font(.system(.body, design: .serif, weight: .semibold))
                .foregroundStyle(Theme.inkTertiary)
                .frame(width: numberWidth, alignment: .leading)
            text
                .textStyle(.message)
                .foregroundStyle(Theme.inkSecondary)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(.vertical, 11)
        .accessibilityElement(children: .combine)
    }
}

// MARK: Waiting for approval

/// The comparison code, and what to do with it on the computer.
struct InvitationReading: View {
    /// The code's eight groups.
    let groups: [String]
    let address: String
    /// The hub is reached through Tailscale.
    let tailnet: Bool
    /// The hub holds this device's claim, so the computer shows the code.
    let registered: Bool
    /// The hub did not answer the last time it was asked.
    let hasTrouble: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            PairingTitle(registered ? "Check this code" : "Reaching your hub")
            ComparisonCodeView(groups: groups)
                .padding(.top, 20)
            PairingBody(registered
                ? "Your computer now shows a code for this iPhone. If it is the same as this one, approve it there."
                : "The code appears on your computer once this iPhone reaches the hub.")
                .padding(.top, 20)
            if hasTrouble {
                PairingProblem(
                    Text("Hub not answering", comment: "State shown while a hub cannot be reached."),
                    detail: trouble)
                    .padding(.top, 16)
            }
            HubAddressLine(address: address)
                .padding(.top, 16)
        }
    }

    private var trouble: Text {
        if registered {
            Text("Evener keeps trying, and the code stays good.", comment: "Shown while waiting for approval when the hub stops answering.")
        } else if tailnet {
            Text("Evener keeps trying. This hub is reached through Tailscale, so check that Tailscale is connected on this iPhone.", comment: "Shown when a hub on a tailnet has not been reached.")
        } else {
            Text("Evener keeps trying. Check that this iPhone is on the same network as your computer.", comment: "Shown when a hub has not been reached.")
        }
    }
}

// MARK: Outcomes

/// Why pairing stopped, and what to do about it.
struct FailureReading: View {
    let failure: PairingFlow.Failure

    var body: some View {
        // No mark here: its amber dot beside the failed state's red would put
        // two signals on one screen.
        VStack(alignment: .leading, spacing: 0) {
            FailedState(Text("Pairing stopped", comment: "State shown over the reason pairing did not finish."))
            PairingTitle(title)
                .padding(.top, 6)
            PairingBody(explanation)
                .padding(.top, 12)
            if let address {
                HubAddressLine(address: address)
                    .padding(.top, 16)
            }
        }
    }

    private var title: LocalizedStringKey {
        switch failure {
        case .unrecognized: "That is not a pairing code"
        case .expired: "That code has expired"
        case .denied: "Another device was approved"
        case .invitationFull: "That code is used up"
        case .codeMismatch: "The codes did not match"
        case .envelope: "Pairing could not finish"
        case .notSaved: "The hub was not saved"
        case .insecure: "The hub was not saved"
        }
    }

    private var explanation: Text {
        switch failure {
        case .unrecognized:
            Text("Evener pairs with the code or the link shown under Clients in its settings on your computer.")
        case .expired:
            Text("A pairing code lasts ten minutes, and stops working if the hub restarts. Make a new code on your computer, then scan it.")
        case .denied:
            Text("Your computer approved a different device for that code, so this iPhone was not paired. Make a new code on your computer, then scan it.")
        case .invitationFull:
            Text("Eight devices have already tried that code. Make a new code on your computer, then scan it.")
        case .codeMismatch:
            Text("The hub answered with a code this iPhone did not compute, so pairing stopped and nothing was saved. Make a new code on your computer, then scan it.")
        case .envelope:
            Text("The hub approved this iPhone, but its answer could not be opened, so nothing was saved. Make a new code on your computer, then scan it.")
        case .notSaved(_, .keychain(let status)):
            Text("The Keychain on this iPhone would not store the hub's credential (status \(status, format: .number.grouping(.never))). Try again.",
                 comment: "The placeholder is a numeric system status code.")
        case .notSaved:
            Text("This iPhone could not store the hub's credential. Try again.")
        case .insecure:
            Text("This hub address uses HTTP, which would send its access token without encryption. Use an HTTPS address, or a local network address.",
                 comment: "Shown when a hub address is not HTTPS and not on the local network.")
        }
    }

    private var address: String? {
        switch failure {
        case .unrecognized: nil
        case .expired(let origin), .denied(let origin), .invitationFull(let origin), .codeMismatch(let origin),
             .envelope(let origin, _), .notSaved(let origin, _), .insecure(let origin):
            origin.serialized
        }
    }
}

/// The moment after pairing, before the app moves on to the hub's sessions.
struct PairedReading: View {
    let name: String
    let address: String
    let alreadySaved: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            PairingTitle(alreadySaved ? "Already paired" : "Paired")
            PairingBody(alreadySaved
                ? "This iPhone already knew \(name), and has switched to it."
                : "This iPhone now works with \(name).")
                .padding(.top, 12)
            HubAddressLine(address: address)
                .padding(.top, 16)
        }
    }
}

// MARK: Parts

/// A pairing screen's title, in New York.
struct PairingTitle: View {
    private let title: LocalizedStringKey

    init(_ title: LocalizedStringKey) {
        self.title = title
    }

    var body: some View {
        Text(title)
            .textStyle(.largeTitle)
            .foregroundStyle(Theme.ink)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityAddTraits(.isHeader)
    }
}

/// A sentence or two under a title.
struct PairingBody: View {
    private let text: Text

    init(_ text: Text) {
        self.text = text
    }

    init(_ text: LocalizedStringKey) {
        self.text = Text(text)
    }

    var body: some View {
        text
            .textStyle(.message)
            .foregroundStyle(Theme.inkSecondary)
            .fixedSize(horizontal: false, vertical: true)
    }
}

/// The failed mark and a state word in its ink. On a pairing screen these
/// are the only red, and they appear only when something really went wrong.
struct FailedState: View {
    private let state: Text

    init(_ state: Text) {
        self.state = state
    }

    var body: some View {
        HStack(alignment: .center, spacing: 7) {
            StatusMark(.failed)
                .accessibilityHidden(true)
            state
                .textStyle(.state)
                .foregroundStyle(Signal.failed.ink)
        }
    }
}

/// Something that went wrong while the screen stays as it is: the failed
/// state, then what is being done about it in plain ink.
struct PairingProblem: View {
    private let state: Text
    private let detail: Text

    init(_ state: Text, detail: Text) {
        self.state = state
        self.detail = detail
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            FailedState(state)
            detail
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .fixedSize(horizontal: false, vertical: true)
        }
        .accessibilityElement(children: .combine)
    }
}

/// Which hub a pairing screen is about: a word of context, then the hub's
/// address in SF Mono.
struct HubAddressLine: View {
    let address: String

    var body: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                label
                addressText
            }
            VStack(alignment: .leading, spacing: 2) {
                label
                addressText
            }
        }
        .foregroundStyle(Theme.inkTertiary)
        .accessibilityElement(children: .combine)
    }

    private var label: some View {
        Text("Hub", comment: "Label before a hub's address on a pairing screen.")
            .textStyle(.caption)
    }

    private var addressText: some View {
        Text(address)
            .textStyle(.code)
    }
}
