import Testing
@testable import EvenerUI

/// How much of a tool's content Full details and an opened call's preview
/// show before and after each Show more.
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
