import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

/// Pairs this iPhone with a hub. It is the first screen of the app, and the
/// screen behind "Add a hub".
///
/// One primary action, scanning the code the computer shows, with pasting a
/// pairing link and typing an address as the quieter ways in. The screen
/// follows the flow: it shows the comparison code while an invitation waits
/// for approval, and says what happened when pairing stops.
public struct PairingView: View {
    @Bindable private var flow: PairingFlow
    private let exploreWithoutHub: (() -> Void)?
    /// A saved hub the app refuses to connect to because its address is
    /// plain HTTP, with the route to manage or remove it.
    private let blockedHub: SavedHub?
    private let manageBlockedHub: (() -> Void)?

    @State private var isScanning = false
    /// Address entry was asked for from the scanner. It opens once the
    /// scanner's sheet has gone, since two sheets cannot change places at once.
    @State private var opensAddressEntryNext = false

    /// - Parameters:
    ///   - flow: The pairing flow this screen shows and drives.
    ///   - exploreWithoutHub: Opens the app without a hub. The screen offers
    ///     it, quietly, only when it is supplied.
    ///   - blockedHub: A saved hub whose plain-HTTP address the app will not
    ///     use; its address and the HTTPS requirement stay on screen.
    ///   - manageBlockedHub: Opens the saved hub list, where it can be removed.
    public init(
        flow: PairingFlow,
        exploreWithoutHub: (() -> Void)? = nil,
        blockedHub: SavedHub? = nil,
        manageBlockedHub: (() -> Void)? = nil
    ) {
        self.flow = flow
        self.exploreWithoutHub = exploreWithoutHub
        self.blockedHub = blockedHub
        self.manageBlockedHub = manageBlockedHub
    }

    public var body: some View {
        PairingPage {
            VStack(alignment: .leading, spacing: 16) {
                if let blockedHub {
                    VStack(alignment: .leading, spacing: 8) {
                        PairingProblem(
                            Text("This saved hub needs HTTPS",
                                 comment: "Title shown when a saved hub's address is plain HTTP."),
                            detail: Text("Evener saved this hub at an HTTP address and will not send its token without encryption. Remove it, or pair it again with an HTTPS address.",
                                        comment: "Explains why a saved plain-HTTP hub cannot connect."))
                        HubAddressLine(address: blockedHub.origin.serialized)
                    }
                }
                PairingStepReading(step: flow.step)
            }
        } primary: {
            if offersWaysIn {
                ScanCodeButton(title: scanTitle) { isScanning = true }
            }
        } secondary: {
            if offersWaysIn {
                VStack(spacing: 12) {
                    if let manageBlockedHub, blockedHub != nil {
                        Button(action: manageBlockedHub) {
                            Text("Manage saved hubs",
                                 comment: "Button that opens the saved hub list to remove a hub that cannot connect.")
                                .frame(maxWidth: .infinity)
                        }
                        .buttonStyle(.quiet)
                        .accessibilityIdentifier("pairing.manageSavedHubs")
                    }
                    OtherWaysIn(
                        pasteWasRefused: flow.step == .failed(.unrecognized) && !isScanning,
                        paste: { [flow] text in flow.submit(text) },
                        typeAddress: { flow.enterAddress() },
                        exploreWithoutHub: exploreWithoutHub)
                }
            } else if case .invitation = flow.step {
                Button {
                    flow.cancel()
                } label: {
                    Text("Cancel pairing", comment: "Button that stops waiting for approval of a pairing code.")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.quiet)
            }
        }
        .animation(.default, value: PairingScene(flow.step))
        .sheet(isPresented: $isScanning, onDismiss: scannerDismissed) {
            CodeScannerSheet(
                codeWasRefused: flow.step == .failed(.unrecognized),
                scanned: { [flow, isScanning = $isScanning] text in
                    if flow.submit(text) { isScanning.wrappedValue = false }
                },
                typeAddress: {
                    opensAddressEntryNext = true
                    isScanning = false
                })
        }
        .sheet(isPresented: $flow.isEnteringAddress) {
            AddressEntry(flow: flow)
        }
        .onAppear {
            // A flow left at its last success starts over when it is shown again.
            if case .paired = flow.step { flow.cancel() }
        }
        .evenerTheme()
    }

    /// Whether the screen offers the ways to start pairing: always, except
    /// while an invitation waits and once a hub is paired.
    private var offersWaysIn: Bool {
        switch flow.step {
        case .start, .address, .saving, .failed: true
        case .invitation, .paired: false
        }
    }

    private var scanTitle: LocalizedStringKey {
        switch flow.step {
        case .failed(.expired), .failed(.denied), .failed(.invitationFull), .failed(.codeMismatch), .failed(.envelope):
            "Scan a new code"
        default:
            "Scan pairing code"
        }
    }

    private func scannerDismissed() {
        // A code the scanner refused is not a failure to show once it is closed.
        if flow.step == .failed(.unrecognized) { flow.cancel() }
        if opensAddressEntryNext {
            opensAddressEntryNext = false
            flow.enterAddress()
        }
    }
}

/// What a pairing screen says for a step of the flow.
private struct PairingStepReading: View {
    let step: PairingFlow.Step

    var body: some View {
        switch step {
        case .start, .address, .saving, .failed(.unrecognized):
            WelcomeReading()
        case .invitation(let wait):
            InvitationReading(
                groups: wait.code.groups,
                address: wait.origin.serialized,
                tailnet: wait.tailnet,
                registered: wait.registered,
                hasTrouble: wait.trouble != nil)
        case .paired(let hub, let alreadySaved):
            PairedReading(name: hub.name, address: hub.origin.serialized, alreadySaved: alreadySaved)
        case .failed(let failure):
            FailureReading(failure: failure)
        }
    }
}

/// The screens a pairing flow passes through, for animating from one to the
/// next and not within one.
private enum PairingScene: Equatable {
    case welcome, invitation, paired, failure

    init(_ step: PairingFlow.Step) {
        switch step {
        case .start, .address, .saving, .failed(.unrecognized): self = .welcome
        case .invitation: self = .invitation
        case .paired: self = .paired
        case .failed: self = .failure
        }
    }
}

extension PairingFlow {
    /// Whether address entry is open. Closing it cancels the entry.
    var isEnteringAddress: Bool {
        get {
            if case .address = step { true } else { false }
        }
        set {
            if !newValue, isEnteringAddress { cancel() }
        }
    }
}
