import AppWireTypes
@testable import EvenerCore
import Testing

struct LaunchReceiptFieldsTests {
    private let receipt: [String: JSONValue] = [
        "delegate_id": "dlg_1", "child_session_id": "child_1", "transcript_ref": "local:child_1",
        "status": "running", "name": "settle-race", "model": "m", "resumable": true,
    ]

    @Test func everyIdOfALaunchGoesToTheIdentifiers() {
        let fields = LaunchReceiptFields(receipt: receipt, hidesStatus: false)
        #expect(Set(fields.identifiers.keys) == ["delegate_id", "child_session_id", "transcript_ref"])
        #expect(Set(fields.result.keys) == ["status", "name", "model", "resumable"])
    }

    @Test func theStatusLeavesTheResultWhenTheAgentsStateIsShown() {
        let fields = LaunchReceiptFields(receipt: receipt, hidesStatus: true)
        #expect(fields.result["status"] == nil)
        #expect(fields.identifiers["status"] == nil)
    }

    @Test func aReceiptWithoutIdsHasNoIdentifiers() {
        let fields = LaunchReceiptFields(receipt: ["name": "x"], hidesStatus: false)
        #expect(fields.identifiers.isEmpty)
        #expect(fields.result.count == 1)
    }
}
