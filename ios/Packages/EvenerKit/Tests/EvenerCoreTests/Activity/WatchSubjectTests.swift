import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A watch's card in the transcript and its row in Overview name what the
/// watch watches with one answer: the session's activity resolves a watch's
/// source the way a watch row does.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct WatchSubjectTests {
    let hub = activityHub()
    let demand = HeldDemand()

    @Test func theSessionResolvesASourceAsAWatchRowDoes() async {
        var described = activityJob("job_described")
        described.description = "Count 1 to 200, one number per line"
        described.command = "for i in $(seq 1 200); do echo $i; sleep 1; done"
        var commandOnly = activityJob("job_command")
        commandOnly.description = " "
        commandOnly.command = "make test\nmake lint"
        var bare = activityJob("job_bare")
        bare.description = ""
        bare.command = "\n"
        hub.on(.evenerThreadJobsList) { _ in jobsPage([described, commandOnly, bare]) }
        let store = SessionActivityStore(
            hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef, scope: .session, clock: ManualClock())
        store.start()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete && !store.jobs.read.loading }

        #expect(store.watchSubject("job_described") == .job(title: described.description))
        #expect(store.watchSubject("job_command") == .job(title: "make test"))
        #expect(store.watchSubject("job_unknown") == .unlistedJobOrAgent)
        for source in ["job_described", "job_command", "job_bare", "job_unknown", "self", "parent", ""] {
            let row = WatchRow(
                SessionWatch(watch: EvenerWatchInfo(id: "w", source: source)),
                jobs: store.jobs.rows, delegates: store.delegates.rows)
            #expect(store.watchSubject(source) == row.subject, "\(source)")
        }
    }
}
