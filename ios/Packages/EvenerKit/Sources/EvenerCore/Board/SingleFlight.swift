/// Runs one async job at a time on request. Port of
/// `mobile-native/src/singleFlight.ts`.
///
/// Requests made while a run is in flight, or while `idle` says the owner is
/// busy, coalesce into one trailing run. `drain()` lets the owner retry once
/// its state settles, `settle()` drops a pending request the owner satisfied
/// another way, and `abandon()` stops counting the run in flight, whose late
/// end must then not disturb its replacement.
@MainActor
final class SingleFlight {
    private var requested = false
    private(set) var running = false
    private var generation = 0
    private var abandonments = 0
    private var waiters: [CheckedContinuation<Void, Never>] = []
    private var flight: Task<Void, Never>?
    private let run: @MainActor () async -> Void
    private let idle: @MainActor () -> Bool

    init(run: @escaping @MainActor () async -> Void, idle: @escaping @MainActor () -> Bool = { true }) {
        self.run = run
        self.idle = idle
    }

    func request() {
        requested = true
        drain()
    }

    func drain() {
        guard requested, !running, idle() else { return }
        requested = false
        running = true
        generation += 1
        let generation = generation
        flight = Task { [weak self, run] in
            await run()
            guard let self, generation == self.generation else { return }
            self.running = false
            self.flight = nil
            self.wakeWaiters()
            self.drain()
        }
    }

    func settle() {
        requested = false
        wakeWaiters()
    }

    /// Stops counting the run in flight and returns every waiter: the run's
    /// end will never wake them, and the owner may be about to drop this.
    func abandon() {
        generation += 1
        abandonments += 1
        running = false
        flight?.cancel()
        flight = nil
        wakeWaiters()
    }

    /// Returns the next time nothing runs and nothing is requested: at once
    /// when idle, else after the queued work finishes. Also returns when the
    /// work is abandoned, so no waiter outlives it.
    func settled() async {
        let abandonedBefore = abandonments
        while requested || running, abandonments == abandonedBefore {
            await withCheckedContinuation { waiters.append($0) }
        }
    }

    private func wakeWaiters() {
        let woken = waiters
        waiters.removeAll()
        for waiter in woken { waiter.resume() }
    }
}
