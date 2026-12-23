import AppWire
import AppWireTypes
@testable import EvenerCore
import Testing

/// A page about a job the loaded pages don't hold reads that one job by its id.
@MainActor
@Suite struct JobLookupTests {
    private let hub = FakeActivityHub()
    private let lookup = JobLookup()
    private let vet = JobActivityJob(jobId: "job_1", description: "Vet", command: "go vet ./...")

    private func store() -> SessionActivityStore {
        SessionActivityStore(hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef, clock: ManualClock())
    }

    @Test func oneJobIsReadByItsIDOnce() async {
        hub.on(.evenerJobsGet) { _ in JobsGetResponse(data: vet) }
        let store = store()
        await lookup.read("job_1", from: store)
        await lookup.read("job_1", from: store)
        #expect(lookup.job == vet)
        #expect(hub.sent(.evenerJobsGet) == [JobsGetParams(ref: activityRef, jobId: "job_1")])
    }

    @Test func aReadThatCouldNotBeSentIsAskedAgain() async {
        hub.on(.evenerJobsGet) { _ in JobsGetResponse(data: vet) }
        let store = store()
        hub.isConnected = false
        await lookup.read("job_1", from: store)
        #expect(lookup.job == nil)
        #expect(hub.count(.evenerJobsGet) == 0)
        hub.isConnected = true
        await lookup.read("job_1", from: store)
        #expect(lookup.job == vet)
    }

    @Test func aRefusedReadIsNotRepeated() async {
        hub.on(.evenerJobsGet) { _ -> JobsGetResponse in throw HubConnectionError.notConnected }
        let store = store()
        await lookup.read("job_1", from: store)
        await lookup.read("job_1", from: store)
        #expect(lookup.job == nil)
        #expect(hub.count(.evenerJobsGet) == 1)
    }

    private func missing(_ tool: String, arguments: String, raw: JSONValue? = nil, jobs: [JobActivityJob] = []) -> String? {
        let item = makeItem("call", "commandExecution") {
            $0.toolName = tool
            $0.argumentsJSON = arguments
            $0.raw = raw
        }
        return CallSubject.unloadedJob(summary: ToolSummary(item), evidence: ToolEvidence(item), agent: nil,
                                       session: SessionSubjects(jobs: jobs, delegates: [], watches: []))
    }

    @Test func onlyAJobTheLoadedPagesLackIsAskedFor() {
        for tool in ["job_status", "job_stop"] {
            #expect(missing(tool, arguments: #"{"job_id":"job_1"}"#) == "job_1", "\(tool)")
            #expect(missing(tool, arguments: #"{"job_id":"job_1"}"#, jobs: [vet]) == nil, "\(tool)")
            // An agent's id is no job's.
            #expect(missing(tool, arguments: #"{"job_id":"dlg_1"}"#) == nil, "\(tool)")
        }
        let watched: JSONValue = ["watch_id": "watch_1", "source": "job_1", "watching": false,
                                  "replaced_existing": false, "fired": false]
        let clear = #"{"operation":"clear","watch_id":"watch_1"}"#
        #expect(missing("job_watch", arguments: clear, raw: watched) == "job_1")
        #expect(missing("job_watch", arguments: clear, raw: watched, jobs: [vet]) == nil)
    }
}
