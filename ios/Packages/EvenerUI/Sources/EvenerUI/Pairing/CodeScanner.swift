import AVFoundation
import EvenerDesign
import SwiftUI
import VisionKit

/// The sheet that scans the pairing code. Without a camera it can use, it
/// says why and offers the other ways in, so nobody is left at a dead end.
struct CodeScannerSheet: View {
    /// The last code scanned was not a pairing code.
    let codeWasRefused: Bool
    /// Takes the text of a scanned code, or of a pasted link.
    let scanned: @MainActor @Sendable (String) -> Void
    let typeAddress: () -> Void

    @State private var camera = CameraAccess.current
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.openURL) private var openURL

    var body: some View {
        NavigationStack {
            Group {
                switch camera {
                case .granted:
                    LiveScanner(codeWasRefused: codeWasRefused, scanned: scanned) {
                        camera = .unsupported
                    }
                case .undetermined:
                    // The system's own question is on screen; nothing of ours competes with it.
                    Theme.paper
                case .denied:
                    CameraUnavailable(
                        title: "Camera access is off",
                        explanation: "Evener needs the camera to scan the code. Turn it on in Settings, or pair another way.",
                        pasteWasRefused: codeWasRefused,
                        scanned: scanned,
                        typeAddress: typeAddress
                    ) {
                        Button {
                            if let settings = URL(string: UIApplication.openSettingsURLString) { openURL(settings) }
                        } label: {
                            Label {
                                Text("Open Settings", comment: "Button that opens this app's page in the Settings app.")
                            } icon: {
                                Image(systemName: "gear")
                            }
                            .frame(maxWidth: .infinity)
                        }
                        .buttonStyle(.ink)
                    }
                case .restricted:
                    CameraUnavailable(
                        title: "The camera is restricted",
                        explanation: "This iPhone does not let apps use the camera. Pair another way.",
                        pasteWasRefused: codeWasRefused,
                        scanned: scanned,
                        typeAddress: typeAddress
                    ) {}
                case .unsupported:
                    CameraUnavailable(
                        title: "No camera to scan with",
                        explanation: "This device cannot scan codes. Pair another way.",
                        pasteWasRefused: codeWasRefused,
                        scanned: scanned,
                        typeAddress: typeAddress
                    ) {}
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            .navigationTitle(Text("Scan pairing code", comment: "Title of the sheet that scans the pairing code."))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(role: .cancel) {
                        dismiss()
                    } label: {
                        Label {
                            Text("Cancel", comment: "Button that closes the scanner.")
                        } icon: {
                            Image(systemName: "xmark")
                        }
                    }
                }
            }
        }
        .task {
            if camera == .undetermined {
                camera = await AVCaptureDevice.requestAccess(for: .video) ? .granted : .denied
            }
        }
        .onChange(of: scenePhase) {
            // Access may have been given in Settings while the app was away.
            if scenePhase == .active, camera != .undetermined { camera = .current }
        }
        .evenerTheme()
    }
}

/// Whether the scanner may use a camera.
private enum CameraAccess: Equatable {
    case undetermined, granted, denied, restricted
    /// The device cannot scan at all: it has no usable camera.
    case unsupported

    @MainActor static var current: CameraAccess {
        guard DataScannerViewController.isSupported else { return .unsupported }
        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized: return .granted
        case .notDetermined: return .undetermined
        case .restricted: return .restricted
        case .denied: return .denied
        @unknown default: return .denied
        }
    }
}

// MARK: Scanning

private struct LiveScanner: View {
    let codeWasRefused: Bool
    let scanned: @MainActor @Sendable (String) -> Void
    let becameUnavailable: () -> Void

    var body: some View {
        VStack(spacing: 20) {
            DataScanner(scanned: scanned, becameUnavailable: becameUnavailable)
                .clipShape(RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous))
                .accessibilityLabel(Text("Camera", comment: "Accessibility label of the live camera view in the scanner."))
            Group {
                if codeWasRefused {
                    Text("That is not an Evener pairing code. Scan the one under Pair a phone.",
                         comment: "Shown in the scanner when the scanned code is not a pairing code.")
                } else {
                    Text("Point the camera at the code under Pair a phone.",
                         comment: "Hint under the live camera view in the scanner.")
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .multilineTextAlignment(.center)
            .fixedSize(horizontal: false, vertical: true)
        }
        .padding(.horizontal, Metrics.pageMargin)
        .padding(.top, 8)
        .padding(.bottom, 20)
    }
}

/// VisionKit's data scanner, reading QR codes only.
private struct DataScanner: UIViewControllerRepresentable {
    let scanned: @MainActor @Sendable (String) -> Void
    let becameUnavailable: () -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(scanned: scanned, becameUnavailable: becameUnavailable)
    }

    func makeUIViewController(context: Context) -> DataScannerViewController {
        let scanner = DataScannerViewController(
            recognizedDataTypes: [.barcode(symbologies: [.qr])],
            qualityLevel: .balanced,
            recognizesMultipleItems: false,
            isHighFrameRateTrackingEnabled: false,
            isPinchToZoomEnabled: true,
            isGuidanceEnabled: false,
            isHighlightingEnabled: true)
        scanner.delegate = context.coordinator
        return scanner
    }

    func updateUIViewController(_ scanner: DataScannerViewController, context: Context) {
        context.coordinator.scanned = scanned
        context.coordinator.becameUnavailable = becameUnavailable
        guard !scanner.isScanning else { return }
        do {
            try scanner.startScanning()
        } catch {
            becameUnavailable()
        }
    }

    static func dismantleUIViewController(_ scanner: DataScannerViewController, coordinator: Coordinator) {
        scanner.stopScanning()
    }

    @MainActor
    final class Coordinator: DataScannerViewControllerDelegate {
        var scanned: @MainActor @Sendable (String) -> Void
        var becameUnavailable: () -> Void

        init(scanned: @escaping @MainActor @Sendable (String) -> Void, becameUnavailable: @escaping () -> Void) {
            self.scanned = scanned
            self.becameUnavailable = becameUnavailable
        }

        func dataScanner(_ dataScanner: DataScannerViewController, didAdd addedItems: [RecognizedItem], allItems: [RecognizedItem]) {
            for case .barcode(let code) in addedItems {
                if let text = code.payloadStringValue { scanned(text) }
            }
        }

        func dataScanner(
            _ dataScanner: DataScannerViewController,
            becameUnavailableWithError error: DataScannerViewController.ScanningUnavailable
        ) {
            becameUnavailable()
        }
    }
}

// MARK: No camera

/// Why the camera cannot be used, and the other ways to pair.
private struct CameraUnavailable<Remedy: View>: View {
    let title: LocalizedStringKey
    let explanation: LocalizedStringKey
    let pasteWasRefused: Bool
    let scanned: @MainActor @Sendable (String) -> Void
    let typeAddress: () -> Void
    @ViewBuilder let remedy: Remedy

    var body: some View {
        PairingPage {
            VStack(alignment: .leading, spacing: 0) {
                Image(systemName: "camera")
                    .font(.system(.largeTitle, design: .default, weight: .regular))
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityHidden(true)
                PairingTitle(title)
                    .padding(.top, 20)
                PairingBody(explanation)
                    .padding(.top, 12)
            }
        } primary: {
            remedy
        } secondary: {
            OtherWaysIn(pasteWasRefused: pasteWasRefused, paste: scanned, typeAddress: typeAddress, exploreWithoutHub: nil)
        }
    }
}
