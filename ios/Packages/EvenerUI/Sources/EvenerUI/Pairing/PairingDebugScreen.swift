#if DEBUG
import EvenerCore
import EvenerDesign
import HubPairing
import OSLog
import Security
import SwiftUI
import Synchronization

/// The pairing screens, each opened directly in a scripted state, for looking
/// at them without doing the flow. Debug builds only.
///
/// `-screen pairing` shows the first screen, `-screen pairing-code` the wait
/// for approval with a sample code, `-screen pairing-manual` address entry,
/// `-screen pairing-scanner` the scanner, and `-screen hubs` the hubs list
/// with sample hubs. `-pairingState <name>` picks a variant of a screen; the
/// names are the cases of `Variant`.
///
/// `-screen pairing-live` is not scripted: it pairs for real, with the
/// Keychain and the network, and lists the hubs it saved.
///
/// `-pairingClipboard <text>` puts that text on the clipboard first, so the
/// paste control has something to paste where `simctl pbcopy` cannot reach.
/// `-pairingClipboard none` empties the clipboard.
struct PairingDebugScreen: View {
    /// A state to open a screen in. Each screen takes the ones that apply to
    /// it and treats any other as its plain state.
    enum Variant: String {
        // pairing
        case explore, refused, expired, denied, full, mismatch, unopened, unsaved, paired
        // pairing-code
        case connecting, unreachable, lost
        // pairing-manual (which also takes `unreachable`)
        case checking, found, notahub, invalid
        // hubs
        case one, empty, adding, renaming, removing
    }

    private enum Screen: String {
        case pairing
        case code = "pairing-code"
        case manual = "pairing-manual"
        case scanner = "pairing-scanner"
        case hubs
        case live = "pairing-live"
    }

    private let screen: Screen
    private let variant: Variant?

    /// Nil when `name` is not one of the pairing screens.
    init?(named name: String?) {
        guard let screen = name.flatMap(Screen.init(rawValue:)) else { return nil }
        self.screen = screen
        variant = UserDefaults.standard.string(forKey: "pairingState").flatMap(Variant.init(rawValue:))
        if let text = UserDefaults.standard.string(forKey: "pairingClipboard") {
            if text == "none" {
                UIPasteboard.general.items = []
            } else {
                UIPasteboard.general.string = text
            }
        }
    }

    var body: some View {
        Group {
            switch screen {
            case .live:
                LivePairing()
            case .scanner:
                CodeScannerSheet(codeWasRefused: variant == .refused, scanned: { _ in }, typeAddress: {})
            case .pairing, .code, .manual, .hubs:
                ScriptedPairing(showsHubs: screen == .hubs, hubsOpening: hubsOpening, offersExploring: variant == .explore) { world in
                    await world.open(screen, variant)
                }
            }
        }
        .task {
            // `-pairingOrientation landscape` turns the window on its side,
            // which simctl cannot do, to look at the wide layout.
            guard UserDefaults.standard.string(forKey: "pairingOrientation") == "landscape" else { return }
            for case let scene as UIWindowScene in UIApplication.shared.connectedScenes {
                scene.requestGeometryUpdate(.iOS(interfaceOrientations: .landscapeRight))
            }
        }
    }

    private var hubsOpening: HubsList.DebugOpening? {
        switch variant {
        case .adding: .adding
        case .renaming: .renaming
        case .removing: .removing
        default: nil
        }
    }

    // MARK: Scripted

    /// A pairing flow and a hubs store with nothing real behind them.
    @MainActor
    private final class World {
        let http = ScriptedHTTP()
        let credentials = SampleCredentialStore()
        let hubs: HubsStore
        let flow: PairingFlow

        init() {
            hubs = HubsStore(credentials: credentials, settings: InMemoryKeyValueStore())
            flow = PairingFlow(hubs: hubs, http: http)
        }

        func open(_ screen: Screen, _ variant: Variant?) async {
            await hubs.load()
            switch screen {
            case .pairing: await openFirstScreen(variant)
            case .code: openCode(variant)
            case .manual: openAddressEntry(variant)
            case .hubs: await saveSampleHubs(variant)
            case .scanner, .live: break
            }
        }

        private func openFirstScreen(_ variant: Variant?) async {
            switch variant {
            case .refused: flow.submit("not a pairing link")
            case .expired: claim(answering: .body(#"{"state":"expired"}"#))
            case .denied: claim(answering: .body(#"{"state":"rejected"}"#))
            case .full: claim(answering: .status(429))
            case .mismatch: claim(answering: .body(#"{"state":"pending","comparison":"0000-0000-0000-0000-0000-0000-0000-0000"}"#))
            case .unopened: claim(answering: .approvedWithUnreadableEnvelope)
            case .unsaved:
                await credentials.refuseSaves()
                flow.submit(Sample.pairingLink)
            case .paired: flow.submit(Sample.pairingLink)
            default: break
            }
        }

        private func openCode(_ variant: Variant?) {
            switch variant {
            case .connecting: claim(answering: .never)
            case .unreachable: claim(answering: .unreachable)
            case .lost: claim(answering: .pendingThenUnreachable)
            default: claim(answering: .pending)
            }
        }

        private func openAddressEntry(_ variant: Variant?) {
            switch variant {
            case .checking:
                http.health = .never
                flow.submit(Sample.address)
            case .found:
                http.health = .hub
                flow.submit(Sample.address)
            case .unreachable:
                http.health = .unreachable
                flow.submit(Sample.address)
            case .notahub:
                http.health = .notAHub
                flow.submit(Sample.address)
            case .invalid:
                flow.enterAddress()
                flow.address = "studio:hub"
                flow.connect()
            default:
                flow.enterAddress()
            }
        }

        private func saveSampleHubs(_ variant: Variant?) async {
            let samples: [(name: String, address: String)] = switch variant {
            case .empty: []
            case .one: [("Studio", "http://studio:9180")]
            default: [("Studio", "http://studio:9180"), ("Workshop", "https://workshop.example"), ("Attic Mac mini", "http://100.64.1.2:9180")]
            }
            for sample in samples {
                guard let credential = try? HubCredential(address: sample.address, token: "sample"),
                      let added = try? await hubs.add(credential)
                else { continue }
                try? await hubs.rename(added.hub.id, to: sample.name)
            }
            if let first = hubs.hubs.first(where: { $0.name == "Studio" }) { hubs.activate(first.id) }
        }

        /// Starts an invitation and has the scripted hub answer its claims.
        private func claim(answering answer: ScriptedHTTP.Claim) {
            http.claim = answer
            flow.submit(Sample.invitation)
            // The hub's replies must carry this device's own code, which is
            // known as soon as the invitation is taken and before any claim
            // is sent.
            if case .invitation(let wait) = flow.step { http.comparison = wait.code.text }
        }
    }

    private struct ScriptedPairing: View {
        let showsHubs: Bool
        let hubsOpening: HubsList.DebugOpening?
        let offersExploring: Bool
        let open: @MainActor (World) async -> Void

        @State private var world = World()
        /// The scripted state is in place, so the screen opens on it and
        /// not on what came before it.
        @State private var isOpen = false

        var body: some View {
            Group {
                if !isOpen {
                    Color.clear
                } else if showsHubs {
                    // The list lives in the Settings sheet; here it stands alone.
                    NavigationStack {
                        hubsList
                    }
                } else {
                    PairingView(flow: world.flow, exploreWithoutHub: offersExploring ? {} : nil)
                }
            }
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            .task {
                await open(world)
                isOpen = true
            }
        }

        private var hubsList: HubsList {
            var list = HubsList(hubs: world.hubs, flow: world.flow)
            list.debugOpening = hubsOpening
            return list
        }
    }

    private enum Sample {
        static let address = "http://studio:9180"
        static let pairingLink = "http://studio:9180/auth/sample"

        /// An invitation to the hub at `address`, on a tailnet: the EVI1
        /// bytes of docs/device-pairing.md as the hub's QR code writes them.
        static var invitation: String {
            let host = Array("studio".utf8)
            let secret = [UInt8](repeating: 0x5A, count: 24)
            let bytes: [UInt8] = Array("EVI1".utf8) + [1, 0x23, 0xDC, UInt8(host.count), 4] + secret + host + Array("/rpc".utf8)
            return "EVENER-INVITE1:" + bytes.map { byte in
                let digits = String(byte, radix: 16)
                return digits.count == 1 ? "0" + digits : digits
            }.joined()
        }
    }

    /// A hub's two unauthenticated routes, answering as a screen needs.
    private final class ScriptedHTTP: HubHTTPClient {
        enum Health {
            case hub, notAHub, unreachable, never
        }

        enum Claim {
            case pending, unreachable, never, pendingThenUnreachable, approvedWithUnreadableEnvelope
            case body(String)
            case status(Int)
        }

        private struct State {
            var health = Health.unreachable
            var claim = Claim.pending
            var comparison = ""
            var claims = 0
        }

        private let state = Mutex(State())

        var health: Health {
            get { state.withLock { $0.health } }
            set { state.withLock { $0.health = newValue } }
        }

        var claim: Claim {
            get { state.withLock { $0.claim } }
            set { state.withLock { $0.claim = newValue } }
        }

        var comparison: String {
            get { state.withLock { $0.comparison } }
            set { state.withLock { $0.comparison = newValue } }
        }

        func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
            if request.url.path == "/api/health" {
                switch health {
                case .hub: return ok(#"{"version":"0.42.0","boot_id":"sample","mobile_api_version":1}"#)
                case .notAHub: return HubHTTPResponse(status: 404, body: Data())
                case .unreachable: throw .unreachable
                case .never: return try await never()
                }
            }
            let (claim, comparison, count) = state.withLock { state in
                state.claims += 1
                return (state.claim, state.comparison, state.claims)
            }
            let pending = #"{"state":"pending","comparison":"\#(comparison)"}"#
            switch claim {
            case .pending: return ok(pending)
            case .pendingThenUnreachable:
                if count == 1 { return ok(pending) }
                throw .unreachable
            case .unreachable: throw .unreachable
            case .never: return try await never()
            case .approvedWithUnreadableEnvelope: return ok(#"{"state":"approved","comparison":"\#(comparison)","envelope":"00"}"#)
            case .body(let body): return ok(body)
            case .status(let status): return HubHTTPResponse(status: status, body: Data())
            }
        }

        private func ok(_ body: String) -> HubHTTPResponse {
            HubHTTPResponse(status: 200, body: Data(body.utf8))
        }

        /// A request that is still in the air until its task is cancelled.
        private func never() async throws(HubHTTPError) -> HubHTTPResponse {
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(3600))
            }
            throw .unreachable
        }
    }

    /// Saved hubs in memory, which can be told to refuse as a Keychain does.
    private actor SampleCredentialStore: HubCredentialStore {
        private let stored = InMemoryHubCredentialStore()
        private var refusesSaves = false

        func refuseSaves() {
            refusesSaves = true
        }

        func hubs() async -> [SavedHub] {
            await stored.hubs()
        }

        func save(_ hub: SavedHub) async throws(HubCredentialStoreError) {
            if refusesSaves { throw .keychain(errSecInteractionNotAllowed) }
            await stored.save(hub)
        }

        func rename(_ id: UUID, to name: String) async throws(HubCredentialStoreError) -> SavedHub {
            try await stored.rename(id, to: name)
        }

        func remove(_ id: UUID) async {
            await stored.remove(id)
        }
    }

    // MARK: Live

    /// Pairing for real: the Keychain, the user defaults and the network. It
    /// shows the first screen until a hub is saved, and the hubs list after.
    ///
    /// `-pairingInput <text>` submits that text at launch, as if it had been
    /// scanned.
    private struct LivePairing: View {
        @MainActor
        private final class App {
            let hubs: HubsStore
            let flow: PairingFlow

            init() {
                let dependencies = AppDependencies.production
                hubs = HubsStore(credentials: dependencies.credentials, settings: dependencies.keyValues, persistence: dependencies.persistence)
                flow = PairingFlow(hubs: hubs, http: URLSessionHubHTTPClient())
            }
        }

        @State private var app = App()

        var body: some View {
            Group {
                switch app.hubs.phase {
                case .loading:
                    Color.clear
                case .unavailable(let error):
                    Text(verbatim: "The saved hubs could not be read: \(error)")
                        .textStyle(.message)
                        .padding()
                case .ready:
                    if app.hubs.activeHub == nil {
                        PairingView(flow: app.flow)
                    } else {
                        NavigationStack {
                            HubsList(hubs: app.hubs, flow: app.flow)
                        }
                        .safeAreaInset(edge: .bottom) {
                            if let hub = app.hubs.activeHub {
                                CredentialCheck(hub: hub)
                            }
                        }
                    }
                }
            }
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            .task {
                // What the Keychain holds before the store loads, so a log
                // shows whether a launch found hubs left by a deleted copy
                // of the app and what loading did with them.
                let log = Logger(subsystem: "com.primeradiant.evener.ios", category: "pairing-live")
                do {
                    let found = try await KeychainHubCredentialStore().hubs().count
                    log.notice("before loading: the Keychain holds \(found, privacy: .public) hub(s)")
                } catch {
                    log.notice("before loading: the Keychain could not be read: \(String(describing: error), privacy: .public)")
                }
                await app.hubs.load()
                log.notice("after loading: phase \(String(describing: app.hubs.phase), privacy: .public), \(app.hubs.hubs.count, privacy: .public) hub(s)")
                if let input = UserDefaults.standard.string(forKey: "pairingInput") {
                    app.flow.submit(input)
                }
            }
            .onChange(of: app.flow.step) { _, step in
                // Facts only: a step's description shows origins and names, never a token.
                let log = Logger(subsystem: "com.primeradiant.evener.ios", category: "pairing-live")
                log.notice("step: \(Self.describe(step), privacy: .public)")
            }
        }

        private static func describe(_ step: PairingFlow.Step) -> String {
            switch step {
            case .start: "start"
            case .address(let status): "address \(status)"
            case .saving(let origin): "saving \(origin)"
            case .invitation(let wait): "invitation \(wait.origin) code \(wait.code) registered \(wait.registered) trouble \(String(describing: wait.trouble))"
            case .paired(let hub, let alreadySaved): "paired \(hub.origin) alreadySaved \(alreadySaved)"
            case .failed(let failure): "failed \(failure)"
            }
        }
    }

    /// Whether the active hub accepts the credential read back from the
    /// Keychain: the answer of one of its authenticated routes. A hub answers
    /// 200 to its own token and 401 to anything else.
    private struct CredentialCheck: View {
        let hub: SavedHub

        @State private var answer = "…"

        var body: some View {
            Text(verbatim: "debug: \(hub.origin.serialized) answers the saved credential with \(answer)")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
                .padding(Metrics.pageMargin)
                .frame(maxWidth: .infinity, alignment: .leading)
                .task(id: hub) {
                    var request = URLRequest(url: hub.origin.url(path: "/api/debug/subscriptions"))
                    request.setValue("Bearer \(hub.token)", forHTTPHeaderField: "Authorization")
                    request.timeoutInterval = 5
                    do {
                        let (_, response) = try await URLSession.shared.data(for: request)
                        answer = "HTTP \((response as? HTTPURLResponse)?.statusCode ?? 0)"
                    } catch {
                        answer = "no answer"
                    }
                }
        }
    }
}
#endif
