import AppWireTypes
import Observation

/// The one job a page reads by its id, to name it when the session's loaded
/// pages don't hold it. Each id is asked for once; a read that never got an
/// answer for want of a connection, or was abandoned, may be asked again.
@MainActor
@Observable
public final class JobLookup {
    public private(set) var job: JobActivityJob?
    @ObservationIgnored private var asked: String?

    public init() {}

    public func read(_ id: String, from store: SessionActivityStore) async {
        guard asked != id else { return }
        asked = id
        if let found = await store.readJob(id) {
            job = found
        } else if !store.isConnected || Task.isCancelled {
            asked = nil
        }
    }
}
