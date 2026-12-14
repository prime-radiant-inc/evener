import EvenerCore
import Testing

/// The triage deck's successor rule: the session a conversation's Needs you
/// tap opens, proven against the busy demo world, where two failed sessions
/// sit ahead of the sessions waiting on the person.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct NeedsYouDeckTests {
    @Test func theDeckOffersTheSessionAfterTheConversationOnScreenNotTheQueuesHead() async throws {
        let harness = try AppHarness()
        await harness.app.start()
        harness.app.exploreDemo(.busy)
        let hub = try #require(harness.app.hub)
        try await settled("the Board loads") { hub.board.loaded }
        try await settled("the deck holds the Board's Needs-you rows") {
            hub.deck.cards.map(\.ref) == hub.board.bands.needsYou.map(\.ref)
        }
        let cards = hub.deck.cards
        // The busy world opens with two failed sessions and four more
        // waiting on the person, failures first in the Board's order.
        try #require(cards.count == 6)
        try #require(cards[0].row.state == .failed)
        try #require(cards[1].row.state == .failed)
        // From the second failure the deck offers what follows it in the
        // Board's order — a session waiting on the person — where a
        // head-of-queue rule offered the first failure again, so the person
        // ping-ponged between the two and never reached the waiting session.
        #expect(hub.deck.next(after: cards[1].ref) == cards[2].ref)
        #expect(hub.deck.next(after: cards[0].ref) == cards[1].ref)
        // A conversation the deck does not hold starts at the head.
        #expect(hub.deck.next(after: DemoHub.ref(of: .working)) == cards[0].ref)
    }

    @Test func theDeckWrapsAtItsEndAndOffersNothingWhenItIsEmpty() async throws {
        let harness = try AppHarness()
        await harness.app.start()
        harness.app.exploreDemo(.busy)
        let hub = try #require(harness.app.hub)
        try await settled("the deck holds the Board's Needs-you rows") {
            !hub.deck.cards.isEmpty && hub.deck.cards.map(\.ref) == hub.board.bands.needsYou.map(\.ref)
        }
        let cards = hub.deck.cards
        #expect(hub.deck.next(after: cards[cards.count - 1].ref) == cards[0].ref)
        #expect(hub.deck.next(after: nil) == cards[0].ref)

        let idle = try AppHarness()
        await idle.app.start()
        idle.app.exploreDemo(.empty)
        let empty = try #require(idle.app.hub)
        try await settled("the empty Board settles") { empty.board.loaded }
        #expect(empty.deck.next(after: nil) == nil)
    }

    @Test func anAnsweredQuestionsStaleRowDoesNotHoldTheTapsStartingPoint() async throws {
        let (harness, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        let questionIndex = try #require(cards.firstIndex { $0.ref == DemoHub.ref(of: .question) })
        // The busy world's queue holds failures ahead of the question, and
        // something after it, so the successor and the head differ.
        try #require(cards[questionIndex].row.state == .question)
        try #require(questionIndex > 0 && questionIndex < cards.count - 1)

        harness.app.router.open(DemoHub.ref(of: .question))
        let scope = try #require(hub.conversation)
        try #require(scope.thread.model == nil && scope.boardRow?.state == .question)
        #expect(scope.awaitsQuestionOrApproval)
        try await settled("the question arrives") { scope.attention == .question }
        #expect(scope.awaitsQuestionOrApproval)
        // Before the answer, the conversation's own row is the starting
        // point: the tap opens what follows it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[questionIndex + 1].ref)

        let question = try #require(scope.questions.questions.first)
        scope.questions.setResolution(.option(labels: [question.options[0].label]), for: question.key)
        let batch = try #require(scope.questions.batches.first)
        #expect(scope.questions.send(batch.id) == .sent)

        // The send clears the question store at once, but the Board's row
        // stays until its next navigation refresh. While it sits in the
        // deck, the tap must open the queue's head, as it does once the
        // refresh drops the row — not the row after the stale one.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(scope.boardRow?.state == .question)
        #expect(!scope.awaitsQuestionOrApproval)
        #expect(hub.deck.next(after: DemoHub.ref(of: .question)) == cards[questionIndex + 1].ref)
        #expect(hub.deck.next(from: scope) == cards[0].ref)
    }

    @Test func anAnsweredQuestionAtTheQueuesHeadDoesNotReopenTheConversationOnScreen() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        // The standard world's queue opens with the failed session ahead of
        // the question. Retrying the failure works and leaves it asking for
        // an approval, which follows questions, so the question comes to
        // head the queue with sessions behind it.
        let failed = try #require(hub.deck.cards.first { $0.ref == DemoHub.ref(of: .failed) })
        try await settled("the failed card can retry") { failed.isAnswerable }
        #expect(failed.retry())
        // The retried session ends its turn asking for an approval, which
        // rejoins the queue behind questions: the question comes to head
        // the deck only once that approval row has landed, so the deck the
        // test snapshots is the settled one.
        try await harness.advancing(until: "the question heads the settled queue") {
            let cards = hub.deck.cards
            return cards.first?.row.state == .question
                && cards.contains { $0.ref == DemoHub.ref(of: .failed) && $0.row.state == .approval }
        }
        let cards = hub.deck.cards
        try #require(cards.count > 1 && cards[0].ref == DemoHub.ref(of: .question))

        harness.app.router.open(DemoHub.ref(of: .question))
        let scope = try #require(hub.conversation)
        try await settled("the question arrives") { scope.attention == .question }
        // While the question waits at the head, the tap opens what follows
        // it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[1].ref)

        let question = try #require(scope.questions.questions.first)
        scope.questions.setResolution(.option(labels: [question.options[0].label]), for: question.key)
        let batch = try #require(scope.questions.batches.first)
        #expect(scope.questions.send(batch.id) == .sent)

        // The answered question's stale row still heads the deck until the
        // Board's next refresh. The tap must open what follows it, not the
        // stale row — the conversation already on screen.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(hub.deck.next(from: scope) == cards[1].ref)
    }

    @Test func aDecidedApprovalsStaleRowDoesNotHoldTheTapsStartingPoint() async throws {
        let (harness, hub) = try await AppHarness.exploring(.busy)
        let cards = hub.deck.cards
        let approvalIndex = try #require(cards.firstIndex { $0.ref == DemoHub.ref(of: .approval) })
        try #require(cards[approvalIndex].row.state == .approval)
        try #require(approvalIndex > 0 && approvalIndex < cards.count - 1)

        harness.app.router.open(DemoHub.ref(of: .approval))
        let scope = try #require(hub.conversation)
        try await settled("the approval arrives") { scope.attention == .approval }
        // While the approval waits, the conversation's own row is the
        // starting point: the tap opens what follows it in the Board's order.
        #expect(hub.deck.next(from: scope) == cards[approvalIndex + 1].ref)

        let approval = try #require(scope.approvals.pending.first)
        // The decision awaits its thread reread, and the resolve publishes a
        // navigation invalidation that could refresh the Board first and
        // rightly drop the stale row mid-test. Pausing the Board holds that
        // refresh off until the assertions have named the tap's target.
        hub.board.pause()
        defer { hub.board.resume() }
        await scope.approvals.resolve(approval, approve: true)

        // The decision is acknowledged at once, but the Board's row stays
        // until its next navigation refresh. While it sits in the deck, the
        // tap must open the queue's head — as it does once the refresh drops
        // the row — not the row after the stale one.
        #expect(hub.deck.cards.map(\.ref) == cards.map(\.ref))
        #expect(hub.deck.next(from: scope) == cards[0].ref)
    }
}
