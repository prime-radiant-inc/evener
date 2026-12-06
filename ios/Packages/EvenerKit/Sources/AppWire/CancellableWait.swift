import Synchronization

/// Suspends on a continuation that the caller stores under its own lock, and
/// gives up with `cancelledValue` when the waiting task is cancelled.
///
/// `register` runs once, under the caller's lock, with an id for this wait:
/// it returns a value to finish at once, or nil after storing the
/// continuation under that id. `unregister` runs under the caller's lock and
/// removes the continuation stored for an id, if it is still there.
///
/// Both run while this wait's own lock is held, so a cancellation can never
/// slip between deciding to wait and storing the continuation.
func cancellableWait<T: Sendable>(
    cancelledValue: T,
    register: (ObjectIdentifier, CheckedContinuation<T, Never>) -> T?,
    unregister: @escaping @Sendable (ObjectIdentifier) -> CheckedContinuation<T, Never>?
) async -> T {
    let token = WaitToken()
    let id = ObjectIdentifier(token)
    return await withTaskCancellationHandler {
        await withCheckedContinuation { (continuation: CheckedContinuation<T, Never>) in
            let immediate = token.cancelled.withLock { isCancelled -> T? in
                isCancelled ? cancelledValue : register(id, continuation)
            }
            if let immediate { continuation.resume(returning: immediate) }
        }
    } onCancel: {
        let waiter = token.cancelled.withLock { isCancelled -> CheckedContinuation<T, Never>? in
            isCancelled = true
            return unregister(id)
        }
        waiter?.resume(returning: cancelledValue)
    }
}

/// One wait's identity and cancellation flag. It lives until the wait ends,
/// so its identifier is unique among waits in progress.
private final class WaitToken: Sendable {
    let cancelled = Mutex(false)
}
