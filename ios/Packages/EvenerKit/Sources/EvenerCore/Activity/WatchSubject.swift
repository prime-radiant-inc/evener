import Foundation

extension SessionActivityStore {
    /// What a watch whose source is `source` watches, resolved against the
    /// session's loaded jobs and delegates exactly as a `WatchRow` is. A
    /// watch's notification names its job only by id, and a person reads
    /// this in its place.
    public func watchSubject(_ source: String) -> WatchSubject {
        WatchSubject(source: source, jobs: jobs.rows, delegates: delegates.rows)
    }
}
