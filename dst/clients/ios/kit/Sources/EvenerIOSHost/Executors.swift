import SimScheduler
@_spi(ExperimentalCustomExecutors) import _Concurrency

/// The main actor's executor and the one behind tasks without an actor: both
/// hand every job to the scheduler, which runs them on the host's thread.
struct SimExecutors: ExecutorFactory {
    static let mainExecutor: any MainExecutor = SimMainExecutor()
    static let defaultExecutor: any TaskExecutor = SimTaskExecutor()

    /// Call before the first task is made.
    static func install() {
        sim_scheduler_install()
        _createExecutors(factory: Self.self)
    }
}

private final class SimMainExecutor: MainExecutor {
    var isMainExecutor: Bool { true }

    func enqueue(_ job: consuming ExecutorJob) {
        let executor = unsafeBitCast(asUnownedSerialExecutor(), to: (UnsafeMutableRawPointer, UInt).self)
        sim_scheduler_enqueue_serial(
            unsafeBitCast(UnownedJob(job), to: UnsafeMutableRawPointer.self), executor.0, executor.1)
    }

    // The host has one thread, and that is the main actor's.
    func checkIsolated() {}
    func isIsolatingCurrentContext() -> Bool? { true }

    // The host drains the scheduler itself.
    func run() throws { fatalError("the host runs its own loop") }
    func stop() {}
}

private final class SimTaskExecutor: TaskExecutor {
    func enqueue(_ job: consuming ExecutorJob) {
        sim_scheduler_enqueue_serial(unsafeBitCast(UnownedJob(job), to: UnsafeMutableRawPointer.self), nil, 0)
    }
}
