import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import Observation
import Testing

struct NeverSettled: Error {}

/// Returns once `condition` holds, checking again whenever something it read
/// changes. A regression fails instead of hanging the run, naming the wait:
/// the test's time limit cancels it, and a test without one gives up at
/// `waitBackstop()`. Either way it records an issue and throws.
@MainActor
func settled(
    _ what: String,
    sourceLocation: SourceLocation = #_sourceLocation,
    _ condition: @escaping @MainActor () -> Bool
) async throws {
    let deadline = waitBackstop().map { ContinuousClock.now + $0 }
    while true {
        let (changes, changed) = AsyncStream.makeStream(of: Void.self)
        let holds = withObservationTracking {
            condition()
        } onChange: {
            changed.yield()
            changed.finish()
        }
        if holds { return }
        if Task.isCancelled {
            Issue.record("never settled before the test's time limit: \(what)", sourceLocation: sourceLocation)
            throw CancellationError()
        }
        if let deadline, ContinuousClock.now >= deadline {
            Issue.record("never settled: \(what)", sourceLocation: sourceLocation)
            throw NeverSettled()
        }
        // A change wakes the check at once; the short wait covers facts that
        // are not observable, such as a hub's own state.
        await withTaskGroup(of: Void.self) { group in
            group.addTask { for await _ in changes { return } }
            group.addTask { try? await Task.sleep(for: .milliseconds(25)) }
            await group.next()
            group.cancelAll()
        }
    }
}

/// An app model whose hubs are demo hubs on a clock the test moves.
@MainActor
final class AppHarness {
    /// The demo hubs' time: agents work only as a test advances it.
    let clock = SteppedClock()
    let persistence: any Persistence
    // The mark of an app that has run before, so saved hubs are kept.
    let keyValues = InMemoryKeyValueStore(["hubs.installed": "yes"])
    let credentials: InMemoryHubCredentialStore
    let saved: [SavedHub]
    /// The demo hub behind each saved hub, by the saved hub's id.
    let demos: [UUID: DemoHub]
    let app: AppModel
    private let dependencies: AppDependencies

    /// - Parameters:
    ///   - scenarios: one saved hub per scenario, each a demo hub of its own;
    ///     none leaves the app at its first run.
    ///   - appClock: the app's own time, real unless a test moves it.
    ///   - connect: opens a saved hub's session, in place of its demo hub.
    init(
        saved scenarios: [DemoScenario] = [],
        appClock: any SessionClock = SystemSessionClock(),
        persistence: any Persistence = InMemoryPersistence(),
        notifications: RecordingNotifications? = nil,
        connect: (@MainActor (SavedHub, ClientInfo) throws -> HubSession)? = nil
    ) throws {
        var hubs: [SavedHub] = []
        var demos: [UUID: DemoHub] = [:]
        for (index, scenario) in scenarios.enumerated() {
            let hub = try SavedHub(
                name: "Hub \(index + 1)",
                credential: HubCredential(address: "https://hub\(index + 1).test", token: DemoHub.token))
            hubs.append(hub)
            demos[hub.id] = DemoHub(scenario: scenario, clock: clock)
        }
        saved = hubs
        self.persistence = persistence
        self.demos = demos
        credentials = InMemoryHubCredentialStore(hubs: hubs)
        var dependencies = AppDependencies(
            credentials: credentials,
            keyValues: keyValues,
            persistence: persistence,
            http: RecordingHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1"),
            clock: appClock)
        dependencies.connect = connect ?? { hub, client in
            guard let demo = demos[hub.id] else { throw NeverSettled() }
            return try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http, clock: appClock)
        }
        dependencies.makeDemo = { [clock] scenario in DemoHub(scenario: scenario, clock: clock) }
        dependencies.notifications = notifications
        self.dependencies = dependencies
        app = AppModel(dependencies: dependencies)
    }

    /// Another app on this one's persistence, saved hubs and demo hubs, as
    /// the app is after a relaunch, with notifications of its own.
    /// `inBackground` launches it as iOS does for a background refresh: with
    /// no scene, so nothing ever tells it the scene is in front.
    func relaunched(notifications: RecordingNotifications? = nil, inBackground: Bool = false) -> AppModel {
        var next = dependencies
        next.notifications = notifications
        return AppModel(dependencies: next, activity: inBackground ? .background : .active)
    }

    /// An app running on the demo hub, its Board loaded.
    static func exploring(
        _ scenario: DemoScenario = .standard, appClock: any SessionClock = SystemSessionClock(),
        notifications: RecordingNotifications? = nil
    ) async throws -> (AppHarness, HubScope) {
        let harness = try AppHarness(appClock: appClock, notifications: notifications)
        await harness.app.start()
        harness.app.exploreDemo(scenario)
        let hub = try #require(harness.app.hub)
        // The deck follows the Board a step behind it.
        try await settled("the Board loads") {
            hub.board.loaded && hub.board.manifest != nil
                && hub.deck.cards.map(\.ref) == hub.board.bands.needsYou.map(\.ref)
        }
        return (harness, hub)
    }

    /// Moves the demo hubs' time forward a step at a time until `condition`
    /// holds, so their agents work through whatever stands before it.
    func advancing(
        until what: String,
        step: Duration = .seconds(2),
        sourceLocation: SourceLocation = #_sourceLocation,
        _ condition: @escaping @MainActor () -> Bool
    ) async throws {
        let deadline = waitBackstop().map { ContinuousClock.now + $0 }
        while !condition() {
            if Task.isCancelled {
                Issue.record("never settled before the test's time limit: \(what)", sourceLocation: sourceLocation)
                throw CancellationError()
            }
            if let deadline, ContinuousClock.now >= deadline {
                Issue.record("never settled while the demo's time advanced: \(what)", sourceLocation: sourceLocation)
                throw NeverSettled()
            }
            clock.advance(by: step)
            // Give the hub and the stores a moment to take the step in
            // before the next one, so time does not outrun the work.
            try? await Task.sleep(for: .milliseconds(10))
        }
    }
}

extension SessionScope {
    /// The texts of the person's recorded messages, in order.
    var recordedMessages: [String] {
        transcript.rows.compactMap { row in
            if case .user(let message) = row.content { return message.text }
            return nil
        }
    }

    /// How many recorded items the thread holds.
    var recordedItemCount: Int {
        thread.model?.turns.reduce(0) { $0 + $1.items.count } ?? 0
    }
}
