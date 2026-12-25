import AVFAudio
import AppWireTypes
import CoreImage.CIFilterBuiltins
import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

struct PairClientView: View {
    let hub: HubScope
    @State private var pairing: ClientPairing
    @State private var address: String
    @State private var tailnet: Bool
    @State private var showingLink = false
    @State private var audio = SetupSound()
    @State private var soundError = false

    init(hub: HubScope) {
        self.hub = hub
        _pairing = State(initialValue: ClientPairing(session: hub.session))
        _address = State(initialValue: hub.hub.origin.serialized)
        _tailnet = State(initialValue: hub.hub.origin.scheme == .http)
    }

    var body: some View {
        PaperForm {
            if pairing.status.state == "approved" {
                Section {
                    Label("Device approved", systemImage: "checkmark.circle.fill")
                        .accessibilityIdentifier("pairClient.approved")
                    Text("Finish connecting on the other device. You can close this screen.")
                    createButton
                }
            } else if let invite = pairing.issued, let payload = pairing.payload, pairing.status.state == "pending" {
                Section {
                    PairingQR(text: payload.qrText)
                    ShareLink(item: payload.qrText) { Label("Share invitation", systemImage: "square.and.arrow.up") }
                    Button {
                        if audio.playing { audio.stop() }
                        else {
                            do { try audio.play(payload); soundError = false }
                            catch { soundError = true }
                        }
                    } label: {
                        Label(audio.playing ? "Stop setup sound" : "Play setup sound", systemImage: audio.playing ? "stop.fill" : "speaker.wave.2")
                    }
                    if soundError { Text("Couldn’t play through the current audio output.") }
                } header: { Text("Scan on the other device") } footer: {
                    Text("Invitation expires at \(Date(timeIntervalSince1970: Double(invite.expiresAt) / 1000), style: .time). For sound setup, put the receiver in pairing mode near this iPhone’s speaker.")
                }
                if pairing.status.claims.isEmpty {
                    Label("Waiting for a device…", systemImage: "antenna.radiowaves.left.and.right")
                }
                ForEach(pairing.status.claims, id: \.publicKey) { claim in
                    Section {
                        if let code = pairing.comparison(for: claim) {
                            ComparisonCodeView(groups: code.groups)
                            Button("Codes match · Approve device") { Task { await pairing.approve(claim) } }
                                .disabled(pairing.busy || (pairing.selectedKey != nil && pairing.selectedKey != claim.publicKey))
                                .accessibilityIdentifier("pairClient.approve")
                        } else { Text("The reported code doesn’t match this device’s key.") }
                    } header: { Text(verbatim: claim.client) } footer: {
                        Text("Compare all four lines with the code on the device you’re pairing.")
                    }
                }
                if pairing.selectedKey == nil {
                    Button("Cancel invitation", role: .destructive) { pairing.close() }
                }
            } else {
                Section {
                    if pairing.status.state == "expired" { Text("This invitation has expired.") }
                    TextField("Hub address", text: $address)
                        .keyboardType(.URL).textInputAutocapitalization(.never).autocorrectionDisabled()
                    Toggle("Connect over Tailscale", isOn: $tailnet)
                    createButton
                } header: { Text("Device invitation") } footer: {
                    Text("Use an address the other device can reach. You’ll compare codes before it gets access.")
                }
                if hub.isDemo { Text("In the demo, a simulated receiver claims your invitation.") }
                Section {
                    DisclosureGroup("Direct sign-in link", isExpanded: $showingLink) {
                        Text("Anyone with this link can sign in to the hub without approval.")
                        if let link = pairing.directLink, let shared = pairing.sharedLink {
                            PairingQR(text: link)
                            ShareLink(item: shared) { Label("Share sign-in link", systemImage: "square.and.arrow.up") }
                        } else {
                            Button("Get sign-in link") { Task { await discover() } }
                            Text("A sign-in link requires a reachable hub with authentication enabled.")
                        }
                    }
                }
            }
            if let problem = pairing.problem { Text(verbatim: problem).foregroundStyle(Theme.inkSecondary) }
        }
        .navigationTitle("Pair another client")
        .navigationBarTitleDisplayMode(.inline)
        .task { await discover() }
        .task { await pairing.keepLinksWorking(origin: hub.hub.origin.serialized) }
        .task(id: pairing.issued?.invitation) {
            while !Task.isCancelled && pairing.canRefresh {
                await pairing.refresh()
                do { try await Task.sleep(for: .milliseconds(1200)) } catch { break }
            }
        }
        .onChange(of: pairing.status.state) { audio.stop() }
        .onChange(of: pairing.issued?.invitation) { audio.stop() }
        .onDisappear { audio.stop(); pairing.close() }
    }

    private var createButton: some View {
        Button("Create invitation") { Task { await pairing.create(origin: address, tailnet: tailnet) } }
            .accessibilityIdentifier("pairClient.create")
            .disabled(pairing.busy || address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
    }

    private func discover() async {
        let original = hub.hub.origin
        if let found = await pairing.discover(origin: original.serialized), address == original.serialized, !Task.isCancelled {
            address = found.serialized
            if found.scheme != original.scheme { tailnet = found.scheme == .http }
        }
    }
}

private struct PairingQR: View {
    let text: String
    @State private var code: CGImage?

    var body: some View {
        Group {
            if let code {
                Image(code, scale: 1, label: Text("Pairing QR code")).interpolation(.none).resizable().scaledToFit()
                    .accessibilityIdentifier("pairClient.qr")
            } else { ProgressView() }
        }
        .frame(maxWidth: 260).frame(maxWidth: .infinity)
        .privacySensitive()
        .task(id: text) {
            let generator = CIFilter.qrCodeGenerator()
            generator.message = Data(text.utf8)
            if let output = generator.outputImage {
                // A QR quiet zone is measured in modules, independent of screen size.
                let extent = output.extent.insetBy(dx: -4, dy: -4)
                let white = CIImage(color: .white).cropped(to: extent)
                code = CIContext().createCGImage(output.composited(over: white), from: extent)
            }
        }
    }
}

@MainActor @Observable
private final class SetupSound {
    private var engine: AVAudioEngine?
    var playing: Bool { engine != nil }

    func play(_ invitation: PairingInvitation) throws {
        stop()
        let samples = invitation.audioSamples
        let engine = AVAudioEngine()
        let node = AVAudioPlayerNode()
        guard let format = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1),
              let buffer = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: AVAudioFrameCount(samples.count)),
              let channel = buffer.floatChannelData?[0] else { throw CocoaError(.featureUnsupported) }
        buffer.frameLength = buffer.frameCapacity
        samples.withUnsafeBufferPointer { channel.update(from: $0.baseAddress!, count: $0.count) }
        engine.attach(node)
        engine.connect(node, to: engine.mainMixerNode, format: format)
        let session = AVAudioSession.sharedInstance()
        try session.setCategory(.playback, mode: .default)
        try session.setActive(true)
        do { try engine.start() }
        catch {
            try? session.setActive(false, options: .notifyOthersOnDeactivation)
            throw error
        }
        self.engine = engine
        node.scheduleBuffer(buffer, completionCallbackType: .dataPlayedBack) { [weak self, weak engine] _ in
            Task { @MainActor in
                guard let self, self.engine === engine else { return }
                self.stop()
            }
        }
        node.play()
    }

    func stop() {
        guard let engine else { return }
        engine.stop()
        self.engine = nil
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
    }
}
