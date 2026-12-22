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
        let fields: [String: JSONValue] = ["status": "done", "reason": "exit", "count": 4, "nested": true, "limit": 5]
        #expect(PreviewLeftOut(of: .object(fields), depth: 0) == .fields(2))
        let identified = fields.merging(["job_id": "job_1", "watch_id": "watch_1"]) { first, _ in first }
        #expect(PreviewLeftOut(of: .object(identified), depth: 0) == .fields(2))
        #expect(PreviewLeftOut(of: ["status": "done", "job_id": "job_1"], depth: 0) == nil)
        // An object of nothing but identifiers lists them.
        #expect(PreviewLeftOut(
            of: ["id": "a", "job_id": "b", "work_id": "c", "watch_id": "d"], depth: 0) == .fields(1))
    }

    @Test func aNestedListOfPlainValuesPreviewsAsManyAsTheTopLevel() {
        let plain: JSONValue = ["text", 2, 2.5, true, nil]
        #expect(EntryWindow(of: plain, compact: true, depth: 0).visible(5) == 3)
        #expect(EntryWindow(of: plain, compact: true, depth: 1).visible(5) == 3)
        #expect(PreviewLeftOut(of: plain, depth: 1) == .items(2))
        #expect(PreviewLeftOut(of: ["shell", "delegate"], depth: 1) == nil)
        #expect(PreviewLeftOut(of: ["a", "b", "c"], depth: 1) == nil)
        // An object or a list among them, wherever it stands, keeps it at one.
        for holder: JSONValue in [["a", "b", "c", ["key": "value"]], ["a", "b", "c", ["d"]]] {
            #expect(EntryWindow(of: holder, compact: true, depth: 1).visible(4) == 1)
            #expect(PreviewLeftOut(of: holder, depth: 1) == .items(3))
        }
        // So does a nested object, whatever its fields hold.
        let object: JSONValue = ["a": 1, "b": 2, "c": 3]
        #expect(EntryWindow(of: object, compact: true, depth: 1).visible(3) == 1)
        #expect(PreviewLeftOut(of: object, depth: 1) == .fields(2))
        // Full details lists as many as it does of any collection.
        #expect(EntryWindow(of: plain, compact: false, depth: 1).visible(50) == 12)
    }

    @Test func aPreviewCountsTheObjectsANestedListLeavesOut() {
        let row: JSONValue = ["title": "Vet", "status": "done", "count": 2]
        #expect(PreviewLeftOut(of: .array([row, row, row]), depth: 1) == .items(2))
        #expect(PreviewLeftOut(of: .array([row, "plain"]), depth: 1) == .items(1))
        #expect(PreviewLeftOut(of: .array([row, row, row]), depth: 0) == nil)
        // A deeper collection stands as its count, which says it all.
        #expect(PreviewLeftOut(of: .array([row, row, row]), depth: 2) == nil)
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
