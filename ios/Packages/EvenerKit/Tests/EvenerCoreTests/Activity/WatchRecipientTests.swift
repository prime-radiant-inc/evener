import Testing
@testable import EvenerCore

/// Watch details name whom a watch notifies only when the app can: the
/// session on screen, or another session a loaded store has a title for.
/// Anything else leaves the fact out, so a raw reference never shows.
@Suite
struct WatchRecipientTests {
    private let shown = "local:session-a"
    private let other = "local:session-b"

    @Test func theSessionOnScreenIsThisSession() {
        let recipient = WatchRecipient(receiverRef: shown, shownRef: shown) { _ in nil }
        #expect(recipient == .thisSession)
    }

    @Test func anotherSessionALoadedStoreKnowsIsNamedByItsTitle() {
        let title = "Fix dead-letter replays"
        let recipient = WatchRecipient(receiverRef: other, shownRef: shown) { $0 == other ? title : nil }
        #expect(recipient == .session(title: title))
    }

    @Test func aSessionNoLoadedStoreKnowsHasNoRecipient() {
        #expect(WatchRecipient(receiverRef: other, shownRef: shown) { _ in nil } == nil)
    }

    /// A store's fallback title can be the reference itself, as an unnamed
    /// delegate's is, or blank.
    @Test func aTitleThatIsTheReferenceOrBlankHasNoRecipient() {
        #expect(WatchRecipient(receiverRef: other, shownRef: shown) { $0 } == nil)
        #expect(WatchRecipient(receiverRef: other, shownRef: shown) { _ in "  " } == nil)
    }

    @Test func aWatchWithNoReceiverHasNoRecipient() {
        #expect(WatchRecipient(receiverRef: "", shownRef: shown) { _ in "Anything" } == nil)
        #expect(WatchRecipient(receiverRef: "", shownRef: "") { _ in nil } == nil)
    }
}
