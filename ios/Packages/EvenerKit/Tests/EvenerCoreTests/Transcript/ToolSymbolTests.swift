import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore
#if canImport(AppKit)
import AppKit
#endif

/// The glyph a call's row leads with: one per kind of work, so a run of calls
/// reads as its errands rather than as a paragraph.

@Suite struct ToolSymbolTests {
    @Test func eachFamilyNamesTheGlyphItsWorkReadsAs() {
        #expect(ToolFamily.read.symbol == "doc.text")
        #expect(ToolFamily.edit.symbol == "pencil")
        #expect(ToolFamily.search.symbol == "magnifyingglass")
        #expect(ToolFamily.fetch.symbol == "globe")
        #expect(ToolFamily.shell.symbol == "terminal")
        #expect(ToolFamily.skill.symbol == "book.closed")
        #expect(ToolFamily.tasks.symbol == "checklist")
        #expect(ToolFamily.ask.symbol == "questionmark.bubble")
        #expect(ToolFamily.memory.symbol == "brain")
        #expect(ToolFamily.mcp.symbol == "puzzlepiece.extension")
        #expect(ToolFamily.tool.symbol == "wrench.and.screwdriver")
        #expect(ToolFamily.jobs.symbol == "printer")
        #expect(ToolFamily.message.symbol == "paperplane")
        // The same glyph where the work is the same, and its own where it is not.
        #expect(ToolFamily.fetch.symbol == ToolFamily.webSearch.symbol)
        #expect(ToolFamily.transcript.symbol == ToolFamily.sessions.symbol)
        #expect(ToolFamily.edit.symbol != ToolFamily.read.symbol)
    }

    @Test func everyFamilyNamesASymbol() {
        for family in ToolFamily.allCases {
            #expect(!family.symbol.isEmpty, "\(family) names no symbol")
        }
        // Different work does not wear the same face.
        let generals = ToolFamily.allCases.filter { $0 != .tool && $0.symbol == ToolFamily.tool.symbol }
        #expect(generals.isEmpty, "\(generals) borrow the generic tool's glyph")
    }

    @Test func aCallLeadsWithItsFamilysGlyph() throws {
        #expect(try call("read_file", #"{"file_path":"a.go"}"#).symbol == ToolFamily.read.symbol)
        #expect(try call("edit_file", #"{"file_path":"a.go"}"#).symbol == ToolFamily.edit.symbol)
        #expect(try call("grep", #"{"pattern":"settle","path":"."}"#).symbol == ToolFamily.search.symbol)
        #expect(try call("shell", #"{"command":"go test ./..."}"#).symbol == ToolFamily.shell.symbol)
        #expect(try call("web_fetch", #"{"url":"https://example.com"}"#).symbol == ToolFamily.fetch.symbol)
        #expect(try call("task_list").symbol == ToolFamily.tasks.symbol)
        #expect(try call("server__lookup").symbol == ToolFamily.mcp.symbol)
        // Listing a folder is not a search, and the web names it with a folder.
        #expect(try call("list_dir", #"{"path":"."}"#).symbol == "folder")
        // Sending an agent its instructions is the send action's paper plane.
        #expect(try call("delegate_send", #"{"to":"a","message":"b"}"#).symbol == "paperplane")
    }

    @Test func anItemThisBuildDoesNotKnowWearsTheNeutralGlyph() throws {
        // An item type a future build introduces still gets a row, and the row
        // says "something happened here" rather than guessing a kind.
        #expect(try #require(activity(unknownItem())).symbol == "circle.dashed")
    }

    @Test func anUnknownToolKeepsTheGenericWrench() throws {
        #expect(try call("no_such_tool").symbol == ToolFamily.tool.symbol)
    }

    @Test func aDelegateIsAnAgentAndAWatchIsAnEye() throws {
        // The web draws a delegate as the agent tree it starts, not as a tool.
        #expect(try call("delegate", #"{"prompt":"review"}"#).symbol == "person.2")
        #expect(try call("job_watch", #"{"job_id":"job_1"}"#).symbol == "eye")
        #expect(try call("job_status", #"{"job_id":"job_1"}"#).symbol == ToolFamily.jobs.symbol)
    }

    @Test func housekeepingCarriesItsOwnKind() throws {
        #expect(try call("urls_add", #"{"url":"https://example.com"}"#).symbol == HousekeepingAction.addLink.symbol)
        #expect(try call("notes_read").symbol == HousekeepingAction.readNotes.symbol)
        #expect(try call("compact_context", nil).symbol == HousekeepingAction.compact.symbol)
        #expect(HousekeepingAction.addLink.symbol != HousekeepingAction.compact.symbol)
    }

    @Test func everyHousekeepingActionNamesASymbol() {
        for action in HousekeepingAction.allCases {
            #expect(!action.symbol.isEmpty, "\(action) names no symbol")
        }
    }

    @Test func everyNamedSymbolExists() throws {
        #if canImport(AppKit)
        // The names the kind-specific branches return, taken from the calls
        // that return them so this set cannot drift from the implementation.
        let names = Set(
            ToolFamily.allCases.map(\.symbol) + HousekeepingAction.allCases.map(\.symbol)
                + [try call("delegate").symbol, try call("job_watch").symbol, try #require(activity(unknownItem())).symbol])
        for name in names {
            #expect(
                NSImage(systemSymbolName: name, accessibilityDescription: nil) != nil,
                "no such SF Symbol: \(name)")
        }
        #else
        // The phone's catalog is the one that matters, and this lane runs on a
        // Mac. A Mac without AppKit cannot answer, so it must fail loudly
        // rather than pass having checked nothing.
        Issue.record("this lane needs AppKit to check the symbol catalog")
        #endif
    }

    private func call(_ toolName: String, _ arguments: String? = "{}") throws -> Activity {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = toolName
        item.argumentsJSON = arguments
        return try #require(activity(item))
    }

    /// An item type this build does not know, as a later daemon may send one.
    private func unknownItem() -> ItemModel {
        var item = ItemModel(id: "call", turnId: "turn", type: "futureThing")
        item.text = "Something this build does not know"
        return item
    }

    private func activity(_ item: ItemModel) -> Activity? {
        TranscriptRows.timeline(turns: [makeTurn([item])]).compactMap { row -> Activity? in
            guard case .activity(let activity) = row.content else { return nil }
            return activity
        }.first
    }
}
