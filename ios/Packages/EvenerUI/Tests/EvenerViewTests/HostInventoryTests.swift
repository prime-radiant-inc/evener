import AppWireTypes
import Testing
@testable import EvenerUI

struct HostInventoryTests {
    @Test func editingAHostFoldsItsSeparateUserIntoTheAddress() {
        let row = HostRow(name: "attic", address: "attic.lan", user: "jesse", keyPath: "~/.ssh/attic",
            origin: "hub.toml", generation: 1, incarnationId: "attic-1")
        let entry = row.entry
        #expect(entry.name == "attic")
        #expect(entry.address == "jesse@attic.lan")
        #expect(entry.user == "")
    }
}
