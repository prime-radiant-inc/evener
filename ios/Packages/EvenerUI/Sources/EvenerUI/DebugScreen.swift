import SwiftUI

#if DEBUG
import AppWire
import AppWireTypes
import EvenerCore
import EvenerDesign
import HubPairing
import Observation
import Synchronization
import UniformTypeIdentifiers
#endif

extension View {
    /// In a debug build launched with `-screen <name>`, shows that debug
    /// screen in place of this view. A release build, and a launch without
    /// the argument, shows this view unchanged.
    ///
    /// `-screen gallery` shows the design gallery. `-galleryPage board`,
    /// `conversation`, or `parts` picks what it opens on, and
    /// `-galleryPart <name>` picks the section of the Parts page (the names
    /// are the cases of `DesignGallery.Part`).
    ///
    /// `-screen pairing`, `pairing-code`, `pairing-manual`, and `hubs` show
    /// the pairing screens in scripted states; `PairingDebugScreen` lists
    /// them all.
    ///
    /// The arguments that open the app itself on the demo hub (`-demo`,
    /// `-session`, `-sheet`, `-push`, `-alert`) are `DebugLaunch`'s.
    func replacedByDebugScreen() -> some View {
        #if DEBUG
        modifier(DebugScreenReplacement())
        #else
        self
        #endif
    }
}

#if DEBUG
private struct DebugScreenReplacement: ViewModifier {
    // Launch arguments of the form `-key value` are read through the
    // argument domain of the standard defaults.
    private let screen = UserDefaults.standard.string(forKey: "screen")
    private let galleryPage = UserDefaults.standard.string(forKey: "galleryPage")
    private let galleryPart = UserDefaults.standard.string(forKey: "galleryPart")

    func body(content: Content) -> some View {
        if screen == "gallery" {
            DesignGallery(
                page: galleryPage.flatMap(DesignGallery.Page.init(rawValue:)) ?? .board,
                part: galleryPart.flatMap(DesignGallery.Part.init(rawValue:)) ?? .marks
            )
        } else if let pairing = PairingDebugScreen(named: screen) {
            pairing
        } else {
            content
        }
    }
}

/// Launch arguments that open the real app, in a debug build, on any screen
/// without tapping there. ios/README.md lists them with examples.
///
/// - `-demo [standard|busy|idle|empty|steady-bands|partial-delete]`: run on the demo hub, with no
///   pairing. The scenario is `standard` when none is named.
///   UI tests also use `approval-testing` for simultaneous requests and
///   a working turn held for input.
/// - `-session <which>`: open a session. `<which>` is a session ref, or one
///   of the demo's named sessions: `working`, `question`, `approval`,
///   `failed`, `long`.
/// - `-sheet <name>`: present `new-session`, `overview` (of the session
///   `-session` names, else the demo's working one), `settings` or `add-hub`.
/// - `-push <what>`: push inside the open conversation its first `delegate`
///   transcript, its first `job` log, or the `evidence` of its first tool
///   call; `evidence:<tool>` the first call of that tool, `evidence:failed`
///   the first that failed. `session:<which>` pushes that session's own
///   transcript, as following a link to it does; `<which>` takes what
///   `-session` takes. Without `-session` the demo's working session
///   is opened.
/// - `-alert`: retry the demo's failed session, which works for a few
///   seconds and then asks for an approval, raising the alert banner.
/// - `-fresh`: run as a fresh install that keeps nothing: no saved hubs, and
///   nothing read from or written to the Keychain, user defaults or disk.
/// - `-reach <state>`: run, fresh, with one saved hub the app cannot talk
///   to, to look at what it says then. `unreachable` never answers,
///   `lost` answers the first connection and drops it when the first conversation is left,
///   `refused` refuses the credential, `app-update` is a hub one protocol
///   version ahead of this app, and `hub-update` one behind.
/// - `-notifications <permission>`: run as if iOS said `undetermined`,
///   `allowed` or `denied` about notifications, without asking iOS and
///   without showing any. Asking, when undetermined, is answered allowed.
/// - `-lateReads <seconds>`: run fresh, and the demo hub answers every
///   conversation read that arrives in its first `<seconds>` only once they
///   have passed, as a slow hub would.
/// - `-backgroundRefresh [seconds]`: each time the app goes to the
///   background, wait `<seconds>` (5 when none is given) and then run the
///   background refresh iOS would run, which the simulator never does.
struct DebugLaunch {
    private var demo: DemoScenario?
    private var session: String?
    private var sheet: String?
    private var push: String?
    private var alert = false
    private var reach: String?
    private var permission: NotificationPermission?
    private var lateReads: Double?
    /// How long after going to the background the refresh runs; nil runs none.
    private(set) var backgroundRefreshDelay: Double?
    private var clipboardURLs: [URL] = []
    /// The app model is built on stores that live in memory only.
    private var startsFresh = false

    init(arguments: [String]) {
        var index = 1
        // The value after a flag, when the next argument is not another flag.
        func value() -> String? {
            guard index + 1 < arguments.count, !arguments[index + 1].hasPrefix("-") else { return nil }
            index += 1
            return arguments[index]
        }
        while index < arguments.count {
            switch arguments[index] {
            case "-demo": demo = Self.scenario(named: value()) ?? .standard
            case "-session": session = value()
            case "-sheet": sheet = value()
            case "-push": push = value()
            case "-alert": alert = true
            case "-fresh": startsFresh = true
            case "-reach": reach = value()
            case "-notifications":
                switch value() {
                case "undetermined": permission = .undetermined
                case "allowed": permission = .allowed
                case "denied": permission = .denied
                default: break
                }
            case "-lateReads": lateReads = value().flatMap(Double.init)
            case "-backgroundRefresh": backgroundRefreshDelay = value().flatMap(Double.init) ?? 5
            case "-clipboardURL":
                if let address = value(), let url = URL(string: address) { clipboardURLs.append(url) }
            default: break
            }
            index += 1
        }
    }

    /// What the app model is built from when the arguments ask for anything
    /// but the app as it ships; nil otherwise.
    @MainActor var dependencies: AppDependencies? {
        guard startsFresh || reach != nil || lateReads != nil else { return nil }
        var dependencies = AppDependencies.fresh
        if let lateReads {
            dependencies.makeDemo = { scenario in
                let demo = DemoHub(scenario: scenario, holdingConversationReads: true)
                Task {
                    try? await Task.sleep(for: .seconds(lateReads))
                    await demo.stopHoldingConversationReads()
                }
                return demo
            }
        }
        struct NoAnswer: Error {}
        switch reach {
        case "unreachable":
            dependencies.connect = Self.connect { throw NoAnswer() }
        case "lost":
            // Answers the first connection, and drops it when the first
            // conversation is left, so that conversation is saved on the phone
            // and the hub is gone for good.
            let demo = DemoHub(scenario: .standard)
            let answered = Mutex(false)
            dependencies.connect = Self.connect {
                let again = answered.withLock { (seen: inout Bool) in defer { seen = true }; return seen }
                if again { throw NoAnswer() }
                return HubLostAfterLeavingConversation(try await demo.dialer())
            }
        case "refused":
            dependencies.connect = Self.connect { throw WireTransportError.unauthorized }
        case "app-update":
            dependencies.connect = Self.connect(DemoHub(scenario: .empty, speaking: .newer).dialer)
        case "hub-update":
            dependencies.connect = Self.connect(DemoHub(scenario: .empty, speaking: .older).dialer)
        default:
            break
        }
        return dependencies
    }

    /// Notifications that stand in for iOS's when the arguments script the
    /// permission; nil otherwise.
    @MainActor var notifications: (any SessionNotifications)? {
        permission.map(ScriptedNotifications.init)
    }

    /// Opens a saved hub's session over `dial` in place of the network.
    private static func connect(_ dial: @escaping WireDialer) -> @MainActor (SavedHub, ClientInfo) throws -> HubSession {
        { hub, client in try HubSession(hub: hub, client: client, dial: dial, http: URLSessionHubHTTPClient()) }
    }

    private static func scenario(named name: String?) -> DemoScenario? {
        switch name {
        case "standard": .standard
        case "busy": .busy
        case "idle": .idle
        case "empty": .empty
        case "approval-testing": .approvalTesting
        case "steady-bands": .steadyBands
        case "queued-approval": .queuedApproval
        case "manager-messages": .managerMessages
        case "paged-activity": .pagedActivity
        case "partial-delete": .partialDelete
        case "transcript-rows": .transcriptRows
        default: nil
        }
    }

    /// Starts the demo if asked, then opens what the arguments name. On the
    /// demo that happens at once, so the first frame already shows it; a
    /// saved hub is waited for.
    @MainActor func apply(to app: AppModel) {
        // The foreground app supplies the URL-only clipboard used by the paste UI test.
        if startsFresh, !clipboardURLs.isEmpty {
            UIPasteboard.general.setItems(clipboardURLs.map { [UTType.url.identifier: $0 as NSURL] },
                                         options: [.localOnly: true, .expirationDate: Date().addingTimeInterval(120)])
        }
        if let demo { app.exploreDemo(demo) }
        if reach != nil {
            // The saved hub whose connection ends the way `-reach` names.
            // Its address is one that never resolves, and nothing dials it.
            Task { @MainActor in
                guard let credential = try? HubCredential(address: "https://studio.example", token: "debug") else {
                    return
                }
                _ = try? await app.hubs.add(credential)
            }
        }
        guard session != nil || sheet != nil || push != nil || alert else { return }
        if app.hub != nil {
            route(app)
        } else {
            Task { @MainActor in
                await Self.until { app.hub != nil }
                route(app)
            }
        }
    }

    @MainActor private func route(_ app: AppModel) {
        guard let hub = app.hub else { return }
        let needsSession = push != nil || sheet == "overview"
        if let ref = sessionRef ?? (needsSession ? DemoHub.ref(of: .working) : nil) {
            app.router.open(ref)
        }
        if let sheet = sheet.flatMap({ Self.sheet(named: $0, selected: app.router.selectedSession) }) {
            app.router.present(sheet)
        }
        guard alert || push != nil else { return }
        Task { @MainActor in
            if alert { await retryFailedSession(on: hub) }
            if let push, let scope = hub.conversation { await Self.push(push, in: scope, router: app.router) }
        }
    }

    private var sessionRef: String? {
        guard let session else { return nil }
        return Self.sessionRef(named: session)
    }

    /// A demo session's name, or a literal ref, as a ref.
    static func sessionRef(named name: String) -> String {
        if name == "transcript-rows" { return DemoHub.transcriptRowsRef }
        return DemoSessionAlias(rawValue: name).map(DemoHub.ref(of:)) ?? name
    }

    private static func sheet(named name: String, selected: String?) -> AppSheet? {
        switch name {
        case "new-session": .newSession
        case "overview": selected.map { .overview(ref: $0) }
        case "settings": .settings
        case "add-hub": .addHub
        default: nil
        }
    }

    @MainActor private func retryFailedSession(on hub: HubScope) async {
        let ref = DemoHub.ref(of: .failed)
        await Self.until { hub.deck.cards.first { $0.ref == ref }?.isAnswerable == true }
        hub.deck.cards.first { $0.ref == ref }?.retry()
    }

    @MainActor private static func push(_ what: String, in scope: SessionScope, router: AppRouter) async {
        switch what {
        case "delegate":
            let observation = scope.delegates.observe(.delegates)
            await until { !scope.delegates.delegates.rows.isEmpty }
            if let delegate = scope.delegates.delegates.rows.first { router.push(.delegate(ref: delegate.childRef)) }
            observation.release()
        case "job":
            let observation = scope.activity.observe(.jobs)
            await until { !scope.activity.jobs.rows.isEmpty }
            if let job = scope.activity.jobs.rows.first {
                router.push(.jobLog(ownerRef: job.ownerRef, jobId: job.jobId))
            }
            observation.release()
        case let what where what.hasPrefix("session:"):
            // `session:<which>` takes a demo session's name or a ref, as
            // `-session` does, and pushes that session's transcript over
            // the open conversation, leaving the opened one selected beneath.
            let named = String(what.dropFirst("session:".count))
            let ref = sessionRef(named: named)
            router.push(.session(ref: ref))
        case let what where what == "evidence" || what.hasPrefix("evidence:"):
            // `evidence:<tool>` picks the first call of that tool;
            // `evidence:failed` the first that failed or exited non-zero.
            let kind = what.split(separator: ":", maxSplits: 1).dropFirst().first.map(String.init)
            await until { firstStepKey(in: scope, kind: kind) != nil }
            if let key = firstStepKey(in: scope, kind: kind) { router.push(.evidence(ref: scope.ref, rowKey: key)) }
        default:
            break
        }
    }

    @MainActor private static func firstStepKey(in scope: SessionScope, kind: String? = nil) -> String? {
        for row in scope.transcript.rows {
            // A delegate call is a row of its own; other calls fold into runs.
            let steps: [TranscriptRow]
            switch row.content {
            case .run(let run): steps = run.steps
            case .activity(let activity) where activity.family == .tool: steps = kind == nil ? [] : [row]
            default: steps = []
            }
            for step in steps {
                guard case .activity(let activity) = step.content else { continue }
                let failed = activity.state == .failed || (activity.exitCode ?? 0) != 0
                if kind == nil || kind == activity.toolName || (kind == "failed" && failed) { return step.key }
            }
        }
        return nil
    }

    /// Returns once `condition` holds or the task is cancelled, checking again
    /// whenever something it read changes.
    @MainActor private static func until(_ condition: @escaping @MainActor () -> Bool) async {
        while !condition() && !Task.isCancelled {
            let waiter = UntilWaiter()
            await withTaskCancellationHandler {
                await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                    guard !Task.isCancelled && !condition() else {
                        continuation.resume()
                        return
                    }
                    waiter.continuation = continuation
                    withObservationTracking {
                        _ = condition()
                    } onChange: {
                        Task { @MainActor in
                            waiter.resume()
                        }
                    }
                }
            } onCancel: {
                Task { @MainActor in
                    waiter.resume()
                }
            }
        }
    }

    @MainActor
    private final class UntilWaiter {
        var continuation: CheckedContinuation<Void, Never>?
        func resume() {
            continuation?.resume()
            continuation = nil
        }
    }
}

/// Notifications for a debug launch that scripts iOS's answer: the
/// permission it was given, a prompt answered allowed, and nothing shown,
/// so a UI test sees each permission state without iOS's own prompt.
@MainActor
private final class ScriptedNotifications: SessionNotifications {
    var opened: (@MainActor (SessionEventTarget) -> Void)?
    private var current: NotificationPermission

    init(_ permission: NotificationPermission) {
        current = permission
    }

    func permission() async -> NotificationPermission { current }

    func requestPermission() async -> NotificationPermission {
        if current == .undetermined { current = .allowed }
        return current
    }

    func post(_ event: SessionEvent) {}
    func withdraw(_ ids: [String]) {}
    func delivered() async -> [String] { [] }
    func setBadge(_ count: Int) {}
    func flush() async {}
}
#endif

#if DEBUG
/// A socket to the demo hub that closes itself just after the person leaves
/// the first conversation, once it is saved, so the hub is gone when they
/// come back to it.
private final class HubLostAfterLeavingConversation: WireTransport {
    private let inner: any WireTransport
    private let dropped = Mutex(false)

    init(_ inner: any WireTransport) { self.inner = inner }

    func send(_ frame: Data) async throws {
        let text = String(decoding: frame, as: UTF8.self)
        let isLeaving = text.contains(WireMethod.threadUnsubscribe.name)
        if isLeaving, !dropped.withLock({ (seen: inout Bool) in defer { seen = true }; return seen }) {
            Task { [inner] in
                try? await Task.sleep(for: .milliseconds(500))
                await inner.close()
            }
        }
        try await inner.send(frame)
    }

    func receive() async throws -> Data { try await inner.receive() }
    func close() async { await inner.close() }
}
#endif
