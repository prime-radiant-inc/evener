import Foundation
import SimScheduler

/// Shadows Dispatch's class of this name inside EvenerCore. The app gives
/// each blocking store a queue of its own; here every one of them hands its
/// jobs to the host's scheduler, so they run in the simulator's order on its
/// one thread.
final class DispatchSerialQueue: SerialExecutor {
    init(label: String) {}

    func enqueue(_ job: UnownedJob) {
        // An UnownedSerialExecutor is the runtime's two-word executor reference.
        let executor = unsafeBitCast(asUnownedSerialExecutor(), to: (identity: UnsafeMutableRawPointer, implementation: UInt).self)
        sim_scheduler_enqueue_serial(
            unsafeBitCast(job, to: UnsafeMutableRawPointer.self), executor.identity, executor.implementation)
    }

    func asUnownedSerialExecutor() -> UnownedSerialExecutor {
        UnownedSerialExecutor(ordinary: self)
    }

    /// The jobs of one queue never overlap, because the process has one
    /// thread and a job runs to its next suspension before another starts.
    func checkIsolated() {}
}
