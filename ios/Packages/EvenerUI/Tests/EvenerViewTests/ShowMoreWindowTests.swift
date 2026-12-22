import AppWireTypes
import Testing
@testable import EvenerUI

/// How much of a tool's content Full details and an opened call's preview
/// show before and after each Show more.
@MainActor
struct ShowMoreWindowTests {
    @Test func eachShowMoreAddsItsOwnStep() {
        #expect(ShowMoreWindow.parts(after: 0) == 20)
        #expect(ShowMoreWindow.parts(after: 1) == 40)
        #expect(ShowMoreWindow.characters(after: 0) == 8_000)
        #expect(ShowMoreWindow.characters(after: 1) == 16_000)
        let entries = EntryWindow(compact: false, depth: 0, expanded: false, more: 0)
        #expect(entries.visible(50) == 12)
        #expect(EntryWindow(compact: false, depth: 0, expanded: false, more: 1).visible(50) == 32)
    }

    @Test func whatACollectionLeavesOutIsWhatItDoesNotList() {
        let preview = EntryWindow(compact: true, depth: 0, expanded: false, more: 0)
        #expect(preview.hidden(3) == 0)
        #expect(preview.hidden(5) == 2)
        let nested = EntryWindow(compact: true, depth: 1, expanded: false, more: 0)
        #expect(nested.hidden(1) == 0)
        #expect(nested.hidden(2) == 1)
        #expect(EntryWindow(compact: false, depth: 0, expanded: false, more: 1).hidden(50) == 18)
    }

    @Test func aPreviewCountsTheFieldsItLeavesOutButNotTheIdentifiers() {
        func hidden(_ fields: [String: JSONValue]) -> Int {
            EntryWindow(of: .object(fields), compact: true, depth: 0).hidden(ToolValueContent.listedKeys(fields).count)
        }
        let fields: [String: JSONValue] = ["status": "done", "reason": "exit", "count": 4, "nested": true, "limit": 5]
        #expect(hidden(fields) == 2)
        #expect(hidden(fields.merging(["job_id": "job_1", "watch_id": "watch_1"]) { first, _ in first }) == 2)
        #expect(hidden(["status": "done", "job_id": "job_1"]) == 0)
        // An object of nothing but identifiers lists them.
        #expect(hidden(["id": "a", "job_id": "b", "work_id": "c", "watch_id": "d"]) == 1)
    }

    @Test func aNestedListOfPlainValuesPreviewsAsManyAsTheTopLevel() {
        let plain: JSONValue = ["text", 2, 2.5, true, nil]
        #expect(EntryWindow(of: plain, compact: true, depth: 0).visible(5) == 3)
        let nested = EntryWindow(of: plain, compact: true, depth: 1)
        #expect(!nested.collapsed)
        #expect(nested.visible(5) == 3)
        #expect(nested.hidden(5) == 2)
        #expect(EntryWindow(of: ["shell", "delegate"], compact: true, depth: 1).hidden(2) == 0)
        #expect(EntryWindow(of: ["a", "b", "c"], compact: true, depth: 1).hidden(3) == 0)
        // An object or a list among them, wherever it stands, keeps it at one.
        for holder: JSONValue in [["a", "b", "c", ["key": "value"]], ["a", "b", "c", ["d"]]] {
            let window = EntryWindow(of: holder, compact: true, depth: 1)
            #expect(window.visible(4) == 1)
            #expect(window.hidden(4) == 3)
        }
        // A nested object shows one too, whatever its fields hold.
        let fields: [String: JSONValue] = ["a": 1, "b": 2, "c": 3]
        let object = EntryWindow(of: .object(fields), compact: true, depth: 1)
        #expect(!object.collapsed)
        #expect(object.visible(3) == 1)
        #expect(object.hidden(ToolValueContent.listedKeys(fields).count) == 2)
        // Full details lists as many as it does of any collection.
        #expect(EntryWindow(of: plain, compact: false, depth: 1).visible(50) == 12)
    }

    @Test func aPreviewCountsTheObjectsANestedListLeavesOut() {
        let row: JSONValue = ["title": "Vet", "status": "done", "count": 2]
        let rows: JSONValue = .array([row, row, row])
        let nested = EntryWindow(of: rows, compact: true, depth: 1)
        #expect(!nested.collapsed)
        #expect(nested.hidden(3) == 2)
        #expect(EntryWindow(of: .array([row, "plain"]), compact: true, depth: 1).hidden(2) == 1)
        #expect(EntryWindow(of: rows, compact: true, depth: 0).hidden(3) == 0)
        // A deeper collection stands as its count, which says it all.
        #expect(EntryWindow(of: rows, compact: true, depth: 2).collapsed)
    }

    @Test func eachPlaceInAPreviewHasItsOwnKey() {
        // A field `a` holding a field `b`, and a field named `a/b`, as file
        // paths used as keys make.
        let nested = PreviewGrowth.place(PreviewGrowth.place("", then: "a"), then: "b")
        let named = PreviewGrowth.place("", then: "a/b")
        #expect(nested != named)
        let escaped = PreviewGrowth.place(PreviewGrowth.place("", then: "a%2Fb"), then: "more")
        #expect(PreviewGrowth.place(named, then: "more") != escaped)
    }

    @Test func showingANestedCollectionsItemsShowsNoMoreOfThem() {
        let nested = EntryWindow(compact: false, depth: 3, expanded: false, more: 0)
        #expect(nested.collapsed)
        let shown = EntryWindow(compact: false, depth: 3, expanded: true, more: 0)
        #expect(!shown.collapsed)
        #expect(shown.visible(50) == 12)
    }
}
