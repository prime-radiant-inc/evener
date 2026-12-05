/// The clients' capped exponential backoff for retrying a failed read or
/// reconnecting: no wait before the first try, then `base` doubling after
/// each consecutive failure, never more than `cap`. With the defaults that is
/// 0, 1, 2, 4, 8, 16, then 30 seconds (mobile-native's reconnectDelay, the
/// reference client's history paging and session activity retries).
public enum RetryBackoff {
    public static func delay(
        afterFailures failures: Int,
        base: Duration = .seconds(1),
        cap: Duration = .seconds(30)
    ) -> Duration {
        guard failures > 0 else { return .zero }
        var delay = base
        var doublings = failures - 1
        // Doubling stops at the cap, so a huge count cannot overflow.
        while doublings > 0, delay < cap {
            delay *= 2
            doublings -= 1
        }
        return min(delay, cap)
    }
}
