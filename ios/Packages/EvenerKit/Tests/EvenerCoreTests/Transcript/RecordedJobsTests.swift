import AppWireTypes
@testable import EvenerCore
import Testing

struct RecordedJobsTests {
    @Test func aMixedListPreservesSnapshotOrderAndOwnerQualifiedDestinations() throws {
        let resolver = InlineAgentResolver(ref: "lab:parent", model: nil)
        let rows: [JSONValue] = [
            ["id": "dlg_a", "type": "delegate", "name": "alpha", "status": "idle", "transcript_ref": "local:a"],
            ["id": "job_b", "type": "shell", "status": "command_exited_nonzero", "owner_session_id": "worker"],
            ["id": "dlg_c", "type": "delegate", "name": "gamma", "status": "completed", "transcript_ref": "lab:c"],
        ]
        var item = makeItem("list", "commandExecution") { $0.toolName = "job_list" }
        item.raw = ["items": .array(rows), "count": 3, "total": 10]
        let list = try #require(resolver.recordedJobList(for: item))
        #expect(list.jobs.map(\.id) == ["dlg_a", "job_b", "dlg_c"])
        #expect(list.total == 10)
        #expect(list.jobs.map(\.state) == [.other("idle"), .commandFailed, .other("completed")])
        #expect(list.jobs[0].destination == .agent(InlineAgent(target: .transcript("lab:a"), name: "alpha")))
        #expect(list.jobs[1].destination == .log(ownerRef: "lab:worker", jobID: "job_b"))
        #expect(list.jobs[2].destination == .agent(InlineAgent(target: .transcript("lab:c"), name: "gamma")))

        item.raw = ["items": .array(rows), "count": 3, "total": 2]
        #expect(resolver.recordedJobList(for: item)?.total == nil)
        item.raw = ["items": .array(rows), "count": 3]
        #expect(resolver.recordedJobList(for: item)?.total == nil)
        item.raw = ["items": .array(rows + [.string("malformed")]), "total": 8]
        #expect(resolver.recordedJobList(for: item) == nil)
    }

    @Test func aShellStatusUsesTheJobOwnerAndDoesNotGuessAnUnrecordedOwner() throws {
        let wire = try ToolWire.load()
        let resolver = InlineAgentResolver(ref: "lab:viewer", model: nil)
        var item = try wire.step("call_job_status")
        let status = try #require(resolver.recordedJobStatus(for: item))
        #expect(status.state == .other("running"))
        #expect(status.destination == nil)

        item.raw = [
            "id": .string(status.id), "type": "shell", "status": "running", "owner_session_id": "producer",
        ]
        #expect(resolver.recordedJobStatus(for: item)?.destination == .log(ownerRef: "lab:producer", jobID: status.id))
        item.raw = [
            "id": .string(status.id), "type": "shell", "status": "running", "owner_session_id": "another:producer",
        ]
        #expect(resolver.recordedJobStatus(for: item)?.destination == nil)

        let encodedOwner = "02wMz5TxvEMoJEDTDGOTil"
        let encodedID = "job_\(encodedOwner)_000000000123"
        item.raw = ["id": .string(encodedID), "type": "shell", "status": "running"]
        #expect(resolver.recordedJobStatus(for: item)?.destination == .log(ownerRef: "lab:\(encodedOwner)", jobID: encodedID))
        item.raw = ["id": .string(encodedID), "type": "shell", "status": "running", "owner_session_id": "mismatch"]
        #expect(resolver.recordedJobStatus(for: item)?.destination == nil)
    }
}
