import EvenerCore
import Testing
@testable import EvenerUI

struct EvidenceActionsTests {
    @Test func aRecordedWriteCopiesItsReceiptVerbatim() {
        let path = "notes.md"
        let content = "# Notes\n"
        let receipt = "Wrote notes.md.\n"
        var item = ItemModel(id: "write", turnId: "turn", type: "commandExecution")
        item.toolName = "write_file"
        item.output = receipt
        let evidence = ToolEvidence.written(path: path, content: content)
        let actions = EvidenceActions(evidence, item: item)
        #expect(actions.copies.map(\.text) == [path, content, receipt])
        #expect(actions.share == content)

        item.error = "The write failed."
        let failed = EvidenceActions(evidence, item: item)
        #expect(!failed.copies.map(\.text).contains(receipt))
    }
}
