import CoreGraphics
import Testing
@testable import EvenerCore

/// Which columns the shell's split view shows, from the window's size class
/// and width, the selection, and what the person chose.
struct SplitColumnsChoiceTests {
    let wide = SplitColumnsChoice.widthForBoth + 100
    let narrow = SplitColumnsChoice.widthForBoth - 100

    @Test func showsTheBoardWhenNothingIsSelectedWhateverTheWindow() {
        var choice = SplitColumnsChoice()
        #expect(choice.columns(hasSelection: false) == .boardAndConversation)
        choice.measured(regularWidth: false, width: narrow)
        #expect(choice.columns(hasSelection: false) == .boardAndConversation)
    }

    @Test func leavesAnUnmeasuredWindowToTheSystem() {
        #expect(SplitColumnsChoice().columns(hasSelection: true) == nil)
    }

    @Test func showsBothColumnsInAWindowWideEnoughForTwo() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: true, width: wide)
        #expect(choice.columns(hasSelection: true) == .boardAndConversation)
    }

    @Test func showsTheConversationAloneWhenTheWindowIsNarrowOrCompact() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: true, width: narrow)
        #expect(choice.columns(hasSelection: true) == .conversationOnly)
        choice.measured(regularWidth: false, width: wide)
        #expect(choice.columns(hasSelection: true) == .conversationOnly)
    }

    @Test func aWindowThatWidensShowsBothEvenAfterTheSplitViewReportsOneColumn() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: false, width: narrow)
        // Opening a fold: the window widens, and while the split view
        // expands it reports the one column it showed collapsed.
        choice.measured(regularWidth: true, width: wide)
        choice.splitViewShows(.conversationOnly, hasSelection: true)
        #expect(choice.columns(hasSelection: true) == .boardAndConversation)
        choice.settled()
        #expect(choice.columns(hasSelection: true) == .boardAndConversation)
    }

    @Test func keepsThePersonsCollapseWhileTheWindowStaysWide() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: true, width: wide)
        choice.settled()
        choice.splitViewShows(.conversationOnly, hasSelection: true)
        #expect(choice.columns(hasSelection: true) == .conversationOnly)
        // The same shape measured again changes nothing.
        choice.measured(regularWidth: true, width: wide + 1)
        #expect(choice.columns(hasSelection: true) == .conversationOnly)
    }

    @Test func forgetsThePersonsCollapseWhenTheWindowOrTheSelectionChanges() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: true, width: wide)
        choice.settled()
        choice.splitViewShows(.conversationOnly, hasSelection: true)
        choice.selectionChanged()
        #expect(choice.columns(hasSelection: true) == .boardAndConversation)

        choice.splitViewShows(.conversationOnly, hasSelection: true)
        choice.measured(regularWidth: false, width: narrow)
        choice.settled()
        choice.measured(regularWidth: true, width: wide)
        choice.settled()
        #expect(choice.columns(hasSelection: true) == .boardAndConversation)
    }

    @Test func ignoresWhatTheSplitViewReportsInANarrowWindow() {
        var choice = SplitColumnsChoice()
        choice.measured(regularWidth: false, width: narrow)
        choice.settled()
        choice.splitViewShows(.boardAndConversation, hasSelection: true)
        #expect(choice.columns(hasSelection: true) == .conversationOnly)
    }
}
