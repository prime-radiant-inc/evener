import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import HubPairing

struct Abandoned: Error {}

/// One launch of the app on one phone, wired as `EvenerRootView` and
/// `AppLaunch` wire it.
@MainActor
final class Phone {
    let device: Device
    let app: AppModel
    let screen: Screen
    private var hidden = false

    /// How each start that finished ended, by the slot its action named.
    var starts: [(slot: String, result: JSON)] = []
    /// Actions that ended after their own request had been answered.
    var ended: [JSON] = []
    private var nextAct = 0
    /// Whether a waiting message's action is running (`WaitingMessages.busy`).
    var waitingBusy = false
    /// The messages whose fork is on its way (`PersonBubble.forking`).
    var forking: Set<String> = []

    private struct Waiter {
        let id: Int
        let condition: @MainActor () -> Bool
        let continuation: CheckedContinuation<Bool, any Error>
        let timer: Int
    }
    private var waiters: [Waiter] = []
    private var nextWaiter = 0

    init(device: Device, credential: HubCredential) {
        self.device = device
        var dependencies = AppDependencies(
            credentials: device, keyValues: device,
            persistence: FilePersistence(directory: URL(filePath: device.root + "/Evener", directoryHint: .isDirectory)),
            http: device, client: ClientInfo(name: "evener-ios", version: "0"), clock: device)
        dependencies.conversationCacheDirectory = URL(
            filePath: device.root + "/EvenerHistory", directoryHint: .isDirectory)
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: device.dialer(for: hub), http: device, clock: device)
        }
        app = AppModel(dependencies: dependencies, activity: .active)
        screen = Screen(app: app, device: device)
        let paired = device.profile.keychain.contains {
            $0.origin == credential.origin && $0.token == credential.token
        }
        Task { [app] in
            await app.start()
            // Where pairing ends: the hub is saved and becomes the active one.
            if !paired { _ = try? await app.hubs.add(credential) }
        }
        Task { [app] in await app.sceneChanged(to: .active) }
    }

    // MARK: The scene

    func setVisible(_ visible: Bool) {
        device.frozen = false
        guard visible == hidden else { return }
        hidden = !visible
        Task { [app] in
            await app.sceneChanged(to: .inactive)
            await app.sceneChanged(to: visible ? .active : .background)
        }
    }

    /// iOS wakes the app in the background to refresh.
    func refreshInBackground() -> Bool {
        guard hidden, !device.frozen else { return false }
        Task { [app] in await app.refreshInBackground() }
        return true
    }

    /// Lets go of everything the dead app holds, so its memory comes back.
    func tearDown() {
        screen.close()
        for waiter in waiters { waiter.continuation.resume(returning: false) }
        waiters = []
        Task { [app] in
            for hub in app.hubs.hubs { try? await app.hubs.remove(hub.id) }
            await app.sceneChanged(to: .background)
        }
    }

    // MARK: Actions

    /// Runs one action. Its result is there once the app settles, unless the
    /// action waits for the hub. A person does one thing at a time, so an
    /// earlier action still watching the screen is given up.
    func act(_ action: JSON) -> () -> JSON {
        for waiter in waiters {
            device.cancelTimer(waiter.timer)
            waiter.continuation.resume(throwing: Abandoned())
        }
        waiters = []
        nextAct += 1
        let id = nextAct
        var result: JSON?
        var answered = false
        Task {
            let outcome = await perform(action)
            if answered, case .object(let members) = outcome {
                ended.append(.object([("act", .int(id))] + members))
            } else {
                result = outcome
            }
        }
        return {
            answered = true
            return result ?? ["taken": false, "pending": true, "act": .int(id)]
        }
    }

    /// Waits until `condition` holds, as a person watches the screen for it,
    /// and gives up after `seconds`. Throws `Abandoned` when the person turns
    /// to something else first.
    func see(within seconds: Int = 5, _ condition: @escaping @MainActor () -> Bool) async throws -> Bool {
        if condition() { return true }
        guard device.alive else { return false }
        nextWaiter += 1
        let id = nextWaiter
        return try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Bool, any Error>) in
            let timer = device.at(device.time + seconds * 1_000_000) { [weak self] in
                MainActor.assumeIsolated { self?.endWait(id, false) }
            }
            waiters.append(Waiter(id: id, condition: condition, continuation: continuation, timer: timer))
        }
    }

    private func endWait(_ id: Int, _ seen: Bool) {
        guard let index = waiters.firstIndex(where: { $0.id == id }) else { return }
        waiters.remove(at: index).continuation.resume(returning: seen)
    }

    /// What the views and the person do once the app has settled. Returns
    /// whether it gave the app more to do.
    func update() -> Bool {
        guard device.alive, !device.frozen else { return false }
        var changed = screen.update()
        for waiter in waiters where waiter.condition() {
            device.cancelTimer(waiter.timer)
            endWait(waiter.id, true)
            changed = true
        }
        return changed
    }
}
