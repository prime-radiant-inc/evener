import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

/// The sheet for typing a hub's address and token.
///
/// The address is forgiving: it may come with or without a scheme, a port or
/// a trailing slash. What Evener learns about it appears under the field, and
/// keeps itself current as the address changes or the hub comes into reach.
struct AddressEntry: View {
    @Bindable var flow: PairingFlow

    @FocusState private var focus: Field?

    private enum Field {
        case address, token
    }

    var body: some View {
        NavigationStack {
            PaperForm {
                Section {
                    LabeledContent {
                        TextField(text: $flow.address, prompt: Text(verbatim: "hub.example.com:9180")) {
                            Text("Address", comment: "Label of the field for a hub's address.")
                        }
                        .font(.system(.body, design: .monospaced))
                        .keyboardType(.URL)
                        .textContentType(.URL)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .submitLabel(.next)
                        .focused($focus, equals: .address)
                        .onSubmit { focus = .token }
                        .accessibilityIdentifier("pairing.address.field")
                    } label: {
                        Text("Address", comment: "Label of the field for a hub's address.")
                    }
                } footer: {
                    AddressStatusLine(status: status)
                }
                Section {
                    LabeledContent {
                        SecureField(text: $flow.token, prompt: Text("Optional", comment: "Placeholder of the token field: a hub may have no token.").font(.body)) {
                            Text("Token", comment: "Label of the field for a hub's access token.")
                        }
                        .font(.system(.body, design: .monospaced))
                        .submitLabel(.go)
                        .focused($focus, equals: .token)
                        .onSubmit(flow.connect)
                        .accessibilityIdentifier("pairing.address.token")
                    } label: {
                        Text("Token", comment: "Label of the field for a hub's access token.")
                    }
                } footer: {
                    Text("The hub's access token. Leave it empty if your hub has none.",
                         comment: "Explains the token field when typing a hub's address.")
                }
            }
            .navigationTitle(Text("Hub address", comment: "Title of the sheet for typing a hub's address."))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(role: .cancel, action: flow.cancel) {
                        Label {
                            Text("Cancel", comment: "Button that closes address entry.")
                        } icon: {
                            Image(systemName: "xmark")
                        }
                    }
                    .accessibilityIdentifier("pairing.address.cancel")
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button(action: flow.connect) {
                        Label {
                            Text("Connect", comment: "Button that saves the hub at the typed address.")
                        } icon: {
                            Image(systemName: "checkmark")
                        }
                    }
                    .disabled(flow.address.allSatisfy(\.isWhitespace))
                    .accessibilityIdentifier("pairing.address.connect")
                }
            }
        }
        .onAppear {
            // An address that arrived by paste and checked out only needs
            // its token.
            focus = flow.address.isEmpty || addressNeedsFixing ? .address : .token
        }
        .onChange(of: addressNeedsFixing) {
            // An address that failed its check is the thing to fix, so the
            // cursor goes to it, unless a token is being typed.
            if addressNeedsFixing, flow.token.isEmpty { focus = .address }
        }
        .evenerTheme()
    }

    private var status: PairingFlow.AddressStatus {
        if case .address(let status) = flow.step { status } else { .untested }
    }

    private var addressNeedsFixing: Bool {
        switch status {
        case .notAnAddress, .unreachable, .notAHub, .insecure: true
        case .untested, .testing, .hub, .tokenRefused: false
        }
    }
}

/// What is known about the typed address.
private struct AddressStatusLine: View {
    let status: PairingFlow.AddressStatus

    var body: some View {
        switch status {
        case .untested:
            Text("Your computer shows it as Hub address under Clients.",
                 comment: "Hint under the address field. Hub address and Clients are names in Evener's web interface.")
        case .testing:
            Text("Looking for a hub at this address.", comment: "Shown while a typed address is being checked.")
        case .hub(let origin, _):
            Label {
                Text("Evener hub found at \(Text(origin.serialized).font(.system(.footnote, design: .monospaced))).",
                     comment: "Shown when the typed address is a hub. The placeholder is the hub's address.")
            } icon: {
                Image(systemName: "checkmark")
            }
            .foregroundStyle(Theme.ink)
        case .unreachable:
            PairingProblem(
                Text("No answer", comment: "State shown when nothing answers at a typed address."),
                detail: Text("Evener keeps trying. Check the address, and that this iPhone is on your computer's network or connected to Tailscale.",
                             comment: "Shown when nothing answers at a typed address."))
        case .notAHub:
            PairingProblem(
                Text("Not an Evener hub", comment: "State shown when a typed address answers but is not a hub."),
                detail: Text("Something answers at this address, but it is not an Evener hub. Check the address and its port.",
                             comment: "Shown when a typed address answers but is not a hub."))
        case .notAnAddress:
            Text("That does not read as an address. One looks like hub.example.com:9180 or 192.168.1.20:9180.",
                 comment: "Shown when the typed text cannot be a hub's address.")
        case .insecure:
            PairingProblem(
                Text("This hub needs HTTPS", comment: "State shown when a typed public address is plain HTTP."),
                detail: Text("A public hub needs an HTTPS address. Plain HTTP is only for a local network.",
                             comment: "Explains the HTTPS requirement for a typed public address."))
        case .tokenRefused:
            Text("A token is a single line of text.", comment: "Shown when the typed token spans several lines.")
        }
    }
}
