import EvenerDesign
import SwiftUI

/// The primary way in: scanning the code.
struct ScanCodeButton: View {
    let title: LocalizedStringKey
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Label(title, systemImage: "qrcode.viewfinder")
                .frame(maxWidth: .infinity)
        }
        .buttonStyle(.ink)
        .accessibilityIdentifier("pairing.scan")
    }
}

/// The quieter ways in: pasting a pairing link, typing an address, and,
/// when the app offers it, looking around without a hub.
struct OtherWaysIn: View {
    /// The last pasted text was not a link, an invitation or an address.
    let pasteWasRefused: Bool
    let paste: @MainActor @Sendable (String) -> Void
    let typeAddress: () -> Void
    let exploreWithoutHub: (() -> Void)?

    var body: some View {
        VStack(spacing: 12) {
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 12) {
                    pasteButton
                    typeButton
                }
                VStack(spacing: 12) {
                    pasteButton
                    typeButton
                }
            }
            if pasteWasRefused {
                Text("That was not a pairing link. Copy the link under Clients on your computer, then paste it here.",
                     comment: "Shown under the Paste button when the pasted text is not a pairing link.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            if let exploreWithoutHub {
                Button(action: exploreWithoutHub) {
                    Text("Explore without a hub", comment: "Button that opens the app with sample content and no hub.")
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("pairing.explore")
            }
        }
    }

    private var pasteButton: some View {
        PairingLinkPasteButton(paste: paste)
            .accessibilityLabel(Text("Paste pairing link", comment: "Accessibility label of the Paste button on the pairing screen."))
    }

    private var typeButton: some View {
        Button(action: typeAddress) {
            Text("Enter address", comment: "Button that opens entry of a hub's address and token.")
                // The weight of the paste control's label, which the system
                // sets, so the two read as a pair.
                .fontWeight(.regular)
                // One line, so that side by side is chosen only when the
                // label fits beside the paste control.
                .lineLimit(1)
                .fixedSize()
                .frame(maxWidth: .infinity)
        }
        .buttonStyle(.quiet)
        .accessibilityIdentifier("pairing.enterAddress")
    }
}

/// The system's paste control, dressed as a quiet button. Because the person
/// taps the system's own control, reading the clipboard raises no permission
/// prompt. The system keeps it disabled while the clipboard holds no text.
struct PairingLinkPasteButton: UIViewRepresentable {
    let paste: @MainActor @Sendable (String) -> Void

    func makeCoordinator() -> Target {
        Target(paste: paste)
    }

    func makeUIView(context: Context) -> UIPasteControl {
        let configuration = UIPasteControl.Configuration()
        configuration.displayMode = .labelOnly
        configuration.cornerStyle = .capsule
        configuration.baseBackgroundColor = UIColor(Theme.wash)
        configuration.baseForegroundColor = UIColor(Theme.ink)
        let control = UIPasteControl(configuration: configuration)
        control.target = context.coordinator
        return control
    }

    func updateUIView(_ control: UIPasteControl, context: Context) {
        context.coordinator.paste = paste
    }

    /// As wide as it is offered, like the button beside it, and never
    /// shorter than a tap target.
    func sizeThatFits(_ proposal: ProposedViewSize, uiView control: UIPasteControl, context: Context) -> CGSize? {
        let natural = control.intrinsicContentSize
        return CGSize(width: proposal.width ?? natural.width, height: max(natural.height, Metrics.minimumTarget))
    }

    /// What the paste control pastes into: it takes text, and hands the
    /// first piece to the pairing flow.
    @MainActor
    final class Target: NSObject, UIPasteConfigurationSupporting {
        var paste: @MainActor @Sendable (String) -> Void
        var pasteConfiguration: UIPasteConfiguration? = UIPasteConfiguration(forAccepting: NSString.self)

        init(paste: @escaping @MainActor @Sendable (String) -> Void) {
            self.paste = paste
        }

        func canPaste(_ itemProviders: [NSItemProvider]) -> Bool {
            itemProviders.contains { $0.canLoadObject(ofClass: NSString.self) }
        }

        func paste(itemProviders: [NSItemProvider]) {
            guard let provider = itemProviders.first(where: { $0.canLoadObject(ofClass: NSString.self) }) else { return }
            let paste = paste
            // The provider answers on a queue of its own.
            _ = provider.loadObject(ofClass: NSString.self) { text, _ in
                guard let text = text as? String else { return }
                Task { @MainActor in paste(text) }
            }
        }
    }
}
